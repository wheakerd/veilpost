package auth_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wheakerd/veilpost/app/backend/internal/database"
	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

// A data directory that holds other files but no master.key (such as the
// old SQLite file of the development volume) never gets a new key, and an
// existing directory keeps its mode.
func TestKeyIsNotCreatedBesideOtherFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.sqlite"), []byte("old data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	service, err := testdb.Auth(t, testdb.Create(t), dir)
	if err == nil {
		service.Close()
		t.Fatal("a new key was accepted beside auth.sqlite")
	}
	if !strings.Contains(err.Error(), "holds auth.sqlite but no master.key") {
		t.Fatalf("error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatal("master.key was created")
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o750 {
		t.Fatalf("the existing directory was changed to %v", info.Mode().Perm())
	}
	// A new directory is created private.
	fresh := filepath.Join(t.TempDir(), "data")
	service, err = testdb.Auth(t, testdb.Create(t), fresh)
	if err != nil {
		t.Fatal(err)
	}
	service.Close()
	if info, _ := os.Stat(fresh); info.Mode().Perm() != 0o700 {
		t.Fatalf("new data directory mode %v", info.Mode().Perm())
	}
}

// A negative schema version is refused by the table and, for a database
// whose table lacks the constraint, before any key is handled.
func TestNegativeSchemaVersionIsRefused(t *testing.T) {
	service, _, _ := fixture(t)
	if _, err := service.Database().Exec("UPDATE schema_version SET version=-1"); database.Code(err) != "23514" {
		t.Fatalf("negative version stored: %v", err)
	}
	cfg := testdb.Create(t)
	db := testdb.Connect(t, cfg)
	if _, err := db.Exec("CREATE TABLE schema_version (id boolean PRIMARY KEY DEFAULT true, version integer NOT NULL); INSERT INTO schema_version(version) VALUES(-3)"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if opened, err := testdb.Auth(t, cfg, dir); err == nil || !strings.Contains(err.Error(), "invalid schema version -3") {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("negative version: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("a key was created for an invalid database")
	}
}

// Text that PostgreSQL cannot hold (NUL, invalid UTF-8) is answered like any
// unknown value, never with a database error.
func TestUnstorableTextIsRefusedBeforeLookup(t *testing.T) {
	s, _, _ := fixture(t)
	ctx := context.Background()
	for _, username := range []string{"test-user\x00", "\x00", "test-\xffuser"} {
		_, err := s.Login(ctx, username, testPassword, "", "nul-ip")
		expectCode(t, err, "INVALID_CREDENTIALS")
		if err := s.ResetPassword(ctx, username, testPassword+"-new"); err == nil || err.Error() != "account not found" {
			t.Fatalf("reset password for %q: %v", username, err)
		}
		if err := s.ResetTwoFactor(ctx, username); err == nil || err.Error() != "account not found" {
			t.Fatalf("reset two-factor for %q: %v", username, err)
		}
	}
	token := loginOK(t, s).Token
	_, _, err := s.Enable(ctx, token, "setup\x00id", "000000")
	expectCode(t, err, "SETUP_EXPIRED")
	_, err = s.CompleteSetup(ctx, testToken(), "admin\x00", testPassword, "", "nul-ip")
	expectCode(t, err, "SETUP_COMPLETE")
}
