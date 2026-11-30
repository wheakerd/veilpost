package auth

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

// Backups. A backup is a consistent snapshot of the exported tables plus
// master.key, made by a signed-in administrator who proves the current
// password and an authenticator code, and encrypted with a passphrase
// (internal/backup). It is restored only into a new installation, from
// first-run setup with a setup token: the restore recreates the schema at
// the backup's version, loads the tables, migrates forward, checks that the
// backup's key opens every sealed record, records the key's fingerprint,
// and switches master.key on disk and in memory as the transaction commits
// (keyfile.go).

const (
	// restoreLockTimeout bounds every lock wait of a restore, so a request
	// that holds a table cannot stall it, and it cannot stall others long.
	restoreLockTimeout = 10 * time.Second
	// databaseBudget bounds the database work of an export or a restore,
	// well inside the routes' 5-minute deadline.
	databaseBudget = 2 * time.Minute
	// scratchSchema holds the build's own schema while a restore compares
	// it with the destination; it exists only inside that transaction.
	scratchSchema = "veilpost_restore_expected"
)

// exportBudget bounds the COPY output of one backup (export.go replaces it
// in tests).
var exportBudget = backup.MaxSize

// logParameters are lowered for the restore transaction, so an error that
// quotes a rejected row never reaches the server log. The backend role
// holds SET on them (GRANT SET ON PARAMETER, deploy/database-init.sh).
var logParameters = []string{"log_min_messages", "log_min_error_statement"}

// SealedCheck verifies, inside a restore's transaction, the records a
// package owns: that every value it sealed with master.key opens with the
// restored key (unseal opens a value sealed for purpose, as Unseal does),
// and that stored values pass the package's own validation.
type SealedCheck func(ctx context.Context, tx pgx.Tx, unseal func(purpose string, sealed []byte) error) error

// RegisterSealedCheck adds the check of a package that seals values with
// Seal or keeps validated records; registering the same name again
// replaces it. Packages register in their constructors, so a restore
// checks every package the server runs.
func (s *Service) RegisterSealedCheck(name string, check SealedCheck) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	s.sealedChecks[name] = check
}

// OnRestore adds a function that runs after a restore commits, so a
// package reloads state it keeps in memory; the same name replaces it.
func (s *Service) OnRestore(name string, hook func(context.Context)) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	s.restoreHooks[name] = hook
}

