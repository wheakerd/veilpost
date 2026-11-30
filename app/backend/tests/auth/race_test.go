package auth_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
)

// race runs attempt n times at once and returns the errors in call order.
func race(n int, attempt func(i int) error) []error {
	start := make(chan struct{})
	results := make([]error, n)
	var wait sync.WaitGroup
	for i := range n {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			results[i] = attempt(i)
		}()
	}
	close(start)
	wait.Wait()
	return results
}

// outcomes counts successes and checks that every failure carries one of
// the allowed API codes.
func outcomes(t *testing.T, results []error, allowed ...string) int {
	t.Helper()
	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
			continue
		}
		var api *auth.APIError
		if !errors.As(err, &api) || !contains(allowed, api.Code) {
			t.Fatalf("unexpected failure under concurrency: %v", err)
		}
	}
	return succeeded
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func TestConcurrentSetupWithOneTokenCreatesOneAdministrator(t *testing.T) {
	s, _ := emptyFixture(t)
	token := issueSetupToken(t, s)
	results := race(8, func(i int) error {
		_, err := s.CompleteSetup(context.Background(), token.Token, fmt.Sprintf("admin-%d", i), testPassword, "", fmt.Sprintf("ip-%d", i))
		return err
	})
	if succeeded := outcomes(t, results, "SETUP_TOKEN_INVALID", "SETUP_COMPLETE"); succeeded != 1 {
		t.Fatalf("%d setups succeeded with one token", succeeded)
	}
	if users := countRows(t, s, "users"); users != 1 {
		t.Fatalf("%d accounts exist", users)
	}
}

func TestConcurrentSetupWithDifferentTokensCreatesOneAdministrator(t *testing.T) {
	s, _ := emptyFixture(t)
	tokens := make([]auth.SetupToken, 6)
	for i := range tokens {
		tokens[i] = issueSetupToken(t, s)
	}
	results := race(len(tokens), func(i int) error {
		_, err := s.CompleteSetup(context.Background(), tokens[i].Token, fmt.Sprintf("admin-%d", i), testPassword, "", fmt.Sprintf("ip-%d", i))
		return err
	})
	if succeeded := outcomes(t, results, "SETUP_TOKEN_INVALID", "SETUP_COMPLETE"); succeeded != 1 {
		t.Fatalf("%d setups succeeded", succeeded)
	}
	if users, left := countRows(t, s, "users"), countRows(t, s, "setup_tokens"); users != 1 || left != 0 {
		t.Fatalf("%d accounts and %d setup tokens remain", users, left)
	}
}

func TestConcurrentRateLimitCountsEveryAttempt(t *testing.T) {
	s, _, _ := fixture(t)
	const maximum = 7
	results := race(20, func(int) error {
		return s.Limit(context.Background(), "race-test:bucket", maximum, 5*time.Minute)
	})
	if succeeded := outcomes(t, results, "TOO_MANY_ATTEMPTS"); succeeded != maximum {
		t.Fatalf("%d attempts passed a limit of %d", succeeded, maximum)
	}
}

func TestConcurrentVerificationUsesACodeOnce(t *testing.T) {
	s, now, _ := fixture(t)
	ctx := context.Background()
	_, setup, codes := setupMFA(t, s, loginOK(t, s).Token, *now)
	// The next time step, so the code is not the one used to enable it.
	*now = now.Add(30 * time.Second)
	for _, method := range []string{"totp", "recovery"} {
		code := codes[0]
		if method == "totp" {
			code = otpCode(t, setup.Secret, *now)
		}
		// One challenge per request, from separate addresses so the
		// per-address login limit does not interfere.
		var challenges []string
		for i := range 6 {
			challenge, err := s.Login(ctx, "test-user", testPassword, "", fmt.Sprintf("%s-ip-%d", method, i))
			if err != nil {
				t.Fatal(err)
			}
			challenges = append(challenges, challenge.Token)
		}
		results := race(len(challenges), func(i int) error {
			_, err := s.Verify(ctx, challenges[i], method, code)
			return err
		})
		if succeeded := outcomes(t, results, "INVALID_CODE", "INVALID_RECOVERY_CODE"); succeeded != 1 {
			t.Fatalf("%s: one code signed in %d times", method, succeeded)
		}
	}
}
