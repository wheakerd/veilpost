package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
)

// emptyFixture is a console with no account yet.
func emptyFixture(t *testing.T) (*auth.Service, *time.Time) {
	t.Helper()
	service, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	service.SetClock(func() time.Time { return now })
	return service, &now
}

func issueSetupToken(t *testing.T, s *auth.Service) auth.SetupToken {
	t.Helper()
	token, err := s.IssueSetupToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func countRows(t *testing.T, s *auth.Service, table string) int {
	t.Helper()
	var count int
	if err := s.Database().QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestSetupTokenCreatesTheFirstAdministratorOnce(t *testing.T) {
	s, now := emptyFixture(t)
	ctx := context.Background()
	token := issueSetupToken(t, s)
	if len(token.Token) != 43 || !token.ExpiresAt.Equal(now.Add(auth.SetupTokenLifetime)) {
		t.Fatalf("unexpected token: %d characters, expires %v", len(token.Token), token.ExpiresAt)
	}
	var stored string
	if err := s.Database().QueryRow("SELECT token_hash FROM setup_tokens").Scan(&stored); err != nil || stored != auth.Digest(token.Token) {
		t.Fatalf("only the token hash may be stored: %v", err)
	}
	expires, err := s.CheckSetupToken(ctx, token.Token, "test-ip")
	if err != nil || !expires.Equal(token.ExpiresAt) {
		t.Fatalf("valid token rejected: %v %v", expires, err)
	}
	// Rejected input does not consume the token.
	_, err = s.CompleteSetup(ctx, token.Token, "admin", "too-short", "", "test-ip")
	expectCode(t, err, "WEAK_PASSWORD")
	_, err = s.CompleteSetup(ctx, token.Token, "a", testPassword, "", "test-ip")
	expectCode(t, err, "INVALID_USERNAME")
	if countRows(t, s, "users") != 0 || countRows(t, s, "setup_tokens") != 1 {
		t.Fatal("rejected input changed the database")
	}
	other := issueSetupToken(t, s)
	result, err := s.CompleteSetup(ctx, token.Token, " admin ", testPassword, "", "test-ip")
	if err != nil || result.Session.Status != "authenticated" || result.Session.User.Username != "admin" || result.Session.User.TwoFactorEnabled {
		t.Fatalf("setup failed: %+v %v", result.Session, err)
	}
	if session, _ := s.Session(ctx, result.Token); session.Status != "authenticated" {
		t.Fatal("setup must sign the administrator in")
	}
	if countRows(t, s, "users") != 1 || countRows(t, s, "setup_tokens") != 0 {
		t.Fatal("setup must create one account and delete every token")
	}
	_, err = s.CompleteSetup(ctx, other.Token, "second", testPassword, "", "test-ip")
	expectCode(t, err, "SETUP_COMPLETE")
	_, err = s.CheckSetupToken(ctx, token.Token, "test-ip")
	expectCode(t, err, "SETUP_COMPLETE")
	if _, err := s.IssueSetupToken(ctx); !errors.Is(err, auth.ErrSetupComplete) {
		t.Fatalf("tokens must not be issued once an account exists: %v", err)
	}
	if session, _ := s.Session(ctx, ""); session.SetupRequired {
		t.Fatal("setup is no longer required")
	}
}

func TestSetupTokensExpireAndMustMatch(t *testing.T) {
	s, now := emptyFixture(t)
	ctx := context.Background()
	token := issueSetupToken(t, s)
	for _, value := range []string{"", "short", testToken(), token.Token + "x"} {
		_, err := s.CheckSetupToken(ctx, value, "test-ip")
		expectCode(t, err, "SETUP_TOKEN_INVALID")
	}
	*now = now.Add(auth.SetupTokenLifetime)
	_, err := s.CompleteSetup(ctx, token.Token, "admin", testPassword, "", "test-ip")
	expectCode(t, err, "SETUP_TOKEN_INVALID")
	if err := s.Prune(ctx); err != nil || countRows(t, s, "setup_tokens") != 0 {
		t.Fatalf("expired setup tokens must be pruned: %v", err)
	}
}

func TestAdminCreateEndsSetup(t *testing.T) {
	s, _ := emptyFixture(t)
	ctx := context.Background()
	token := issueSetupToken(t, s)
	if err := s.CreateUser(ctx, "admin", testPassword); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "setup_tokens") != 0 {
		t.Fatal("admin-create must delete setup tokens")
	}
	_, err := s.CompleteSetup(ctx, token.Token, "second", testPassword, "", "test-ip")
	expectCode(t, err, "SETUP_COMPLETE")
}

func TestSetupIsRateLimitedPerAddress(t *testing.T) {
	s, _ := emptyFixture(t)
	ctx := context.Background()
	for range 30 {
		_, err := s.CheckSetupToken(ctx, testToken(), "guessing-ip")
		expectCode(t, err, "SETUP_TOKEN_INVALID")
	}
	_, err := s.CompleteSetup(ctx, testToken(), "admin", testPassword, "", "guessing-ip")
	expectCode(t, err, "TOO_MANY_ATTEMPTS")
	token := issueSetupToken(t, s)
	if _, err := s.CheckSetupToken(ctx, token.Token, "owner-ip"); err != nil {
		t.Fatalf("another address keeps its own budget: %v", err)
	}
}

func TestConcurrentSetupCreatesOneAccount(t *testing.T) {
	s, _ := emptyFixture(t)
	tokens := []auth.SetupToken{issueSetupToken(t, s), issueSetupToken(t, s), issueSetupToken(t, s)}
	var wait sync.WaitGroup
	errs := make([]error, len(tokens))
	for index, token := range tokens {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, errs[index] = s.CompleteSetup(context.Background(), token.Token, "admin"+string(rune('a'+index)), testPassword, "", "test-ip")
		}()
	}
	wait.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else {
			expectCode(t, err, "SETUP_COMPLETE")
		}
	}
	if succeeded != 1 || countRows(t, s, "users") != 1 {
		t.Fatalf("%d setups succeeded", succeeded)
	}
}

