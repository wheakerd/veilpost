package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

// migrations[i] upgrades the schema from version i to i+1. Append new steps;
// never edit a released one.
var migrations = []string{schemaV1, schemaV2}

// schemaV1 is the whole schema of the first release. Timestamps are
// timestamptz in UTC; binary values are bytea; settings, Docker sources and
// certificate names are JSON text.
//
//   - Authentication: accounts, sessions, pending two-step setups, recovery
//     codes, rate-limit buckets and first-run setup tokens (setup.go).
//     Tokens and codes are stored only as SHA-256 hashes.
//   - Nodes: only their Ed25519 public key; enrollment tokens as SHA-256
//     hashes; agent_nonces remembers signed-request nonces until their
//     timestamp falls outside the accepted clock skew.
//   - The software store: a row exists only while an app is installed;
//     sensitive settings are sealed with master.key (internal/apps).
//   - DNS provider credentials, ACME accounts and certificates
//     (internal/certs): secrets, ACME account and EAB keys and certificate
//     private keys are sealed with master.key; certificate_pem holds only
//     the public chain. A credential referenced by a certificate cannot be
//     deleted.
const schemaV1 = `
CREATE TABLE users (
 id text PRIMARY KEY, username text NOT NULL UNIQUE, password_hash text NOT NULL,
 totp_secret bytea, last_totp_step bigint NOT NULL DEFAULT -1
);
CREATE TABLE sessions (
 token_hash text PRIMARY KEY, user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 status text NOT NULL CHECK(status IN ('authenticated','mfa_required')), expires_at timestamptz NOT NULL
);
CREATE INDEX sessions_user ON sessions(user_id);
CREATE INDEX sessions_expiry ON sessions(expires_at);
CREATE TABLE setups (
 id text PRIMARY KEY, session_hash text NOT NULL UNIQUE REFERENCES sessions(token_hash) ON DELETE CASCADE,
 secret bytea NOT NULL, expires_at timestamptz NOT NULL
);
CREATE INDEX setups_expiry ON setups(expires_at);
CREATE TABLE recovery_codes (
 user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE, code_hash text NOT NULL,
 PRIMARY KEY(user_id,code_hash)
);
CREATE TABLE attempts (bucket text PRIMARY KEY, count integer NOT NULL, expires_at timestamptz NOT NULL);
CREATE INDEX attempts_expiry ON attempts(expires_at);
CREATE TABLE setup_tokens (token_hash text PRIMARY KEY, expires_at timestamptz NOT NULL);
CREATE INDEX setup_tokens_expiry ON setup_tokens(expires_at);

CREATE TABLE nodes (
 id text PRIMARY KEY, name text NOT NULL,
 status text NOT NULL CHECK(status IN ('pending','active','revoked')),
 public_key bytea, agent_version text, config_version bigint NOT NULL DEFAULT 0,
 created_at timestamptz NOT NULL, enrolled_at timestamptz, revoked_at timestamptz, last_seen_at timestamptz
);
CREATE UNIQUE INDEX nodes_public_key ON nodes(public_key) WHERE public_key IS NOT NULL;
CREATE TABLE node_enrollments (
 token_hash text PRIMARY KEY, node_id text NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
 expires_at timestamptz NOT NULL, used_at timestamptz
);
CREATE INDEX node_enrollments_node ON node_enrollments(node_id);
CREATE INDEX node_enrollments_expiry ON node_enrollments(expires_at);
CREATE TABLE agent_nonces (
 node_id text NOT NULL REFERENCES nodes(id) ON DELETE CASCADE, nonce text NOT NULL, expires_at timestamptz NOT NULL,
 PRIMARY KEY(node_id,nonce)
);
CREATE INDEX agent_nonces_expiry ON agent_nonces(expires_at);
CREATE TABLE node_docker (
 node_id text PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
 sources text NOT NULL DEFAULT '[]',
 job_id text, job_source text,
 job_status text CHECK(job_status IN ('queued','running','succeeded','already_installed','failed')),
 job_at timestamptz, job_error text
);

CREATE TABLE installed_apps (
 app_id text PRIMARY KEY, version text NOT NULL, settings text NOT NULL,
 installed_at timestamptz NOT NULL, updated_at timestamptz NOT NULL
);

CREATE TABLE dns_credentials (
 id text PRIMARY KEY, name text NOT NULL,
 provider text NOT NULL CHECK(provider IN ('cloudflare','alidns','tencentcloud','route53')),
 secrets bytea NOT NULL, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL
);
CREATE TABLE acme_accounts (
 id text PRIMARY KEY, directory_url text NOT NULL, email text NOT NULL,
 private_key bytea NOT NULL, account_url text, eab bytea, created_at timestamptz NOT NULL,
 UNIQUE(directory_url,email)
);
CREATE TABLE certificates (
 id text PRIMARY KEY, domains text NOT NULL, ca_directory text NOT NULL,
 acme_account_id text NOT NULL REFERENCES acme_accounts(id),
 dns_credential_id text NOT NULL REFERENCES dns_credentials(id),
 status text NOT NULL CHECK(status IN ('pending','valid','failed','expired')),
 issuer text, not_before timestamptz, not_after timestamptz, certificate_pem text, private_key bytea,
 last_error text, last_error_detail text, last_error_at timestamptz, failures integer NOT NULL DEFAULT 0,
 renew_at timestamptz, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL
);
CREATE INDEX certificates_renew ON certificates(renew_at) WHERE renew_at IS NOT NULL;
CREATE INDEX certificates_credential ON certificates(dns_credential_id);
CREATE INDEX certificates_account ON certificates(acme_account_id);
`

