// Package database opens the console's PostgreSQL database through
// pgx/v5/stdlib and runs serializable transactions with a bounded retry.
// The password is read from a file and is never part of a connection string,
// an error, or a log line.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Config names the server, the database, the role, and the file that holds
// the role's password (VPN_DATABASE_*).
type Config struct {
	Host         string
	Port         int
	Name         string
	User         string
	PasswordFile string
}

var (
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	namePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

// Validate checks the address, database and role names; the password file
// is checked when the database is opened.
func (c Config) Validate() error {
	if !hostPattern.MatchString(c.Host) && net.ParseIP(c.Host) == nil {
		return errors.New("VPN_DATABASE_HOST must be a host name or an IP address")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("VPN_DATABASE_PORT must be a port between 1 and 65535")
	}
	if !namePattern.MatchString(c.Name) {
		return errors.New("VPN_DATABASE_NAME must be a lower-case PostgreSQL identifier")
	}
	if !namePattern.MatchString(c.User) {
		return errors.New("VPN_DATABASE_USER must be a lower-case PostgreSQL identifier")
	}
	return nil
}

// Address is host:port, for messages that must not carry credentials.
func (c Config) Address() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// ReadPassword returns the first line of the password file.
func ReadPassword(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("cannot read the database password file")
	}
	password, _, _ := strings.Cut(string(data), "\n")
	password = strings.TrimSuffix(password, "\r")
	if password == "" {
		return "", errors.New("the database password file is empty")
	}
	return password, nil
}

func (c Config) connector() (*pgx.ConnConfig, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.PasswordFile) == "" {
		return nil, errors.New("VPN_DATABASE_PASSWORD_FILE must name the file that holds the database password")
	}
	password, err := ReadPassword(c.PasswordFile)
	if err != nil {
		return nil, err
	}
	// Every value is validated above, so none needs quoting. The password
	// is set on the parsed configuration and never enters the string.
	connConfig, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable connect_timeout=5", c.Host, c.Port, c.Name, c.User))
	if err != nil {
		return nil, errors.New("invalid database settings")
	}
	connConfig.Password = password
	connConfig.RuntimeParams["application_name"] = "veilpost-api"
	connConfig.RuntimeParams["timezone"] = "UTC"
	return connConfig, nil
}

// Open connects to the database and waits up to wait for it to accept
// connections. Errors name the address only.
func Open(ctx context.Context, c Config, wait time.Duration) (*sql.DB, error) {
	connConfig, err := c.connector()
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(5 * time.Minute)
	// One deadline covers every attempt, including a ping that hangs.
	waiting, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		attempt, cancelAttempt := context.WithTimeout(waiting, 5*time.Second)
		err = db.PingContext(attempt)
		cancelAttempt()
		if err == nil {
			return db, nil
		}
		// Rejected credentials or a missing database do not fix themselves;
		// a server that is still starting or shutting down does.
		var pgErr *pgconn.PgError
		if (errors.As(err, &pgErr) && !transient(pgErr.Code)) || waiting.Err() != nil {
			db.Close()
			if ctx.Err() != nil {
				return nil, Describe(c, ctx.Err())
			}
			return nil, Describe(c, err)
		}
		select {
		case <-waiting.Done():
			db.Close()
			if ctx.Err() != nil {
				return nil, Describe(c, ctx.Err())
			}
			return nil, Describe(c, err)
		case <-time.After(time.Second):
		}
	}
}

// transient reports a server that cannot accept connections yet:
// starting up, shutting down, or in recovery (57P03), or at its connection
// limit (53300).
func transient(code string) bool { return code == "57P03" || code == "53300" }

// Describe turns a connection error into a message that carries the
// address and, for errors the server reported, its SQLSTATE and message,
// but never connection parameters.
func Describe(c Config, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("database at %s: %s (SQLSTATE %s)", c.Address(), pgErr.Message, pgErr.Code)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("database at %s: interrupted", c.Address())
	}
	return fmt.Errorf("database at %s is unreachable", c.Address())
}

