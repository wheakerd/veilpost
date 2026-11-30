// Package testdb gives each Go test its own database on the disposable
// PostgreSQL server of the test run. scripts/test-database.py starts that
// server and names it in VPN_TEST_DATABASE_ADDR, VPN_TEST_DATABASE_USER and
// VPN_TEST_DATABASE_PASSWORD_FILE; `make test` and `make -C app/backend test`
// run the tests through it. Without them the tests fail rather than skip.
package testdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

// Server returns the settings of the test run's server for database name.
func Server(t testing.TB, name string) database.Config {
	t.Helper()
	address, user, passwordFile := os.Getenv("VPN_TEST_DATABASE_ADDR"), os.Getenv("VPN_TEST_DATABASE_USER"), os.Getenv("VPN_TEST_DATABASE_PASSWORD_FILE")
	if address == "" || user == "" || passwordFile == "" {
		t.Fatal("no test database: run the Go tests through scripts/test-database.py (make test, or make -C app/backend test)")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("VPN_TEST_DATABASE_ADDR: %v", err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("VPN_TEST_DATABASE_ADDR: %v", err)
	}
	return database.Config{Host: host, Port: number, Name: name, User: user, PasswordFile: passwordFile}
}

// Create makes an empty database owned by the test role and drops it,
// with every remaining connection, when the test ends.
func Create(t testing.TB) database.Config {
	t.Helper()
	ctx := context.Background()
	maintenance, err := database.Open(ctx, Server(t, "postgres"), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { maintenance.Close() })
	suffix := make([]byte, 8)
	rand.Read(suffix)
	name := "veilpost_test_" + hex.EncodeToString(suffix)
	quoted := pgx.Identifier{name}.Sanitize()
	// The test role creates, owns and drops it.
	if _, err := maintenance.ExecContext(ctx, "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := maintenance.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)"); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	return Server(t, name)
}

// Connect opens a connection pool to the database of cfg and closes it when
// the test ends; closing it earlier is harmless.
func Connect(t testing.TB, cfg database.Config) *sql.DB {
	t.Helper()
	db, err := database.Open(context.Background(), cfg, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// Open creates a test database and returns a connection pool to it.
func Open(t testing.TB) *sql.DB {
	t.Helper()
	return Connect(t, Create(t))
}

// Auth opens the authentication store on a new connection to cfg with
// master.key in dir.
func Auth(t testing.TB, cfg database.Config, dir string) (*auth.Service, error) {
	t.Helper()
	return auth.Open(context.Background(), dir, Connect(t, cfg))
}

// Service opens the authentication store on a new test database with
// master.key in a new temporary directory.
func Service(t testing.TB) *auth.Service {
	t.Helper()
	service, err := Auth(t, Create(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	return service
}