// schemaV2 records the SHA-256 fingerprint of the master.key that opens
// the sealed values, so a key and data that came apart (an interrupted
// restore) are noticed at startup instead of being used together.
const schemaV2 = `
CREATE TABLE master_key (
 id boolean PRIMARY KEY DEFAULT true CHECK(id),
 sha256 text NOT NULL CHECK(sha256 ~ '^[0-9a-f]{64}$')
);
`

// schemaVersionTable is created by migrate before the steps run, so the
// version can be read before any step.
const schemaVersionTable = `CREATE TABLE IF NOT EXISTS schema_version (
 id boolean PRIMARY KEY DEFAULT true CHECK(id), version integer NOT NULL CHECK(version >= 0))`

// Backup classification. Every table of the schema except schema_version
// is either exported or excluded; a test compares the lists with the
// catalog.
//
//   - backupHistory: for each schema version where the list changed, the
//     tables a backup of that version exports, in foreign-key order (a
//     table follows every table it references). A restore imports only the
//     tables listed for the backup's own version.
//   - permanentExclusions: the ephemeral tables no backup ever carries:
//     sessions, pending two-step setups, setup tokens, and rate-limit
//     buckets, so a backup holds no session hashes or client addresses.
//     Every manifest must list them as excluded.
//   - excludedTables: every name a manifest may list as excluded. It only
//     grows, so older backups keep restoring: master_key is excluded
//     because a restore writes the fingerprint of the restored key itself.
var (
	backupTables = []string{
		"users", "recovery_codes",
		"nodes", "node_enrollments", "agent_nonces", "node_docker",
		"installed_apps",
		"dns_credentials", "acme_accounts", "certificates",
	}
	backupHistory = []struct {
		from   int
		tables []string
	}{{1, backupTables}}
	permanentExclusions = []string{"sessions", "setups", "setup_tokens", "attempts"}
	excludedTables      = append(slices.Clone(permanentExclusions), "master_key")
)

// exportedAt returns the tables a backup of schema version exports.
func exportedAt(version int) []string {
	var tables []string
	for _, entry := range backupHistory {
		if entry.from <= version {
			tables = entry.tables
		}
	}
	return tables
}

// migrationLock is the advisory lock key that serializes schema changes
// between processes, such as the server and admin-create.
const migrationLock = 0x7665696c706f7374 // "veilpost"

