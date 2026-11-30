package nodes_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/nodes"
)

// race runs attempt n times at once and counts the successes; every
// failure must carry one of the allowed API codes.
func race(t *testing.T, n int, attempt func(i int) error, allowed ...string) int {
	t.Helper()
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
	succeeded := 0
	for _, err := range results {
		var api *auth.APIError
		switch {
		case err == nil:
			succeeded++
		case !errors.As(err, &api) || !slices.Contains(allowed, api.Code):
			t.Fatalf("unexpected failure under concurrency: %v", err)
		}
	}
	return succeeded
}

func TestConcurrentEnrollmentRedeemsATokenOnce(t *testing.T) {
	f := newFixture(t)
	_, enrollment := f.create(t, "race-node")
	requests := make([]nodes.EnrollRequest, 8)
	for i := range requests {
		requests[i], _ = enrollRequest(t, enrollment.Token)
	}
	succeeded := race(t, len(requests), func(i int) error {
		_, err := f.nodes.Enroll(context.Background(), fmt.Sprintf("agent-ip-%d", i), requests[i])
		return err
	}, "INVALID_ENROLLMENT")
	if succeeded != 1 {
		t.Fatalf("one enrollment token bound %d keys", succeeded)
	}
}

func TestConcurrentEnrollmentBindsAKeyOnce(t *testing.T) {
	f := newFixture(t)
	// Two pending nodes, one agent key offered to both at once.
	_, first := f.create(t, "race-a")
	_, second := f.create(t, "race-b")
	request, key := enrollRequest(t, first.Token)
	other := request
	other.Token = second.Token
	other.Proof = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, nodes.EnrollMessage(second.Token, request.PublicKey)))
	pair := []nodes.EnrollRequest{request, other}
	succeeded := race(t, 2, func(i int) error {
		_, err := f.nodes.Enroll(context.Background(), fmt.Sprintf("agent-ip-%d", i), pair[i])
		return err
	}, "KEY_IN_USE")
	if succeeded != 1 {
		t.Fatalf("one key enrolled %d nodes", succeeded)
	}
}

func TestConcurrentRequestsAcceptANonceOnce(t *testing.T) {
	f := newFixture(t)
	node := f.enrolled(t, "race-nonce")
	request := node.signedWith(f.clock(), base64.RawURLEncoding.EncodeToString([]byte("race-nonce-race-nonce-1")), "/api/agent/poll", "{}")
	succeeded := race(t, 10, func(int) error {
		_, err := f.nodes.Authenticate(context.Background(), request)
		return err
	}, "AGENT_UNAUTHORIZED")
	if succeeded != 1 {
		t.Fatalf("one nonce was accepted %d times", succeeded)
	}
}