// Code returns the SQLSTATE of a server error, or "".
func Code(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// Retryable reports a serialization failure or a deadlock, after which the
// whole transaction can run again.
func Retryable(err error) bool {
	code := Code(err)
	return code == "40001" || code == "40P01"
}

// UniqueViolation reports a unique or primary key conflict.
func UniqueViolation(err error) bool { return Code(err) == "23505" }

// ForeignKeyViolation reports a row still referenced, or a missing parent.
func ForeignKeyViolation(err error) bool { return Code(err) == "23503" }

// Attempts bounds how often Retry runs a transaction.
const Attempts = 8

// ErrConflict ends Retry after every attempt failed with a serialization
// failure or a deadlock.
var ErrConflict = errors.New("database transaction kept conflicting with concurrent transactions")

// Serializable is the isolation of every multi-statement write transaction.
var Serializable = &sql.TxOptions{Isolation: sql.LevelSerializable}

// retries observes repeated attempts, for tests.
var retries atomic.Pointer[func()]

// Retry runs attempt until it returns without a serialization failure or a
// deadlock, at most Attempts times, with a growing jittered pause in
// between. attempt must contain database work only: it may run more than
// once, so it never calls external services.
func Retry[T any](ctx context.Context, attempt func() (T, error)) (T, error) {
	var zero T
	for i := 0; ; i++ {
		result, err := attempt()
		if err == nil || !Retryable(err) {
			return result, err
		}
		if i+1 >= Attempts {
			return zero, ErrConflict
		}
		if observe := retries.Load(); observe != nil {
			(*observe)()
		}
		pause := time.Duration(1+rand.IntN(5<<i)) * time.Millisecond
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// Transact runs fn in a serializable transaction and commits it, retrying
// as Retry does. fn must contain database work only.
func Transact[T any](ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) (T, error)) (T, error) {
	return Retry(ctx, func() (T, error) {
		var zero T
		tx, err := db.BeginTx(ctx, Serializable)
		if err != nil {
			return zero, err
		}
		defer tx.Rollback()
		result, err := fn(tx)
		if err != nil {
			return zero, err
		}
		if err := tx.Commit(); err != nil {
			return zero, err
		}
		return result, nil
	})
}

// PgxOptions adjust TransactPgx.
type PgxOptions struct {
	// AdvisoryLock, when not zero, is a session-level advisory lock taken on
	// the dedicated connection before BEGIN and released after the
	// transaction. Taking it before BEGIN matters: a serializable snapshot
	// starts at the first query, so a lock taken inside the transaction
	// would leave it with a snapshot from before the wait.
	AdvisoryLock int64
	// LockTimeout bounds every lock wait, the advisory lock included.
	LockTimeout time.Duration
	// Before runs on the connection after the advisory lock and before
	// BEGIN, for reads that must not start the transaction's snapshot.
	Before func(ctx context.Context, conn *pgx.Conn) error
	// Around, when not nil, wraps the COMMIT so a caller can hold its own
	// lock over the moment the transaction becomes visible; it calls commit
	// once, or rollback instead, and returns the outcome.
	Around func(commit, rollback func() error) error
}

// TransactPgx runs fn like Transact, in a serializable transaction retried
// on serialization failures and deadlocks, but on the pgx transaction of a
// dedicated connection, for work that needs pgx itself (COPY FROM). fn,
// Before and Around may run more than once, so they contain database and
// local work only.
func TransactPgx[T any](ctx context.Context, db *sql.DB, options PgxOptions, fn func(ctx context.Context, tx pgx.Tx) (T, error)) (T, error) {
	return Retry(ctx, func() (T, error) {
		var result T
		connection, err := db.Conn(ctx)
		if err != nil {
			return result, err
		}
		defer connection.Close()
		err = connection.Raw(func(driverConn any) error {
			driver, ok := driverConn.(*stdlib.Conn)
			if !ok {
				return errors.New("database connection is not a pgx connection")
			}
			conn := driver.Conn()
			if options.LockTimeout > 0 {
				if _, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = %d", options.LockTimeout.Milliseconds())); err != nil {
					return err
				}
				defer conn.Exec(context.Background(), "RESET lock_timeout")
			}
			if options.AdvisoryLock != 0 {
				if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", options.AdvisoryLock); err != nil {
					return err
				}
				defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", options.AdvisoryLock)
			}
			if options.Before != nil {
				if err := options.Before(ctx, conn); err != nil {
					return err
				}
			}
			tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				return err
			}
			defer tx.Rollback(context.Background())
			if result, err = fn(ctx, tx); err != nil {
				return err
			}
			commit := func() error { return tx.Commit(ctx) }
			if options.Around == nil {
				return commit()
			}
			return options.Around(commit, func() error { return tx.Rollback(ctx) })
		})
		return result, err
	})
}

// Snapshot runs fn in a SERIALIZABLE READ ONLY DEFERRABLE transaction on a
// dedicated connection: it waits for a snapshot that no concurrent
// transaction can invalidate, so it never fails with a serialization error
// and needs no retry. fn may use pgx itself (COPY TO).
func Snapshot(ctx context.Context, db *sql.DB, fn func(ctx context.Context, tx pgx.Tx) error) error {
	connection, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer connection.Close()
	return connection.Raw(func(driverConn any) error {
		conn, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("database connection is not a pgx connection")
		}
		tx, err := conn.Conn().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable, AccessMode: pgx.ReadOnly, DeferrableMode: pgx.Deferrable})
		if err != nil {
			return err
		}
		defer tx.Rollback(context.Background())
		if err := fn(ctx, tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}
