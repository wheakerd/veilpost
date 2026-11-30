package auth_test

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

type entry struct {
	mode     os.FileMode
	size     int64
	modified int64
}

func snapshot(t *testing.T, dir string) map[string]entry {
	t.Helper()
	files := map[string]entry{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		files[path] = entry{info.Mode(), info.Size(), info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A data directory that already holds master.key, like the development
// stack's old volume with its SQLite file, is only read: nothing in it is
// created, changed or removed.
func TestExistingDataDirectoryIsOnlyRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	rand.Read(key)
	for name, data := range map[string][]byte{"master.key": key, "auth.sqlite": []byte("old SQLite data"), "auth.sqlite-wal": nil} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot(t, dir)
	service, err := testdb.Auth(t, testdb.Create(t), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if err := service.CreateUser(context.Background(), "reads-only", testPassword); err != nil {
		t.Fatal(err)
	}
	sealed, err := service.Seal("test:field", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := service.Unseal("test:field", sealed); err != nil || string(plain) != "value" {
		t.Fatalf("the existing key is used: %q %v", plain, err)
	}
	after := snapshot(t, dir)
	if len(after) != len(before) {
		t.Fatalf("the data directory changed: %d entries before, %d after", len(before), len(after))
	}
	for path, was := range before {
		if after[path] != was {
			t.Fatalf("%s changed: %+v → %+v", path, was, after[path])
		}
	}
}