// WithBackupSlot runs fn while it holds the only backup slot: one backup or
// restore at a time, from the start of an upload until its restore ends, so
// concurrent uploads never pile up in memory (each may hold 64 MiB and
// scrypt needs 256 MiB).
func (s *Service) WithBackupSlot(ctx context.Context, fn func() error) error {
	select {
	case s.backupSlots <- struct{}{}:
		defer func() { <-s.backupSlots }()
		return fn()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Backup is a created backup file.
type Backup struct {
	Data      []byte
	CreatedAt time.Time
}

// CreateBackup checks the session, the shared security-operation limit,
// that two-step verification is on, the passphrase, the current password
// and an authenticator code (consuming its time step), and then exports and
// encrypts the backup.
func (s *Service) CreateBackup(ctx context.Context, token, password, code, passphrase string, application backup.Application) (Backup, error) {
	if _, err := s.requireSession(ctx, s.db, token); err != nil {
		return Backup{}, err
	}
	if err := s.limit(ctx, "security:"+digest(token), 15, 5*time.Minute); err != nil {
		return Backup{}, err
	}
	record, err := s.requireSession(ctx, s.db, token)
	if err != nil {
		return Backup{}, err
	}
	if !record.TwoFactorEnabled {
		return Backup{}, failure("TWO_FACTOR_REQUIRED", 409)
	}
	if !validPassword(passphrase) {
		return Backup{}, failure("WEAK_PASSPHRASE", 400)
	}
	if len(password) > 1024 || !s.passwordMatches(ctx, record.password, password) {
		return Backup{}, failure("INVALID_PASSWORD", 403)
	}
	_, err = database.Transact(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		record, err := s.requireSession(ctx, tx, token)
		if err != nil {
			return struct{}{}, err
		}
		if !record.TwoFactorEnabled {
			return struct{}{}, failure("TWO_FACTOR_REQUIRED", 409)
		}
		secret, err := decrypt(s.masterKey(), record.secret)
		if err != nil {
			return struct{}{}, err
		}
		counter, valid := totpCounter(secret, code, s.now(), record.last)
		if !valid {
			return struct{}{}, failure("INVALID_CODE", 400)
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET last_totp_step=$1 WHERE id=$2", counter, record.ID)
		return struct{}{}, err
	})
	if err != nil {
		return Backup{}, err
	}
	var created Backup
	err = s.WithBackupSlot(ctx, func() error {
		manifest, err := s.exportTables(ctx)
		if err != nil {
			return err
		}
		manifest.Application = application
		data, err := backup.Encrypt(passphrase, backup.Archive{Manifest: manifest, Key: s.masterKey()})
		if errors.Is(err, backup.ErrTooLarge) {
			return failure("BACKUP_TOO_LARGE", 413)
		}
		created = Backup{Data: data, CreatedAt: manifest.CreatedAt}
		return err
	})
	return created, err
}

// budgetWriter collects COPY output until the shared budget runs out.
type budgetWriter struct {
	buffer bytes.Buffer
	left   *int
}

var errOverBudget = errors.New("backup: over budget")

func (b *budgetWriter) Write(data []byte) (int, error) {
	if len(data) > *b.left {
		return 0, errOverBudget
	}
	*b.left -= len(data)
	return b.buffer.Write(data)
}

// exportTables copies every exported table in one read-only snapshot. Each
// COPY writes into what is left of one budget and stops when it is spent.
func (s *Service) exportTables(ctx context.Context) (backup.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseBudget)
	defer cancel()
	manifest := backup.Manifest{Excluded: slices.Clone(excludedTables)}
	left := exportBudget
	err := database.Snapshot(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		manifest.CreatedAt = s.now().UTC()
		if err := tx.QueryRow(ctx, "SELECT version FROM schema_version").Scan(&manifest.SchemaVersion); err != nil {
			return err
		}
		if manifest.SchemaVersion != len(migrations) {
			return fmt.Errorf("backup: database schema version %d differs from this build", manifest.SchemaVersion)
		}
		for _, name := range exportedAt(manifest.SchemaVersion) {
			columns, err := tableColumns(ctx, tx, name)
			if err != nil {
				return err
			}
			data := &budgetWriter{left: &left}
			tag, err := tx.Conn().PgConn().CopyTo(ctx, data, "COPY "+copyTarget(name, columns)+" TO STDOUT")
			if errors.Is(err, errOverBudget) {
				return failure("BACKUP_TOO_LARGE", 413)
			}
			if err != nil {
				return err
			}
			manifest.Tables = append(manifest.Tables, backup.Table{Name: name, Columns: columns, Rows: tag.RowsAffected(), Data: data.buffer.Bytes()})
		}
		return nil
	})
	return manifest, err
}

// copyTarget is `table (column, …)` with quoted identifiers.
func copyTarget(table string, columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = pgx.Identifier{column}.Sanitize()
	}
	return pgx.Identifier{table}.Sanitize() + " (" + strings.Join(quoted, ", ") + ")"
}

type pgxQueryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func collectStrings(ctx context.Context, q pgxQueryer, query string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// tableColumns returns the columns of a table in the current schema, in
// their order.
func tableColumns(ctx context.Context, q pgxQueryer, table string) ([]string, error) {
	columns, err := collectStrings(ctx, q, `SELECT a.attname FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid
 WHERE c.relnamespace=current_schema()::regnamespace AND c.relname=$1 AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`, table)
	if err == nil && len(columns) == 0 {
		err = fmt.Errorf("backup: table %s does not exist", table)
	}
	return columns, err
}

// schemaTables lists the tables of the current schema except
// schema_version.
func schemaTables(ctx context.Context, q pgxQueryer) ([]string, error) {
	return collectStrings(ctx, q, "SELECT tablename FROM pg_tables WHERE schemaname=current_schema() AND tablename<>'schema_version' ORDER BY tablename")
}

// schemaObjects describes every object of a schema by kind and name:
// relations (tables, indexes, sequences, views), constraints, functions,
// types of their own, and triggers.
func schemaObjects(ctx context.Context, q pgxQueryer, schema string) ([]string, error) {
	objects, err := collectStrings(ctx, q, `
SELECT 'class:'||c.relkind::text||':'||c.relname FROM pg_class c WHERE c.relnamespace=$1::regnamespace
UNION ALL SELECT 'constraint:'||r.relname||':'||con.conname||':'||con.contype::text FROM pg_constraint con JOIN pg_class r ON r.oid=con.conrelid WHERE con.connamespace=$1::regnamespace
UNION ALL SELECT 'function:'||p.proname FROM pg_proc p WHERE p.pronamespace=$1::regnamespace
UNION ALL SELECT 'type:'||t.typname FROM pg_type t WHERE t.typnamespace=$1::regnamespace AND t.typcategory<>'A'
 AND NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.reltype=t.oid)
UNION ALL SELECT 'trigger:'||c.relname||':'||g.tgname FROM pg_trigger g JOIN pg_class c ON c.oid=g.tgrelid WHERE NOT g.tgisinternal AND c.relnamespace=$1::regnamespace`, schema)
	slices.Sort(objects)
	return objects, err
}

// DecryptBackup reads an uploaded backup. Callers hold the backup slot.
// Errors are API errors: BACKUP_PASSPHRASE_INVALID, BACKUP_INVALID,
// BACKUP_TOO_NEW, BACKUP_TOO_LARGE.
func (s *Service) DecryptBackup(source io.Reader, passphrase string) (backup.Archive, error) {
	archive, err := backup.Decrypt(source, passphrase)
	switch {
	case err == nil:
		return archive, nil
	case errors.Is(err, backup.ErrPassphrase):
		return archive, failure("BACKUP_PASSPHRASE_INVALID", 400)
	case errors.Is(err, backup.ErrTooNew):
		return archive, failure("BACKUP_TOO_NEW", 409)
	case errors.Is(err, backup.ErrTooLarge):
		return archive, failure("BACKUP_TOO_LARGE", 413)
	}
	return archive, failure("BACKUP_INVALID", 400)
}

// LimitRestore charges one attempt against the setup limit of a client
// address (30 per 5 minutes, shared with setup); the restore route calls it
// before it reads anything.
func (s *Service) LimitRestore(ctx context.Context, ip string) error {
	return s.limit(ctx, "setup-ip:"+ip, 30, 5*time.Minute)
}

// CheckRestoreToken checks the setup token before a restore reads the file.
func (s *Service) CheckRestoreToken(ctx context.Context, token string) error {
	_, err := s.validSetupToken(ctx, token)
	return err
}

// CheckRestore is LimitRestore and CheckRestoreToken.
func (s *Service) CheckRestore(ctx context.Context, token, ip string) error {
	if err := s.LimitRestore(ctx, ip); err != nil {
		return err
	}
	return s.CheckRestoreToken(ctx, token)
}

// Restored describes a restored backup.
type Restored struct {
	CreatedAt     time.Time
	SchemaVersion int
	Application   backup.Application
}

// Restore replaces the data of a console without data with a decrypted
// backup and switches to its master.key. Callers run CheckRestore first.
// The setup token is consumed in the restore transaction, which also
// confirms that the console holds no data.
func (s *Service) Restore(ctx context.Context, token string, archive backup.Archive) (Restored, error) {
	manifest := archive.Manifest
	if manifest.SchemaVersion > len(migrations) {
		return Restored{}, failure("BACKUP_TOO_NEW", 409)
	}
	if err := classify(manifest); err != nil {
		return Restored{}, err
	}
	if len(archive.Key) != backup.KeySize {
		return Restored{}, failure("BACKUP_INVALID", 400)
	}
	if len(token) != 43 {
		return Restored{}, failure("SETUP_TOKEN_INVALID", 403)
	}
	ctx, cancel := context.WithTimeout(ctx, databaseBudget)
	defer cancel()
	key := slices.Clone(archive.Key)
	var tables []string
	options := database.PgxOptions{
		AdvisoryLock: migrationLock,
		LockTimeout:  restoreLockTimeout,
		// The table list is read before BEGIN, so the transaction's first
		// statement can be the LOCK and its snapshot starts after the wait.
		// Tables change only under the migration lock, which is held.
		Before: func(ctx context.Context, conn *pgx.Conn) error {
			var err error
			tables, err = schemaTables(ctx, conn)
			return err
		},
		Around: func(commit, rollback func() error) error { return s.switchKey(key, commit, rollback) },
	}
	_, err := database.TransactPgx(ctx, s.db, options, func(ctx context.Context, tx pgx.Tx) (struct{}, error) {
		return struct{}{}, s.restoreTables(ctx, tx, tables, token, archive)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			// A lock wait timed out: another request held a table.
			return Restored{}, failure("SERVICE_UNAVAILABLE", 503)
		}
		return Restored{}, err
	}
	s.hooksMu.Lock()
	hooks := make([]func(context.Context), 0, len(s.restoreHooks))
	for _, hook := range s.restoreHooks {
		hooks = append(hooks, hook)
	}
	s.hooksMu.Unlock()
	for _, hook := range hooks {
		hook(context.WithoutCancel(ctx))
	}
	return Restored{CreatedAt: manifest.CreatedAt.UTC(), SchemaVersion: manifest.SchemaVersion, Application: manifest.Application}, nil
}

// classify checks the manifest's tables against this build, independently
// of the database: every permanent exclusion is excluded, every excluded
// name is one this build excludes, and every imported table is one this
// build exports for the backup's schema version. Rows are never imported
// into an excluded table.
func classify(manifest backup.Manifest) error {
	invalid := failure("BACKUP_INVALID", 400)
	for _, name := range permanentExclusions {
		if !slices.Contains(manifest.Excluded, name) {
			return invalid
		}
	}
	for _, name := range manifest.Excluded {
		if !slices.Contains(excludedTables, name) {
			return invalid
		}
	}
	exported := exportedAt(manifest.SchemaVersion)
	for _, table := range manifest.Tables {
		if !slices.Contains(exported, table.Name) || slices.Contains(excludedTables, table.Name) {
			return invalid
		}
	}
	return nil
}

func (s *Service) restoreTables(ctx context.Context, tx pgx.Tx, tables []string, token string, archive backup.Archive) error {
	manifest := archive.Manifest
	invalid := failure("BACKUP_INVALID", 400)
	quoted := make([]string, len(tables))
	for i, table := range tables {
		quoted[i] = pgx.Identifier{table}.Sanitize()
	}
	locked := append([]string{"schema_version"}, quoted...)
	if _, err := tx.Exec(ctx, "LOCK TABLE "+strings.Join(locked, ", ")+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	// Errors that quote a rejected row (COPY, constraints) are not logged.
	for _, parameter := range logParameters {
		var allowed bool
		if err := tx.QueryRow(ctx, "SELECT has_parameter_privilege($1, 'SET')", parameter).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("restore: the database role may not set %s; grant it with GRANT SET ON PARAMETER (deploy/database-init.sh)", parameter)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config($1, 'panic', true)", parameter); err != nil {
			return err
		}
	}
	// Only a new console is restored: apart from the excluded tables,
	// every table must be empty. Without accounts nothing can be sealed,
	// so the key written before COMMIT never orphans a sealed value.
	for i, table := range tables {
		if slices.Contains(excludedTables, table) {
			continue
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+quoted[i]+")").Scan(&exists); err != nil {
			return err
		}
		if exists {
			return failure("SETUP_COMPLETE", 409)
		}
	}
	consumed, err := tx.Exec(ctx, "DELETE FROM setup_tokens WHERE token_hash=$1 AND expires_at>$2", digest(token), s.now())
	if err != nil {
		return err
	}
	if consumed.RowsAffected() != 1 {
		return failure("SETUP_TOKEN_INVALID", 403)
	}
	if err := s.compareSchema(ctx, tx); err != nil {
		return err
	}
	// Recreate the schema at the backup's version. Dropped together and
	// without CASCADE: an object the build does not own that depends on a
	// table aborts the restore. This also empties the excluded tables.
	if len(quoted) > 0 {
		if _, err := tx.Exec(ctx, "DROP TABLE "+strings.Join(quoted, ", ")); err != nil {
			return err
		}
	}
	if err := runMigrations(ctx, tx, 0, manifest.SchemaVersion); err != nil {
		return err
	}
	// The manifest must name exactly the tables of that version, each with
	// exactly its columns, in foreign-key order.
	present, err := schemaTables(ctx, tx)
	if err != nil {
		return err
	}
	named := slices.Clone(manifest.Excluded)
	for _, table := range manifest.Tables {
		named = append(named, table.Name)
	}
	slices.Sort(named)
	if !slices.Equal(named, present) {
		return invalid
	}
	if err := checkOrder(ctx, tx, manifest); err != nil {
		return err
	}
	for _, table := range manifest.Tables {
		columns, err := tableColumns(ctx, tx, table.Name)
		if err != nil {
			return err
		}
		if !slices.Equal(columns, table.Columns) || !backup.ValidCopy(table.Data, len(table.Columns), table.Rows) {
			return invalid
		}
		tag, err := tx.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(table.Data), "COPY "+copyTarget(table.Name, table.Columns)+" FROM STDIN")
		if err != nil {
			return invalidData(err)
		}
		if tag.RowsAffected() != table.Rows {
			return invalid
		}
	}
	if err := runMigrations(ctx, tx, manifest.SchemaVersion, len(migrations)); err != nil {
		return invalidData(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE schema_version SET version=$1", len(migrations)); err != nil {
		return err
	}
	var accounts bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM users)").Scan(&accounts); err != nil {
		return err
	}
	if !accounts {
		return invalid
	}
	if _, err := tx.Exec(ctx, "INSERT INTO master_key(sha256) VALUES($1)", fingerprint(archive.Key)); err != nil {
		return err
	}
	return s.checkSealed(ctx, tx, archive.Key)
}

