package database_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

// Two transactions that each read the whole table and then insert form a
// write skew that serializable isolation refuses. The conflict is forced by
// letting both read before either writes; the loser is retried and then
// sees the winner's row.
func TestSerializationConflictIsRetried(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	if _, err := db.Exec("CREATE TABLE items (id integer PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	var retried atomic.Int32
	database.OnRetry(func() { retried.Add(1) })
	t.Cleanup(func() { database.OnRetry(nil) })
	var read sync.WaitGroup
	read.Add(2)
	seen := make([][]int, 2)
	var mu sync.Mutex
	var wait sync.WaitGroup
	for worker := range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			first := true
			_, err := database.Transact(ctx, db, func(tx *sql.Tx) (struct{}, error) {
				var count int
				if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM items").Scan(&count); err != nil {
					return struct{}{}, err
				}
				mu.Lock()
				seen[worker] = append(seen[worker], count)
				mu.Unlock()
				if first {
					first = false
					read.Done()
					read.Wait()
				}
				_, err := tx.ExecContext(ctx, "INSERT INTO items(id) VALUES($1)", count*10+worker)
				return struct{}{}, err
			})
			if err != nil {
				t.Errorf("worker %d: %v", worker, err)
			}
		}()
	}
	wait.Wait()
	var rows int
	db.QueryRow("SELECT count(*) FROM items").Scan(&rows)
	if retried.Load() < 1 || rows != 2 {
		t.Fatalf("retries %d, rows %d, counts seen %v", retried.Load(), rows, seen)
	}
	// The retried attempt saw the committed row of the other transaction.
	if !slicesHave(seen, []int{0, 1}) {
		t.Fatalf("counts seen: %v", seen)
	}
}

func slicesHave(seen [][]int, want []int) bool {
	for _, counts := range seen {
		if len(counts) == len(want) && counts[0] == want[0] && counts[len(counts)-1] == want[1] {
			return true
		}
	}
	return false
}

func TestRetryIsBoundedAndOnlyForConflicts(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{"40001", "40P01"} {
		attempts := 0
		_, err := database.Retry(ctx, func() (int, error) {
			attempts++
			return 0, &pgconn.PgError{Code: code}
		})
		if !errors.Is(err, database.ErrConflict) || attempts != database.Attempts {
			t.Fatalf("%s: %v after %d attempts", code, err, attempts)
		}
	}
	attempts := 0
	other := &pgconn.PgError{Code: "23505"}
	if _, err := database.Retry(ctx, func() (int, error) { attempts++; return 0, other }); !errors.Is(err, other) || attempts != 1 {
		t.Fatalf("a unique violation was retried: %v after %d attempts", err, attempts)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := database.Retry(canceled, func() (int, error) { return 0, &pgconn.PgError{Code: "40001"} }); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled retry: %v", err)
	}
}

// Connection errors name the address, never the password or the role.
func TestConnectionErrorsCarryNoCredentials(t *testing.T) {
	cfg := testdb.Server(t, "postgres")
	wrong := filepath.Join(t.TempDir(), "password")
	const secret = "not-the-password-of-the-test-role"
	if err := os.WriteFile(wrong, []byte(secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.PasswordFile = wrong
	_, err := database.Open(context.Background(), cfg, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), cfg.Address()) || !strings.Contains(err.Error(), "28P01") {
		t.Fatalf("wrong password: %v", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "user=") {
		t.Fatalf("the error leaks connection parameters: %v", err)
	}
	cfg.PasswordFile = filepath.Join(t.TempDir(), "missing")
	if _, err := database.Open(context.Background(), cfg, time.Second); err == nil || strings.Contains(err.Error(), cfg.PasswordFile) {
		t.Fatalf("missing password file: %v", err)
	}
	unreachable := database.Config{Host: "127.0.0.1", Port: 1, Name: "veilpost", User: "veilpost", PasswordFile: wrong}
	if _, err := database.Open(context.Background(), unreachable, 2*time.Second); err == nil || err.Error() != "database at 127.0.0.1:1 is unreachable" {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	valid := database.Config{Host: "database", Port: 5432, Name: "veilpost", User: "veilpost"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []database.Config{
		{Host: "bad host", Port: 5432, Name: "veilpost", User: "veilpost"},
		{Host: "database", Port: 0, Name: "veilpost", User: "veilpost"},
		{Host: "database", Port: 5432, Name: "Veilpost; DROP", User: "veilpost"},
		{Host: "database", Port: 5432, Name: "veilpost", User: "a b"},
	} {
		if bad.Validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