type User struct {
	ID               string `json:"id"`
	Username         string `json:"username"`
	TwoFactorEnabled bool   `json:"twoFactorEnabled"`
}

type Session struct {
	SetupRequired bool   `json:"setupRequired,omitempty"`
	Status        string `json:"status"`
	User          *User  `json:"user,omitempty"`
	ExpiresAt     string `json:"expiresAt,omitempty"`
}

type Service struct {
	db  *sql.DB
	dir string
	// keyMu guards key: a restore replaces it while it holds the lock
	// around COMMIT, so no request pairs restored data with the old key.
	keyMu sync.RWMutex
	key   []byte
	// unsettled marks a restore whose COMMIT outcome could not be read
	// back; sealed operations and readiness fail until a restart.
	unsettled     bool
	now           func() time.Time
	dummyHash     string
	passwordSlots chan struct{}
	// backupSlots admits one scrypt operation (creating or reading a
	// backup) at a time; each needs 256 MiB.
	backupSlots chan struct{}

	hooksMu      sync.Mutex
	sealedChecks map[string]SealedCheck
	restoreHooks map[string]func(context.Context)
}

// masterKey returns the current master.key. Callers use it for local
// encryption only and never hold it across database work.
func (s *Service) masterKey() []byte {
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	if s.unsettled {
		return nil
	}
	return s.key
}

// Open migrates the database to the schema of this build and reads
// master.key from directory, creating the key only while the database holds
// no schema yet. The Service owns db and closes it in Close.
func Open(ctx context.Context, directory string, db *sql.DB) (*Service, error) {
	service, err := open(ctx, directory, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	return service, nil
}

func open(ctx context.Context, directory string, db *sql.DB) (*Service, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	// A new data directory is created private; an existing one is never
	// changed, only read (and given master.key while it is empty).
	if _, err := os.Stat(absolute); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(absolute, 0700); err != nil {
			return nil, err
		}
		if err := os.Chmod(absolute, 0700); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	version, err := schemaVersion(ctx, db)
	if err != nil {
		return nil, err
	}
	if version > len(migrations) {
		return nil, fmt.Errorf("unsupported database: schema version %d is newer than this build", version)
	}
	key, err := readKey(absolute, version > 0)
	if err != nil {
		return nil, err
	}
	if key, err = migrate(ctx, db, absolute, key); err != nil {
		return nil, err
	}
	return &Service{
		db: db, dir: absolute, key: key, now: time.Now, dummyHash: hashPassword(randomToken(32)),
		passwordSlots: make(chan struct{}, 4), backupSlots: make(chan struct{}, 1),
		sealedChecks: map[string]SealedCheck{}, restoreHooks: map[string]func(context.Context){},
	}, nil
}

// readKey reads master.key, or creates it for a database without schema in a
// data directory that holds nothing else. A database that already has a
// schema keeps its sealed secrets only with the key it was created with, and
// a directory with other files (such as an old auth.sqlite) may belong to
// another key, so in both cases a missing key is an error.
func readKey(directory string, initialized bool) ([]byte, error) {
	keyPath := filepath.Join(directory, "master.key")
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, fs.ErrNotExist) {
		if initialized {
			return nil, fmt.Errorf("encryption key missing for existing database")
		}
		entries, readErr := os.ReadDir(directory)
		if readErr != nil {
			return nil, readErr
		}
		for _, entry := range entries {
			// Temporary key files of an interrupted start are this function's own.
			if !strings.HasPrefix(entry.Name(), ".key-") {
				return nil, fmt.Errorf("encryption key missing: the data directory holds %s but no master.key; restore the key instead of creating a new one", entry.Name())
			}
		}
		key = randomBytes(32)
		file, createErr := os.CreateTemp(directory, ".key-*")
		if createErr != nil {
			return nil, createErr
		}
		defer os.Remove(file.Name())
		if _, err = file.Write(key); err != nil {
			file.Close()
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
		if err = os.Link(file.Name(), keyPath); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		key, err = os.ReadFile(keyPath)
	}
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("cannot read authentication encryption key")
	}
	return key, nil
}