// compareSchema builds this build's schema in a scratch schema of the same
// transaction and requires the destination to hold exactly the same
// objects, so nothing the build does not own is dropped or kept.
func (s *Service) compareSchema(ctx context.Context, tx pgx.Tx) error {
	var current, path string
	if err := tx.QueryRow(ctx, "SELECT current_schema(), current_setting('search_path')").Scan(&current, &path); err != nil {
		return err
	}
	scratch := pgx.Identifier{scratchSchema}.Sanitize()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+scratch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('search_path', $1, true)", scratch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schemaVersionTable); err != nil {
		return err
	}
	if err := runMigrations(ctx, tx, 0, len(migrations)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('search_path', $1, true)", path); err != nil {
		return err
	}
	expected, err := schemaObjects(ctx, tx, scratchSchema)
	if err != nil {
		return err
	}
	actual, err := schemaObjects(ctx, tx, current)
	if err != nil {
		return err
	}
	// The scratch schema holds only what was just created in it.
	if _, err := tx.Exec(ctx, "DROP SCHEMA "+scratch+" CASCADE"); err != nil {
		return err
	}
	if !slices.Equal(expected, actual) {
		return fmt.Errorf("restore: the database holds objects this build does not own; refusing to replace it")
	}
	return nil
}

// checkOrder requires that every imported table follows the tables it
// references, whatever their row counts, and references no excluded table.
func checkOrder(ctx context.Context, tx pgx.Tx, manifest backup.Manifest) error {
	rows, err := tx.Query(ctx, `SELECT r.relname, p.relname FROM pg_constraint c
 JOIN pg_class r ON r.oid=c.conrelid JOIN pg_class p ON p.oid=c.confrelid
 WHERE c.contype='f' AND r.relnamespace=current_schema()::regnamespace`)
	if err != nil {
		return err
	}
	type reference struct{ child, parent string }
	references, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reference, error) {
		var value reference
		return value, row.Scan(&value.child, &value.parent)
	})
	if err != nil {
		return err
	}
	position := map[string]int{}
	for i, table := range manifest.Tables {
		position[table.Name] = i
	}
	for _, ref := range references {
		child, imported := position[ref.child]
		if !imported || ref.child == ref.parent {
			continue
		}
		parent, ok := position[ref.parent]
		if !ok || parent > child {
			return failure("BACKUP_INVALID", 400)
		}
	}
	return nil
}

