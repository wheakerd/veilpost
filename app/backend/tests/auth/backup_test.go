package auth_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/gin-gonic/gin"
	"github.com/wheakerd/veilpost/app/backend/internal/apps"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
	"github.com/wheakerd/veilpost/app/backend/internal/certs"
	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

const testPassphrase = "throwaway-backup-passphrase"

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// console is a store with the packages that seal values, as the server
// runs them, so a restore checks their sealed records too.
type console struct {
	s   *auth.Service
	dir string
	now *time.Time
	// proxyPushes counts the certificate module's change notifications,
	// which make the production proxy rebuild its configuration.
	proxyPushes *atomic.Int32
}

func newConsole(t *testing.T, now time.Time) console {
	t.Helper()
	t.Cleanup(backup.SetWorkFactor(10))
	dir := t.TempDir()
	service, err := testdb.Auth(t, testdb.Create(t), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	clock := now
	service.SetClock(func() time.Time { return clock })
	catalog, err := apps.LoadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	apps.New(service, catalog)
	pushes := &atomic.Int32{}
	certs.New(service, discard).OnChange(func() { pushes.Add(1) })
	return console{s: service, dir: dir, now: &clock, proxyPushes: pushes}
}

func (c console) key(t *testing.T) []byte {
	t.Helper()
	key, err := os.ReadFile(filepath.Join(c.dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func (c console) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := c.s.Database().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (c console) seal(t *testing.T, purpose, value string) []byte {
	t.Helper()
	sealed, err := c.s.Seal(purpose, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// source is a console with an administrator who has two-step
// verification, and a row in every exported table, sealed values included.
type source struct {
	console
	session string
	secret  string
}

func newSource(t *testing.T) source {
	t.Helper()
	c := newConsole(t, time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC))
	ctx := context.Background()
	if err := c.s.CreateUser(ctx, "test-user", testPassword); err != nil {
		t.Fatal(err)
	}
	login, err := c.s.Login(ctx, "test-user", testPassword, "", "test-ip")
	if err != nil {
		t.Fatal(err)
	}
	enabled, setup, _ := setupMFA(t, c.s, login.Token, *c.now)
	*c.now = c.now.Add(30 * time.Second)
	future := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	c.exec(t, "INSERT INTO nodes(id,name,status,public_key,created_at,enrolled_at) VALUES('node-1','edge','active',$1,$2,$2)", []byte("public-key-bytes-of-32-characters"), *c.now)
	c.exec(t, "INSERT INTO node_enrollments(token_hash,node_id,expires_at) VALUES('enroll-hash','node-1',$1)", future)
	c.exec(t, "INSERT INTO agent_nonces(node_id,nonce,expires_at) VALUES('node-1','nonce-1',$1)", future)
	c.exec(t, `INSERT INTO node_docker(node_id,sources) VALUES('node-1','["official"]')`)
	settings, err := json.Marshal(apps.StoredSettings{
		Values:  map[string]json.RawMessage{"port": json.RawMessage("443")},
		Secrets: map[string][]byte{"password": c.seal(t, apps.SealPurpose("hysteria2", "password"), "app-secret")},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.exec(t, "INSERT INTO installed_apps(app_id,version,settings,installed_at,updated_at) VALUES('hysteria2','1.0',$1,$2,$2)", string(settings), *c.now)
	c.exec(t, "INSERT INTO dns_credentials(id,name,provider,secrets,created_at,updated_at) VALUES('cred-1','dns','cloudflare',$1,$2,$2)",
		c.seal(t, certs.CredentialPurpose("cred-1"), `{"apiToken":"provider-secret"}`), *c.now)
	c.exec(t, "INSERT INTO acme_accounts(id,directory_url,email,private_key,eab,created_at) VALUES('acct-1','https://acme.test/dir','ops@example.test',$1,$2,$3)",
		c.seal(t, certs.AccountKeyPurpose("acct-1"), "account-key"), c.seal(t, "acme-eab:acct-1", "eab-key"), *c.now)
	c.exec(t, `INSERT INTO certificates(id,domains,ca_directory,acme_account_id,dns_credential_id,status,not_before,not_after,certificate_pem,private_key,renew_at,created_at,updated_at)
 VALUES('cert-1','["example.test"]','https://acme.test/dir','acct-1','cred-1','valid',$1,$2,'chain',$3,$2,$1,$1)`,
		*c.now, future, c.seal(t, certs.CertificateKeyPurpose("cert-1"), "certificate-key"))
	return source{console: c, session: enabled.Token, secret: setup.Secret}
}

func (src source) backup(t *testing.T) []byte {
	t.Helper()
	*src.now = src.now.Add(30 * time.Second)
	created, err := src.s.CreateBackup(context.Background(), src.session, testPassword, otpCode(t, src.secret, *src.now), testPassphrase, backup.Application{Version: "test", Commit: "c"})
	if err != nil {
		t.Fatal(err)
	}
	return created.Data
}

// restore runs the three steps of the restore endpoint on a new token.
func (c console) restore(t *testing.T, data []byte, passphrase string) (auth.Restored, error) {
	t.Helper()
	ctx := context.Background()
	token := issueSetupToken(t, c.s)
	if err := c.s.CheckRestore(ctx, token.Token, "test-ip"); err != nil {
		return auth.Restored{}, err
	}
	var restored auth.Restored
	err := c.s.WithBackupSlot(ctx, func() error {
		archive, err := c.s.DecryptBackup(bytes.NewReader(data), passphrase)
		if err != nil {
			return err
		}
		restored, err = c.s.Restore(ctx, token.Token, archive)
		return err
	})
	return restored, err
}

func newTarget(t *testing.T) console {
	t.Helper()
	return newConsole(t, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
}

// fingerprint is an order-independent digest of a table's rows.
func fingerprint(t *testing.T, c console, table string) (string, int) {
	t.Helper()
	var digest string
	var count int
	err := c.s.Database().QueryRow(fmt.Sprintf(`SELECT coalesce(md5(string_agg(r::text, E'\n' ORDER BY r::text)),''), count(*) FROM %s r`, table)).Scan(&digest, &count)
	if err != nil {
		t.Fatal(err)
	}
	return digest, count
}

func catalogTables(t *testing.T, c console) []string {
	t.Helper()
	rows, err := c.s.Database().Query("SELECT tablename FROM pg_tables WHERE schemaname=current_schema() AND tablename<>'schema_version' ORDER BY tablename")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		rows.Scan(&name)
		tables = append(tables, name)
	}
	return tables
}

func manifestOf(t *testing.T, data []byte) backup.Manifest {
	t.Helper()
	archive, err := backup.Decrypt(bytes.NewReader(data), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	return archive.Manifest
}

// Every table of the schema must be exported or deliberately excluded, and
// exported tables come in foreign-key order. A new table fails here until
// it is classified in store.go.
func TestBackupCoversEverySchemaTable(t *testing.T) {
	src := newSource(t)
	manifest := manifestOf(t, src.backup(t))
	var exported []string
	for _, table := range manifest.Tables {
		exported = append(exported, table.Name)
	}
	if !slices.Equal(manifest.Excluded, []string{"sessions", "setups", "setup_tokens", "attempts", "master_key"}) {
		t.Fatalf("excluded tables: %v", manifest.Excluded)
	}
	classified := append(slices.Clone(exported), manifest.Excluded...)
	slices.Sort(classified)
	if present := catalogTables(t, src.console); !slices.Equal(classified, present) {
		t.Fatalf("schema tables %v, but the backup exports %v and excludes %v", present, exported, manifest.Excluded)
	}
	rows, err := src.s.Database().Query(`SELECT c.conrelid::regclass::text, c.confrelid::regclass::text FROM pg_constraint c
 JOIN pg_class r ON r.oid=c.conrelid WHERE c.contype='f' AND r.relnamespace=current_schema()::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent string
		rows.Scan(&child, &parent)
		childAt, parentAt := slices.Index(exported, child), slices.Index(exported, parent)
		if childAt >= 0 && (parentAt < 0 || parentAt > childAt) {
			t.Errorf("%s references %s, which must be exported before it", child, parent)
		}
	}
	if manifest.SchemaVersion != auth.SchemaVersion() || manifest.Application.Version != "test" {
		t.Fatalf("manifest versions: schema %d, application %q", manifest.SchemaVersion, manifest.Application.Version)
	}
}

func TestBackupRoundTripRestoresEveryTableAndTheKey(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	manifest := manifestOf(t, data)
	target := newTarget(t)
	before := target.key(t)
	var hooks atomic.Int32
	target.s.OnRestore("test", func(context.Context) { hooks.Add(1) })
	restored, err := target.restore(t, data, testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	if restored.SchemaVersion != auth.SchemaVersion() || !restored.CreatedAt.Equal(manifest.CreatedAt) || restored.Application.Version != "test" || hooks.Load() != 1 || target.proxyPushes.Load() == 0 {
		t.Fatalf("restore result %+v, hooks %d, proxy pushes %d", restored, hooks.Load(), target.proxyPushes.Load())
	}
	for _, table := range manifest.Tables {
		want, count := fingerprint(t, src.console, table.Name)
		got, _ := fingerprint(t, target, table.Name)
		if count == 0 {
			t.Errorf("the source must hold a row in every exported table; %s is empty", table.Name)
		}
		if got != want {
			t.Errorf("table %s differs after the restore", table.Name)
		}
	}
	for _, table := range manifest.Excluded {
		if _, count := fingerprint(t, target, table); count != 0 && table != "master_key" {
			t.Errorf("%s must be empty after a restore, has %d rows", table, count)
		}
	}
	// master_key records the fingerprint of the restored key.
	var recorded string
	sum := sha256.Sum256(src.key(t))
	if err := target.s.Database().QueryRow("SELECT sha256 FROM master_key").Scan(&recorded); err != nil || recorded != hex.EncodeToString(sum[:]) {
		t.Fatalf("the recorded fingerprint is not the restored key's: %v", err)
	}
	if key := target.key(t); !bytes.Equal(key, src.key(t)) || bytes.Equal(key, before) {
		t.Fatal("master.key on disk must be the backup's")
	}
	// The key in memory switched too: sealed values open, and the
	// administrator signs in with the old password and authenticator.
	var sealed []byte
	if err := target.s.Database().QueryRow("SELECT secrets FROM dns_credentials WHERE id='cred-1'").Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if plain, err := target.s.Unseal(certs.CredentialPurpose("cred-1"), sealed); err != nil || string(plain) != `{"apiToken":"provider-secret"}` {
		t.Fatalf("sealed credential after the restore: %v", err)
	}
	ctx := context.Background()
	login, err := target.s.Login(ctx, "test-user", testPassword, "", "test-ip")
	if err != nil || login.Session.Status != "mfa_required" {
		t.Fatalf("sign-in with the old password: %+v %v", login.Session, err)
	}
	verified, err := target.s.Verify(ctx, login.Token, "totp", otpCode(t, src.secret, *target.now))
	if err != nil || verified.Session.Status != "authenticated" {
		t.Fatalf("authenticator code after the restore: %v", err)
	}
	// A reopened store (a restarted backend) reads the restored key.
	reopened, err := auth.Open(ctx, target.dir, testdb.Connect(t, testdb.Server(t, currentDatabase(t, target))))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if plain, err := reopened.Unseal(certs.CredentialPurpose("cred-1"), sealed); err != nil || len(plain) == 0 {
		t.Fatalf("restarted store cannot open sealed values: %v", err)
	}
}

func currentDatabase(t *testing.T, c console) string {
	t.Helper()
	var name string
	if err := c.s.Database().QueryRow("SELECT current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// Sessions and setup tokens from before a restore, on either console,
// cannot act afterwards.
func TestStateFromBeforeTheRestoreCannotAct(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	target := newTarget(t)
	ctx := context.Background()
	earlier := issueSetupToken(t, target.s)
	if _, err := target.restore(t, data, testPassphrase); err != nil {
		t.Fatal(err)
	}
	if session, err := target.s.Session(ctx, src.session); err != nil || session.Status != "anonymous" {
		t.Fatalf("a session of the source console must not exist on the restored one: %+v %v", session, err)
	}
	if _, err := target.s.Authorize(ctx, src.session); err == nil {
		t.Fatal("a source session authorized a request")
	}
	_, err := target.s.CompleteSetup(ctx, earlier.Token, "intruder", testPassword, "", "test-ip")
	expectCode(t, err, "SETUP_COMPLETE")
	if countRows(t, target.s, "setup_tokens") != 0 || countRows(t, target.s, "users") != 1 {
		t.Fatal("setup tokens must be cleared and no account added")
	}
	_, err = target.s.IssueSetupToken(ctx)
	if err == nil {
		t.Fatal("a restored console must not issue setup tokens")
	}
}

func TestWrongPassphraseAndAlteredFilesChangeNothing(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	target := newTarget(t)
	key := target.key(t)
	_, err := target.restore(t, data, "a-different-passphrase")
	expectCode(t, err, "BACKUP_PASSPHRASE_INVALID")
	altered := slices.Clone(data)
	altered[len(altered)-40] ^= 1
	_, err = target.restore(t, altered, testPassphrase)
	expectCode(t, err, "BACKUP_INVALID")
	_, err = target.restore(t, data[:len(data)-1], testPassphrase)
	expectCode(t, err, "BACKUP_INVALID")
	// A backup whose key does not open its sealed records is refused after
	// loading, inside the transaction, so nothing is kept.
	archive, err := backup.Decrypt(bytes.NewReader(data), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	rand.Read(archive.Key)
	token := issueSetupToken(t, target.s)
	_, err = target.s.Restore(context.Background(), token.Token, archive)
	expectCode(t, err, "BACKUP_INVALID")
	if !bytes.Equal(target.key(t), key) || countRows(t, target.s, "users") != 0 || countRows(t, target.s, "dns_credentials") != 0 {
		t.Fatal("a refused restore changed the console")
	}
	if _, err := target.s.CheckSetupToken(context.Background(), token.Token, "other-ip"); err != nil {
		t.Fatalf("a refused restore must not consume the setup token: %v", err)
	}
	// Rows that are not framed as the table's columns never reach the
	// database.
	archive, _ = backup.Decrypt(bytes.NewReader(data), testPassphrase)
	setTable(t, &archive, "nodes", "not\ta\tnode\trow\n", 1)
	_, err = target.s.Restore(context.Background(), token.Token, archive)
	expectCode(t, err, "BACKUP_INVALID")
}

func TestNewerSchemaIsRefusedAndOlderIsMigratedForward(t *testing.T) {
	ctx := context.Background()
	// A backup from a build one schema step ahead.
	remove := auth.AppendMigration("ALTER TABLE users ADD COLUMN display_name text NOT NULL DEFAULT 'restored'")
	newer := newSource(t)
	newerData := newer.backup(t)
	remove()
	target := newTarget(t)
	_, err := target.restore(t, newerData, testPassphrase)
	expectCode(t, err, "BACKUP_TOO_NEW")
	if countRows(t, target.s, "users") != 0 {
		t.Fatal("a newer backup changed the console")
	}
	// A backup of this schema restored by a build one step ahead: loaded at
	// its own version, then migrated forward.
	older := newSource(t).backup(t)
	defer auth.AppendMigration("ALTER TABLE users ADD COLUMN display_name text NOT NULL DEFAULT 'migrated'")()
	ahead := newTarget(t)
	restored, err := ahead.restore(t, older, testPassphrase)
	if err != nil || restored.SchemaVersion != auth.SchemaVersion()-1 {
		t.Fatalf("older backup: %+v %v", restored, err)
	}
	var version int
	var name string
	if err := ahead.s.Database().QueryRowContext(ctx, "SELECT version FROM schema_version").Scan(&version); err != nil || version != auth.SchemaVersion() {
		t.Fatalf("schema version after the restore: %d %v", version, err)
	}
	if err := ahead.s.Database().QueryRowContext(ctx, "SELECT display_name FROM users WHERE username='test-user'").Scan(&name); err != nil || name != "migrated" {
		t.Fatalf("the restored rows must pass through the newer migration: %q %v", name, err)
	}
}

func TestRestoreNeverReplacesAConsoleWithData(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	archive, err := backup.Decrypt(bytes.NewReader(data), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The source console has accounts: no token is issued, and a token
	// planted in its table does not help.
	if _, err := src.s.IssueSetupToken(ctx); err == nil {
		t.Fatal("a console with accounts issued a setup token")
	}
	planted := testToken()
	src.exec(t, "INSERT INTO setup_tokens(token_hash,expires_at) VALUES($1,$2)", auth.Digest(planted), src.now.Add(time.Minute))
	expectCode(t, src.s.CheckRestore(ctx, planted, "test-ip"), "SETUP_COMPLETE")
	before, _ := fingerprint(t, src.console, "users")
	_, err = src.s.Restore(ctx, planted, archive)
	expectCode(t, err, "SETUP_COMPLETE")
	if after, _ := fingerprint(t, src.console, "users"); after != before {
		t.Fatal("a refused restore changed the accounts")
	}
	// A console without accounts but with other data is not new either.
	target := newTarget(t)
	target.exec(t, "INSERT INTO nodes(id,name,status,created_at) VALUES('n','n','pending',now())")
	token := issueSetupToken(t, target.s)
	_, err = target.s.Restore(ctx, token.Token, archive)
	expectCode(t, err, "SETUP_COMPLETE")
}

func TestConcurrentRestoresAndSetupLeaveOneOwner(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	archive, err := backup.Decrypt(bytes.NewReader(data), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for round := range 3 {
		target := newTarget(t)
		tokens := make([]auth.SetupToken, 6)
		for i := range tokens {
			tokens[i] = issueSetupToken(t, target.s)
		}
		results := race(len(tokens), func(i int) error {
			// Half restore, half create an administrator through setup.
			if i%2 == 0 {
				_, err := target.s.Restore(ctx, tokens[i].Token, archive)
				return err
			}
			_, err := target.s.CompleteSetup(ctx, tokens[i].Token, fmt.Sprintf("admin-%d", i), testPassword, "", fmt.Sprintf("ip-%d", i))
			return err
		})
		if succeeded := outcomes(t, results, "SETUP_COMPLETE", "SETUP_TOKEN_INVALID"); succeeded != 1 {
			t.Fatalf("round %d: %d operations succeeded: %v", round, succeeded, results)
		}
		restoredWon := slices.IndexFunc(results, func(err error) bool { return err == nil })%2 == 0
		users := countRows(t, target.s, "users")
		key := target.key(t)
		if restoredWon && (users != 1 || !bytes.Equal(key, archive.Key)) {
			t.Fatalf("round %d: restore won but %d accounts, key switched %v", round, users, bytes.Equal(key, archive.Key))
		}
		if !restoredWon && (users != 1 || bytes.Equal(key, archive.Key) || countRows(t, target.s, "dns_credentials") != 0) {
			t.Fatalf("round %d: setup won but the backup was partly restored", round)
		}
	}
}

func TestCreatingABackupNeedsPasswordCodeAndTwoFactor(t *testing.T) {
	src := newSource(t)
	ctx := context.Background()
	app := backup.Application{Version: "test"}
	*src.now = src.now.Add(30 * time.Second)
	code := otpCode(t, src.secret, *src.now)
	_, err := src.s.CreateBackup(ctx, src.session, testPassword, code, "short", app)
	expectCode(t, err, "WEAK_PASSPHRASE")
	_, err = src.s.CreateBackup(ctx, src.session, "wrong-password-for-tests", code, testPassphrase, app)
	expectCode(t, err, "INVALID_PASSWORD")
	_, err = src.s.CreateBackup(ctx, src.session, testPassword, wrongOTP(t, src.secret, *src.now), testPassphrase, app)
	expectCode(t, err, "INVALID_CODE")
	if _, err = src.s.CreateBackup(ctx, src.session, testPassword, code, testPassphrase, app); err != nil {
		t.Fatal(err)
	}
	// The same code cannot be used twice.
	_, err = src.s.CreateBackup(ctx, src.session, testPassword, code, testPassphrase, app)
	expectCode(t, err, "INVALID_CODE")
	_, err = src.s.CreateBackup(ctx, testToken(), testPassword, code, testPassphrase, app)
	expectCode(t, err, "SESSION_EXPIRED")
	// The shared security-operation budget: 15 per 5 minutes per session.
	for i := 0; i < 10; i++ {
		src.s.CreateBackup(ctx, src.session, "wrong-password-for-tests", code, testPassphrase, app)
	}
	_, err = src.s.CreateBackup(ctx, src.session, testPassword, code, testPassphrase, app)
	expectCode(t, err, "TOO_MANY_ATTEMPTS")
	// Without two-step verification there is nothing to check a code with.
	plain := newTarget(t)
	if err := plain.s.CreateUser(ctx, "plain-user", testPassword); err != nil {
		t.Fatal(err)
	}
	login, err := plain.s.Login(ctx, "plain-user", testPassword, "", "test-ip")
	if err != nil {
		t.Fatal(err)
	}
	_, err = plain.s.CreateBackup(ctx, login.Token, testPassword, "123456", testPassphrase, app)
	expectCode(t, err, "TWO_FACTOR_REQUIRED")
}

func backupRouter(c console) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := &auth.Handler{Service: c.s, Development: true, Logger: discard, Build: backup.Application{Version: "http-test"}}
	handler.Register(router.Group("/api/auth"))
	handler.RegisterBackups(router.Group("/api/backups"))
	return router
}

func upload(t *testing.T, router *gin.Engine, parts [][2]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range parts {
		if part[0] == "backup" {
			file, _ := writer.CreateFormFile("backup", "veilpost-backup.age")
			file.Write([]byte(part[1]))
		} else {
			writer.WriteField(part[0], part[1])
		}
	}
	writer.Close()
	req := httptest.NewRequest("POST", "http://console.local/api/auth/setup/restore", &body)
	req.Header.Set("Origin", "http://console.local")
	req.Header.Set("X-Requested-With", "Veilpost")
	req.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func TestHTTPBackupDownloadAndRestoreUpload(t *testing.T) {
	src := newSource(t)
	*src.now = src.now.Add(30 * time.Second)
	request := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://console.local/api/backups", strings.NewReader(body))
		req.Header.Set("Origin", "http://console.local")
		req.Header.Set("X-Requested-With", "Veilpost")
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: src.session})
		response := httptest.NewRecorder()
		backupRouter(src.console).ServeHTTP(response, req)
		return response
	}
	if response := request(`{"password":"x","code":"1","passphrase":"y","extra":1}`); response.Code != 400 {
		t.Fatalf("unknown fields: %d", response.Code)
	}
	body, _ := json.Marshal(map[string]string{"password": testPassword, "code": otpCode(t, src.secret, *src.now), "passphrase": testPassphrase})
	response := request(string(body))
	if response.Code != 200 || response.Header().Get("Content-Type") != "application/octet-stream" || response.Header().Get("Cache-Control") != "no-store" ||
		!strings.HasPrefix(response.Header().Get("Content-Disposition"), `attachment; filename="veilpost-backup-20261119T`) ||
		!bytes.HasPrefix(response.Body.Bytes(), []byte("age-encryption.org/v1\n")) {
		t.Fatalf("download: %d %v", response.Code, response.Header())
	}
	data := response.Body.Bytes()
	if manifestOf(t, data).Application.Version != "http-test" {
		t.Fatal("the manifest must name the build")
	}

	target := newTarget(t)
	router := backupRouter(target)
	token := issueSetupToken(t, target.s)
	// The token comes first and is checked before the file is read.
	if response := upload(t, router, [][2]string{{"token", testToken()}, {"passphrase", testPassphrase}, {"backup", string(data)}}); response.Code != 403 || !strings.Contains(response.Body.String(), "SETUP_TOKEN_INVALID") {
		t.Fatalf("unknown token: %d %s", response.Code, response.Body.String())
	}
	if response := upload(t, router, [][2]string{{"passphrase", testPassphrase}, {"token", token.Token}, {"backup", string(data)}}); response.Code != 400 {
		t.Fatalf("parts out of order: %d", response.Code)
	}
	if response := upload(t, router, [][2]string{{"token", token.Token}, {"passphrase", "wrong-passphrase-here"}, {"backup", string(data)}}); response.Code != 400 || !strings.Contains(response.Body.String(), "BACKUP_PASSPHRASE_INVALID") {
		t.Fatalf("wrong passphrase: %d %s", response.Code, response.Body.String())
	}
	if response := upload(t, router, [][2]string{{"token", token.Token}, {"passphrase", testPassphrase}, {"backup", "not a backup"}}); response.Code != 400 || !strings.Contains(response.Body.String(), "BACKUP_INVALID") {
		t.Fatalf("not a backup: %d %s", response.Code, response.Body.String())
	}
	if response := upload(t, router, [][2]string{{"token", token.Token}, {"passphrase", testPassphrase}, {"backup", string(data)}, {"extra", "x"}}); response.Code != 400 || countRows(t, target.s, "users") != 0 {
		t.Fatalf("a trailing part: %d", response.Code)
	}
	response = upload(t, router, [][2]string{{"token", token.Token}, {"passphrase", testPassphrase}, {"backup", string(data)}})
	var restored struct {
		CreatedAt          string `json:"createdAt"`
		SchemaVersion      int    `json:"schemaVersion"`
		ApplicationVersion string `json:"applicationVersion"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &restored) != nil || restored.SchemaVersion != auth.SchemaVersion() || restored.ApplicationVersion != "http-test" {
		t.Fatalf("restore: %d %s", response.Code, response.Body.String())
	}
	if response := upload(t, router, [][2]string{{"token", token.Token}, {"passphrase", testPassphrase}, {"backup", string(data)}}); response.Code != 409 || !strings.Contains(response.Body.String(), "SETUP_COMPLETE") {
		t.Fatalf("second restore: %d %s", response.Code, response.Body.String())
	}
	// JSON is not accepted by the upload route, and multipart is not
	// accepted by the JSON routes.
	req := httptest.NewRequest("POST", "http://console.local/api/auth/setup/restore", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://console.local")
	req.Header.Set("X-Requested-With", "Veilpost")
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	if recorder.Code != 403 {
		t.Fatalf("JSON restore: %d", recorder.Code)
	}
}

func TestHTTPRestoreRefusesOversizedUploads(t *testing.T) {
	target := newTarget(t)
	token := issueSetupToken(t, target.s)
	// A well-formed archive whose one table is just below the limit, so
	// the whole file passes it: the size, not the content, ends it.
	recipient, _ := age.NewScryptRecipient(testPassphrase)
	recipient.SetWorkFactor(10)
	var file bytes.Buffer
	encrypted, _ := age.Encrypt(&file, recipient)
	archive := tar.NewWriter(encrypted)
	manifest := []byte(`{"format":"veilpost-backup","formatVersion":1,"application":{"version":"v","commit":"c"},"schemaVersion":1,` +
		`"createdAt":"2026-11-29T12:00:00Z","excluded":[],"tables":[{"name":"users","columns":["id"],"rows":0,"sha256":"` + strings.Repeat("0", 64) + `"}]}`)
	for _, entry := range []struct {
		name string
		data []byte
	}{{"veilpost-backup/manifest.json", manifest}, {"veilpost-backup/master.key", make([]byte, 32)}, {"veilpost-backup/tables/001-users.copy", make([]byte, backup.MaxSize-100)}} {
		archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: entry.name, Mode: 0600, Size: int64(len(entry.data))})
		archive.Write(entry.data)
	}
	archive.Close()
	encrypted.Close()
	response := upload(t, backupRouter(target), [][2]string{{"token", token.Token}, {"passphrase", testPassphrase}, {"backup", file.String()}})
	if response.Code != 413 || !strings.Contains(response.Body.String(), "BACKUP_TOO_LARGE") {
		t.Fatalf("oversized upload: %d %s", response.Code, response.Body.String())
	}
}