// schemaVersion reads the applied schema version; 0 means no schema.
func schemaVersion(ctx context.Context, db queryer) (int, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT to_regclass('schema_version') IS NOT NULL").Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var version int
	err := db.QueryRowContext(ctx, "SELECT version FROM schema_version").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err == nil && version < 0 {
		return 0, fmt.Errorf("unsupported database: invalid schema version %d", version)
	}
	return version, err
}

// migrate applies the missing steps and then checks master.key against the
// recorded fingerprint (checkKey), returning the key to use. A
// session-level advisory lock on a dedicated connection serializes
// processes that start at the same time, and restores; the steps run in
// one retried serializable transaction.
func migrate(ctx context.Context, db *sql.DB, directory string, key []byte) ([]byte, error) {
	connection, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	if _, err = connection.ExecContext(ctx, "SELECT pg_advisory_lock($1)", int64(migrationLock)); err != nil {
		return nil, err
	}
	defer connection.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", int64(migrationLock))
	_, err = database.Transact(ctx, db, func(tx *sql.Tx) (struct{}, error) {
		if _, err := tx.ExecContext(ctx, schemaVersionTable); err != nil {
			return struct{}{}, err
		}
		version, err := schemaVersion(ctx, tx)
		if err != nil {
			return struct{}{}, err
		}
		if version > len(migrations) {
			return struct{}{}, fmt.Errorf("unsupported database: schema version %d is newer than this build", version)
		}
		if version == len(migrations) {
			return struct{}{}, nil
		}
		for ; version < len(migrations); version++ {
			if _, err := tx.ExecContext(ctx, migrations[version]); err != nil {
				return struct{}{}, err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES($1)
 ON CONFLICT(id) DO UPDATE SET version=excluded.version`, len(migrations))
		return struct{}{}, err
	})
	if err != nil {
		return nil, err
	}
	return checkKey(ctx, db, directory, key)
}

func (s *Service) Close() error { return s.db.Close() }

// Ready reports whether the database answers within two seconds.
func (s *Service) Ready(ctx context.Context) error {
	s.keyMu.RLock()
	unsettled := s.unsettled
	s.keyMu.RUnlock()
	if unsettled {
		return errKeyUnsettled
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.db.PingContext(ctx)
}

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{2,63}$`)

func validPassword(password string) bool {
	return utf8.RuneCountInString(password) >= 12 && len(password) <= 256
}

// CreateUser is the local administrator path (admin-create). Any account
// completes first-run setup, so the setup tokens are deleted with it.
func (s *Service) CreateUser(ctx context.Context, username, password string) error {
	if !usernamePattern.MatchString(username) || !validPassword(password) {
		return fmt.Errorf("username must be 3–64 ASCII letters/digits/._-; password must contain at least 12 characters and at most 256 bytes")
	}
	hash := hashPassword(password)
	_, err := database.Transact(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO users(id,username,password_hash) VALUES($1,$2,$3)", randomToken(16), username, hash); err != nil {
			if database.UniqueViolation(err) {
				return struct{}{}, fmt.Errorf("cannot create account (the username may already exist)")
			}
			return struct{}{}, err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens")
		return struct{}{}, err
	})
	return err
}

// ResetPassword is the local administrator recovery path. It replaces the
// password and revokes every session of the account.
func (s *Service) ResetPassword(ctx context.Context, username, password string) error {
	if !validPassword(password) {
		return fmt.Errorf("password must contain at least 12 characters and at most 256 bytes")
	}
	return s.resetAccount(ctx, username, false, "UPDATE users SET password_hash=$1 WHERE id=$2", hashPassword(password))
}

// ResetTwoFactor removes the verifier and recovery codes of an account whose
// owner lost both, and revokes every session of the account.
func (s *Service) ResetTwoFactor(ctx context.Context, username string) error {
	return s.resetAccount(ctx, username, true, "UPDATE users SET totp_secret=NULL,last_totp_step=-1 WHERE id=$1 AND totp_secret IS NOT NULL")
}

func (s *Service) resetAccount(ctx context.Context, username string, twoFactor bool, update string, args ...any) error {
	if !storable(username) {
		return fmt.Errorf("account not found")
	}
	_, err := database.Transact(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE username=$1", username).Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, fmt.Errorf("account not found")
		} else if err != nil {
			return struct{}{}, err
		}
		result, err := tx.ExecContext(ctx, update, append(append([]any{}, args...), id)...)
		if err != nil {
			return struct{}{}, err
		}
		if count, _ := result.RowsAffected(); count != 1 {
			return struct{}{}, fmt.Errorf("two-step verification is not enabled for this account")
		}
		if twoFactor {
			if _, err = tx.ExecContext(ctx, "DELETE FROM recovery_codes WHERE user_id=$1", id); err != nil {
				return struct{}{}, err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=$1", id)
		return struct{}{}, err
	})
	return err
}

// Prune removes expired sessions, pending setups, rate-limit buckets, setup
// tokens, node enrollment tokens (used or not) and remembered agent request
// nonces.
func (s *Service) Prune(ctx context.Context) error {
	now := s.now()
	for _, table := range []string{"sessions", "setups", "attempts", "setup_tokens", "node_enrollments", "agent_nonces"} {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE expires_at<=$1", now); err != nil {
			return err
		}
	}
	return nil
}

type account struct {
	User
	password string
	secret   []byte
	last     int64
}
type sessionRecord struct {
	account
	status  string
	expires time.Time
}
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// readSession reads an unexpired session and its account.
func (s *Service) readSession(ctx context.Context, db queryer, token string) (sessionRecord, error) {
	var record sessionRecord
	if len(token) != 43 {
		return record, sql.ErrNoRows
	}
	err := db.QueryRowContext(ctx, `SELECT u.id,u.username,u.password_hash,u.totp_secret,u.last_totp_step,s.status,s.expires_at
 FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=$1`, digest(token)).Scan(&record.ID, &record.Username, &record.password, &record.secret, &record.last, &record.status, &record.expires)
	record.TwoFactorEnabled = len(record.secret) > 0
	if err == nil && !record.expires.After(s.now()) {
		return record, sql.ErrNoRows
	}
	return record, err
}

func (s *Service) Session(ctx context.Context, token string) (Session, error) {
	record, err := s.readSession(ctx, s.db, token)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users)").Scan(&exists); err != nil {
			return Session{}, err
		}
		return Session{Status: "anonymous", SetupRequired: !exists}, nil
	}
	if err != nil {
		return Session{}, err
	}
	if record.status == "mfa_required" {
		return Session{Status: record.status, ExpiresAt: formatTime(record.expires)}, nil
	}
	return Session{Status: record.status, User: &record.User}, nil
}

