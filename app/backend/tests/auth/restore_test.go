package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

// setTable replaces the COPY data and row count of a table in a decrypted
// archive; Restore does not recheck the file's sums, so this is how a
// crafted backup reaches the database checks.
func setTable(t *testing.T, archive *backup.Archive, name, data string, rows int64) {
	t.Helper()
	for i := range archive.Manifest.Tables {
		if archive.Manifest.Tables[i].Name == name {
			archive.Manifest.Tables[i].Data, archive.Manifest.Tables[i].Rows = []byte(data), rows
			return
		}
	}
	t.Fatalf("no table %s in the archive", name)
}

func tableData(t *testing.T, archive backup.Archive, name string) string {
	t.Helper()
	for _, table := range archive.Manifest.Tables {
		if table.Name == name {
			return string(table.Data)
		}
	}
	t.Fatalf("no table %s in the archive", name)
	return ""
}

func decrypted(t *testing.T, data []byte) backup.Archive {
	t.Helper()
	archive, err := backup.Decrypt(bytes.NewReader(data), testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

// unchanged checks that a refused restore left the target as it was: no
// account, the same key on disk, no master.key.previous, the token unused.
func unchanged(t *testing.T, target console, key []byte, token string) {
	t.Helper()
	if countRows(t, target.s, "users") != 0 || countRows(t, target.s, "dns_credentials") != 0 {
		t.Fatal("a refused restore left data behind")
	}
	if !bytes.Equal(target.key(t), key) {
		t.Fatal("a refused restore changed master.key")
	}
	if _, err := os.Stat(filepath.Join(target.dir, "master.key.previous")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused restore left master.key.previous: %v", err)
	}
	if token != "" {
		if _, err := target.s.CheckSetupToken(context.Background(), token, "other-ip"); err != nil {
			t.Fatalf("a refused restore consumed the setup token: %v", err)
		}
	}
}

func TestRestoreImportsOnlyTheTablesThisBuildExports(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	target := newTarget(t)
	key := target.key(t)
	token := issueSetupToken(t, target.s).Token
	ctx := context.Background()
	cases := map[string]func(archive *backup.Archive){
		// An excluded table is never imported, even when the manifest
		// moves it to its tables.
		"sessions imported": func(archive *backup.Archive) {
			archive.Manifest.Excluded = slices.DeleteFunc(archive.Manifest.Excluded, func(name string) bool { return name == "sessions" })
			archive.Manifest.Tables = append(archive.Manifest.Tables, backup.Table{Name: "sessions", Columns: []string{"token_hash", "user_id", "status", "expires_at"}})
		},
		"permanent exclusion missing": func(archive *backup.Archive) {
			archive.Manifest.Excluded = slices.DeleteFunc(archive.Manifest.Excluded, func(name string) bool { return name == "attempts" })
		},
		"exported table excluded": func(archive *backup.Archive) {
			archive.Manifest.Tables = slices.DeleteFunc(archive.Manifest.Tables, func(table backup.Table) bool { return table.Name == "node_docker" })
			archive.Manifest.Excluded = append(archive.Manifest.Excluded, "node_docker")
		},
		// Foreign-key order is checked whatever the row counts: an empty
		// referencing table before its parent is refused too.
		"empty child first": func(archive *backup.Archive) {
			setTable(t, archive, "recovery_codes", "", 0)
			tables := archive.Manifest.Tables
			users, codes := slices.IndexFunc(tables, func(table backup.Table) bool { return table.Name == "users" }),
				slices.IndexFunc(tables, func(table backup.Table) bool { return table.Name == "recovery_codes" })
			tables[users], tables[codes] = tables[codes], tables[users]
		},
	}
	for name, change := range cases {
		archive := decrypted(t, data)
		change(&archive)
		_, err := target.s.Restore(ctx, token, archive)
		var api *auth.APIError
		if !errors.As(err, &api) || api.Code != "BACKUP_INVALID" {
			t.Errorf("%s: got %v, want BACKUP_INVALID", name, err)
		}
	}
	unchanged(t, target, key, token)
}

func TestRestoreNeedsARestoredAccount(t *testing.T) {
	src := newSource(t)
	archive := decrypted(t, src.backup(t))
	setTable(t, &archive, "recovery_codes", "", 0)
	setTable(t, &archive, "users", "", 0)
	target := newTarget(t)
	key := target.key(t)
	token := issueSetupToken(t, target.s).Token
	_, err := target.s.Restore(context.Background(), token, archive)
	expectCode(t, err, "BACKUP_INVALID")
	unchanged(t, target, key, token)
}

func TestRestoreRefusesADatabaseWithForeignObjects(t *testing.T) {
	src := newSource(t)
	archive := decrypted(t, src.backup(t))
	for name, statement := range map[string]string{
		"view":  "CREATE VIEW stray AS SELECT id FROM nodes",
		"index": "CREATE INDEX stray ON users(username)",
		"table": "CREATE TABLE stray (id integer)",
	} {
		target := newTarget(t)
		key := target.key(t)
		target.exec(t, statement)
		token := issueSetupToken(t, target.s).Token
		if _, err := target.s.Restore(context.Background(), token, archive); err == nil {
			t.Errorf("%s: a database with an object the build does not own was replaced", name)
		}
		unchanged(t, target, key, token)
	}
}

func TestRestoredCertificateRecordsAreValidated(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	target := newTarget(t)
	key := target.key(t)
	token := issueSetupToken(t, target.s).Token
	for _, table := range []string{"certificates", "acme_accounts"} {
		archive := decrypted(t, data)
		text := tableData(t, archive, table)
		altered := strings.Replace(text, "https://acme.test/dir", "http://acme.test/dir", 1)
		if altered == text {
			t.Fatalf("%s holds no directory to alter", table)
		}
		setTable(t, &archive, table, altered, 1)
		_, err := target.s.Restore(context.Background(), token, archive)
		expectCode(t, err, "BACKUP_INVALID")
	}
	archive := decrypted(t, data)
	setTable(t, &archive, "certificates", strings.Replace(tableData(t, archive, "certificates"), `["example.test"]`, `["exa mple.test"]`, 1), 1)
	_, err := target.s.Restore(context.Background(), token, archive)
	expectCode(t, err, "BACKUP_INVALID")
	unchanged(t, target, key, token)
}

// A row the database rejects is quoted in the error, so the restore keeps
// such errors out of the server log. The test database's log must show a
// control error and not the rejected row's sentinel.
func TestRejectedRowsStayOutOfTheDatabaseLog(t *testing.T) {
	container := os.Getenv("VPN_TEST_DATABASE_CONTAINER")
	if container == "" {
		t.Fatal("VPN_TEST_DATABASE_CONTAINER is not set: run the tests through scripts/test-database.py")
	}
	random := make([]byte, 8)
	rand.Read(random)
	sentinel, control := "SENTINEL"+hex.EncodeToString(random), "CONTROL"+hex.EncodeToString(random)
	src := newSource(t)
	archive := decrypted(t, src.backup(t))
	nodes := tableData(t, archive, "nodes")
	altered := strings.Replace(nodes, "\tactive\t", "\t"+sentinel+"\t", 1)
	if altered == nodes {
		t.Fatal("the nodes row has no status to alter")
	}
	setTable(t, &archive, "nodes", altered, 1)
	target := newTarget(t)
	token := issueSetupToken(t, target.s).Token
	_, err := target.s.Restore(context.Background(), token, archive)
	expectCode(t, err, "BACKUP_INVALID")
	// The same server logs an ordinary failed statement with its text.
	target.s.Database().Exec("SELECT '" + control + "'::integer")
	deadline := time.Now().Add(10 * time.Second)
	for {
		logs, err := exec.Command("docker", "logs", container).CombinedOutput()
		if err != nil {
			t.Fatalf("docker logs: %v", err)
		}
		if bytes.Contains(logs, []byte(control)) {
			if bytes.Contains(logs, []byte(sentinel)) {
				t.Fatal("the rejected row reached the database log")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the control error never reached the database log, so the check proves nothing")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Key switch failures, injected at each stage: a failed directory sync
// after the rename and a COMMIT the server refuses leave the target as it
// was; a COMMIT whose answer is lost is settled from the fingerprint.
func TestKeySwitchFailuresKeepKeyAndDataTogether(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	target := newTarget(t)
	key := target.key(t)
	ctx := context.Background()
	injected := errors.New("injected failure")
	for _, stage := range []string{"renamed master.key.previous", "renamed master.key", "commit"} {
		token := issueSetupToken(t, target.s).Token
		// The fault fires once, so putting the previous key back works.
		fired := false
		remove := auth.SetKeyFault(func(at string) error {
			if at == stage && !fired {
				fired = true
				return injected
			}
			return nil
		})
		_, err := target.s.Restore(ctx, token, decrypted(t, data))
		remove()
		if !errors.Is(err, injected) {
			t.Fatalf("%s: got %v", stage, err)
		}
		unchanged(t, target, key, token)
		if err := target.s.Ready(ctx); err != nil {
			t.Fatalf("%s: the service is not ready after a refused restore: %v", stage, err)
		}
	}
	// The COMMIT went through but its answer was lost: the fingerprint
	// read on a fresh connection shows it committed.
	token := issueSetupToken(t, target.s).Token
	remove := auth.SetKeyFault(func(at string) error {
		if at == "acknowledgement" {
			return injected
		}
		return nil
	})
	_, err := target.s.Restore(ctx, token, decrypted(t, data))
	remove()
	if err != nil {
		t.Fatalf("a committed restore whose answer was lost: %v", err)
	}
	if !bytes.Equal(target.key(t), src.key(t)) {
		t.Fatal("master.key is not the restored key")
	}
	if _, err := os.Stat(filepath.Join(target.dir, "master.key.previous")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("master.key.previous outlived a settled restore")
	}
	if _, err := target.s.Login(ctx, "test-user", testPassword, "", "test-ip"); err != nil {
		t.Fatalf("sign-in after the settled restore: %v", err)
	}
}

// At startup, master.key must match the fingerprint the database records;
// master.key.previous is put back only when it matches, and otherwise the
// service refuses to start.
func TestStartupSettlesOrRefusesAKeyThatDoesNotMatch(t *testing.T) {
	src := newSource(t)
	target := newTarget(t)
	if _, err := target.restore(t, src.backup(t), testPassphrase); err != nil {
		t.Fatal(err)
	}
	restored := target.key(t)
	other := make([]byte, 32)
	rand.Read(other)
	keyPath, previousPath := filepath.Join(target.dir, "master.key"), filepath.Join(target.dir, "master.key.previous")
	open := func() (*auth.Service, error) {
		return auth.Open(context.Background(), target.dir, testdb.Connect(t, testdb.Server(t, currentDatabase(t, target))))
	}
	// An interrupted restore that never committed: the new key on disk,
	// the database's own key kept as master.key.previous.
	os.WriteFile(keyPath, other, 0600)
	os.WriteFile(previousPath, restored, 0600)
	service, err := open()
	if err != nil {
		t.Fatalf("a matching master.key.previous must be put back: %v", err)
	}
	service.Close()
	if !bytes.Equal(target.key(t), restored) {
		t.Fatal("master.key is not the key the database records")
	}
	if _, err := os.Stat(previousPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("master.key.previous was kept after it was put back")
	}
	// A key that matches nothing is refused, and nothing is changed.
	for name, previous := range map[string][]byte{"no previous key": nil, "a previous key that does not match": other} {
		os.WriteFile(keyPath, other, 0600)
		os.Remove(previousPath)
		if previous != nil {
			os.WriteFile(previousPath, previous, 0600)
		}
		if service, err := open(); err == nil || !strings.Contains(err.Error(), "does not match") {
			if service != nil {
				service.Close()
			}
			t.Fatalf("%s: got %v", name, err)
		}
		if !bytes.Equal(target.key(t), other) {
			t.Fatalf("%s: a refused start changed master.key", name)
		}
	}
	os.Remove(previousPath)
	os.WriteFile(keyPath, restored, 0600)
}

func TestOneBackupOperationAtATime(t *testing.T) {
	target := newTarget(t)
	held, release := make(chan struct{}), make(chan struct{})
	go target.s.WithBackupSlot(context.Background(), func() error {
		close(held)
		<-release
		return nil
	})
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := target.s.WithBackupSlot(ctx, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second operation ran while the slot was held: %v", err)
	}
	close(release)
}

func TestExportStopsAtItsBudget(t *testing.T) {
	src := newSource(t)
	defer auth.SetExportBudget(512)()
	*src.now = src.now.Add(30 * time.Second)
	body := `{"password":"` + testPassword + `","code":"` + otpCode(t, src.secret, *src.now) + `","passphrase":"` + testPassphrase + `"}`
	req := httptest.NewRequest("POST", "http://console.local/api/backups", strings.NewReader(body))
	req.Header.Set("Origin", "http://console.local")
	req.Header.Set("X-Requested-With", "Veilpost")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: src.session})
	response := httptest.NewRecorder()
	backupRouter(src.console).ServeHTTP(response, req)
	if response.Code != 413 || !strings.Contains(response.Body.String(), "BACKUP_TOO_LARGE") || response.Header().Get("Content-Disposition") != "" {
		t.Fatalf("over budget: %d %s", response.Code, response.Header().Get("Content-Type"))
	}
}

// rawUpload sends a hand-built multipart body to the restore route.
func rawUpload(router http.Handler, contentType string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "http://console.local/api/auth/setup/restore", bytes.NewReader(body))
	req.Header.Set("Origin", "http://console.local")
	req.Header.Set("X-Requested-With", "Veilpost")
	req.Header.Set("Content-Type", contentType)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func multipartBody(token, passphrase string, file []byte, epilogue string) []byte {
	var body bytes.Buffer
	for _, part := range []struct{ name, value, filename string }{{"token", token, ""}, {"passphrase", passphrase, ""}, {"backup", string(file), "b.age"}} {
		body.WriteString("--boundary\r\nContent-Disposition: form-data; name=\"" + part.name + "\"")
		if part.filename != "" {
			body.WriteString("; filename=\"" + part.filename + "\"\r\nContent-Type: application/octet-stream")
		}
		body.WriteString("\r\n\r\n" + part.value + "\r\n")
	}
	body.WriteString("--boundary--\r\n" + epilogue)
	return body.Bytes()
}

func TestHTTPRestoreBudgets(t *testing.T) {
	src := newSource(t)
	data := src.backup(t)
	const contentType = "multipart/form-data; boundary=boundary"

	// The setup limit is charged when the request arrives, before its body
	// is parsed: 30 garbage bodies spend it.
	limited := newTarget(t)
	router := backupRouter(limited)
	for i := range 30 {
		if response := rawUpload(router, contentType, []byte("not multipart at all")); response.Code == 429 {
			t.Fatalf("request %d was limited early", i+1)
		}
	}
	if response := rawUpload(router, contentType, []byte("not multipart at all")); response.Code != 429 {
		t.Fatalf("the 31st request: %d", response.Code)
	}

	target := newTarget(t)
	key := target.key(t)
	router = backupRouter(target)
	token := issueSetupToken(t, target.s).Token
	// Before the token is valid the request gets only a small budget.
	padded := append(bytes.Repeat([]byte("preamble line\r\n"), 4096), multipartBody(token, testPassphrase, data, "")...)
	if response := rawUpload(router, contentType, padded); response.Code != 413 {
		t.Fatalf("a long preamble: %d %s", response.Code, response.Body.String())
	}
	// Nothing but a short epilogue may follow the closing boundary.
	if response := rawUpload(router, contentType, multipartBody(token, testPassphrase, data, strings.Repeat("e", 16<<10))); response.Code != 400 {
		t.Fatalf("a long epilogue: %d %s", response.Code, response.Body.String())
	}
	unchanged(t, target, key, token)
	// The file part has its own ciphertext limit, and the request its own.
	restoreLimits := auth.SetUploadLimits(1024, 1<<20)
	response := rawUpload(router, contentType, multipartBody(token, testPassphrase, data, ""))
	restoreLimits()
	if response.Code != 413 || !strings.Contains(response.Body.String(), "BACKUP_TOO_LARGE") {
		t.Fatalf("a file over the ciphertext limit: %d %s", response.Code, response.Body.String())
	}
	restoreLimits = auth.SetUploadLimits(1<<20, 4096)
	response = rawUpload(router, contentType, multipartBody(token, testPassphrase, data, ""))
	restoreLimits()
	if response.Code != 413 {
		t.Fatalf("a request over its limit: %d %s", response.Code, response.Body.String())
	}
	unchanged(t, target, key, token)
	if response := rawUpload(router, contentType, multipartBody(token, testPassphrase, data, "\r\n")); response.Code != 200 {
		t.Fatalf("a well-formed upload with a short epilogue: %d %s", response.Code, response.Body.String())
	}
}