func TestHTTPSetupEndpoints(t *testing.T) {
	s, _ := emptyFixture(t)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := &auth.Handler{Service: s, Development: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	handler.Register(router.Group("/api/auth"))
	post := func(path, origin, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://console.local/api/auth"+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Requested-With", "Veilpost")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	token := issueSetupToken(t, s)
	body := `{"token":"` + token.Token + `","username":"admin","password":"` + testPassword + `"}`
	if post("/setup", "http://evil.local", body).Code != 403 || countRows(t, s, "users") != 0 {
		t.Fatal("foreign origin accepted")
	}
	if response := post("/setup/check", "http://console.local", `{"token":"`+testToken()+`"}`); response.Code != 403 || !strings.Contains(response.Body.String(), "SETUP_TOKEN_INVALID") {
		t.Fatalf("unknown token: %d %s", response.Code, response.Body.String())
	}
	response := post("/setup/check", "http://console.local", `{"token":"`+token.Token+`"}`)
	var check struct {
		ExpiresAt string `json:"expiresAt"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &check) != nil {
		t.Fatalf("check failed: %d %s", response.Code, response.Body.String())
	}
	if expires, err := time.Parse(time.RFC3339Nano, check.ExpiresAt); err != nil || !expires.Equal(token.ExpiresAt) {
		t.Fatalf("check returned %q", check.ExpiresAt)
	}
	if post("/setup", "http://console.local", `{"token":"`+token.Token+`","extra":1}`).Code != 400 {
		t.Fatal("unknown fields accepted")
	}
	response = post("/setup", "http://console.local", body)
	var session auth.Session
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &session) != nil || session.Status != "authenticated" || session.User.Username != "admin" {
		t.Fatalf("setup failed: %d %s", response.Code, response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != auth.CookieName || !cookies[0].HttpOnly {
		t.Fatal("setup must set the session cookie")
	}
	if response := post("/setup", "http://console.local", body); response.Code != 409 || !strings.Contains(response.Body.String(), "SETUP_COMPLETE") {
		t.Fatalf("second setup: %d %s", response.Code, response.Body.String())
	}
}