// formatTime renders a stored time for the API: UTC, RFC 3339, at most
// millisecond precision.
func formatTime(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
}

// limit counts one attempt in a bucket in a single atomic statement: a
// bucket whose window has passed starts again at one, so concurrent
// requests never lose a count or share a stale window.
func (s *Service) limit(ctx context.Context, key string, maximum int, window time.Duration) error {
	now := s.now()
	var count int
	err := s.db.QueryRowContext(ctx, `INSERT INTO attempts(bucket,count,expires_at) VALUES($1,1,$2)
 ON CONFLICT(bucket) DO UPDATE SET
 count=CASE WHEN attempts.expires_at<=$3 THEN 1 ELSE attempts.count+1 END,
 expires_at=CASE WHEN attempts.expires_at<=$3 THEN excluded.expires_at ELSE attempts.expires_at END
 RETURNING count`, digest(key), now.Add(window), now).Scan(&count)
	if err != nil {
		return err
	}
	if count > maximum {
		return failure("TOO_MANY_ATTEMPTS", 429)
	}
	return nil
}

func (s *Service) passwordMatches(ctx context.Context, hash, password string) bool {
	select {
	case s.passwordSlots <- struct{}{}:
		defer func() { <-s.passwordSlots }()
		return verifyPassword(hash, password)
	case <-ctx.Done():
		return false
	}
}
