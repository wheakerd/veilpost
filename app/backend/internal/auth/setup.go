package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

// First-run setup. While no account exists, a local operator with access to
// the data directory issues one-time setup tokens (veilpost-api setup-token);
// a token lets one browser create the first administrator through
// POST /api/auth/setup. Tokens are 256-bit, single-use, valid for
// SetupTokenLifetime and stored only as SHA-256 hashes. Creating any account,
// through setup or admin-create, deletes all of them.

// SetupTokenLifetime is how long an issued setup token stays valid.
const SetupTokenLifetime = 15 * time.Minute

// ErrSetupComplete reports that an account exists, so no token is issued.
var ErrSetupComplete = errors.New("setup is complete: an account already exists")

// SetupToken is an issued token; Token is returned only once.
type SetupToken struct {
	Token     string
	ExpiresAt time.Time
}

// IssueSetupToken stores a new setup token while no account exists.
func (s *Service) IssueSetupToken(ctx context.Context) (SetupToken, error) {
	return database.Transact(ctx, s.db, func(tx *sql.Tx) (SetupToken, error) {
		if complete, err := setupComplete(ctx, tx); err != nil || complete {
			if err == nil {
				err = ErrSetupComplete
			}
			return SetupToken{}, err
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE expires_at<=$1", now); err != nil {
			return SetupToken{}, err
		}
		token := SetupToken{Token: randomToken(32), ExpiresAt: now.Add(SetupTokenLifetime)}
		if _, err := tx.ExecContext(ctx, "INSERT INTO setup_tokens(token_hash,expires_at) VALUES($1,$2)", digest(token.Token), token.ExpiresAt); err != nil {
			return SetupToken{}, err
		}
		return token, nil
	})
}

// SetupComplete reports whether an account exists.
func (s *Service) SetupComplete(ctx context.Context) (bool, error) {
	return setupComplete(ctx, s.db)
}

func setupComplete(ctx context.Context, db queryer) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users)").Scan(&exists)
	return exists, err
}

// CheckSetupToken returns the expiry of an unused, unexpired setup token.
func (s *Service) CheckSetupToken(ctx context.Context, token, ip string) (time.Time, error) {
	if err := s.limit(ctx, "setup-ip:"+ip, 30, 5*time.Minute); err != nil {
		return time.Time{}, err
	}
	return s.validSetupToken(ctx, token)
}

func (s *Service) validSetupToken(ctx context.Context, token string) (time.Time, error) {
	if complete, err := s.SetupComplete(ctx); err != nil || complete {
		if err == nil {
			err = failure("SETUP_COMPLETE", 409)
		}
		return time.Time{}, err
	}
	if len(token) != 43 {
		return time.Time{}, failure("SETUP_TOKEN_INVALID", 403)
	}
	var expires time.Time
	err := s.db.QueryRowContext(ctx, "SELECT expires_at FROM setup_tokens WHERE token_hash=$1 AND expires_at>$2", digest(token), s.now()).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, failure("SETUP_TOKEN_INVALID", 403)
	}
	if err != nil {
		return time.Time{}, err
	}
	return expires.UTC(), nil
}

// CompleteSetup consumes a setup token, creates the first administrator and
// signs it in. The token is checked before the password is hashed, so
// requests without a valid token cost no Argon2 work; the account and the
// token change in one transaction that confirms no account exists yet.
func (s *Service) CompleteSetup(ctx context.Context, token, username, password, old, ip string) (Result, error) {
	if err := s.limit(ctx, "setup-ip:"+ip, 30, 5*time.Minute); err != nil {
		return Result{}, err
	}
	if _, err := s.validSetupToken(ctx, token); err != nil {
		return Result{}, err
	}
	username = strings.TrimSpace(username)
	if !usernamePattern.MatchString(username) {
		return Result{}, failure("INVALID_USERNAME", 400)
	}
	if !validPassword(password) {
		return Result{}, failure("WEAK_PASSWORD", 400)
	}
	hash := hashPassword(password)
	// Serializable isolation makes the "no account yet" check and the token
	// consumption hold against concurrent setups and admin-create: one of
	// two racing transactions fails, is retried, and then sees the account.
	return database.Transact(ctx, s.db, func(tx *sql.Tx) (Result, error) {
		if complete, err := setupComplete(ctx, tx); err != nil || complete {
			if err == nil {
				err = failure("SETUP_COMPLETE", 409)
			}
			return Result{}, err
		}
		consumed, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE token_hash=$1 AND expires_at>$2", digest(token), s.now())
		if err != nil {
			return Result{}, err
		}
		if count, _ := consumed.RowsAffected(); count != 1 {
			return Result{}, failure("SETUP_TOKEN_INVALID", 403)
		}
		user := User{ID: randomToken(16), Username: username}
		if _, err = tx.ExecContext(ctx, "INSERT INTO users(id,username,password_hash) VALUES($1,$2,$3)", user.ID, user.Username, hash); err != nil {
			return Result{}, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM setup_tokens"); err != nil {
			return Result{}, err
		}
		return s.issue(ctx, tx, user, "authenticated", old, false)
	})
}