// invalidData reports rows the database refuses (malformed values,
// violated constraints, a wrong load order) as an invalid backup; other
// errors, such as a serialization failure, stay as they are.
func invalidData(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return failure("BACKUP_INVALID", 400)
	}
	return err
}

// runMigrations applies migrations[from:to] inside tx.
func runMigrations(ctx context.Context, tx pgx.Tx, from, to int) error {
	for version := from; version < to; version++ {
		if _, err := tx.Conn().PgConn().Exec(ctx, migrations[version]).ReadAll(); err != nil {
			return err
		}
	}
	return nil
}

// checkSealed opens every sealed value with the restored key: the TOTP
// secrets here and the records of every registered package.
func (s *Service) checkSealed(ctx context.Context, tx pgx.Tx, key []byte) error {
	rows, err := tx.Query(ctx, "SELECT totp_secret FROM users WHERE totp_secret IS NOT NULL")
	if err != nil {
		return err
	}
	secrets, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return err
	}
	for _, secret := range secrets {
		if _, err := decrypt(key, secret); err != nil {
			return failure("BACKUP_INVALID", 400)
		}
	}
	unseal := func(purpose string, sealed []byte) error {
		if _, err := unsealWith(key, purpose, sealed); err != nil {
			return failure("BACKUP_INVALID", 400)
		}
		return nil
	}
	s.hooksMu.Lock()
	checks := make([]SealedCheck, 0, len(s.sealedChecks))
	for _, check := range s.sealedChecks {
		checks = append(checks, check)
	}
	s.hooksMu.Unlock()
	for _, check := range checks {
		if err := check(ctx, tx, unseal); err != nil {
			if database.Retryable(err) {
				return err
			}
			// A value that does not open, parse, or validate means the
			// backup holds data this build does not accept.
			return failure("BACKUP_INVALID", 400)
		}
	}
	return nil
}
