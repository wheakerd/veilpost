package setup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/setup"
)

const password = "correct-password-for-real-tests"

// output is a writer the command and the test share.
type output struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.data.Write(p)
}

func (o *output) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.data.String()
}

func (o *output) events(t *testing.T) []setup.Event {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	var events []setup.Event
	for _, line := range strings.Split(strings.TrimSpace(o.data.String()), "\n") {
		if line == "" {
			continue
		}
		var event setup.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("not a JSON event: %q", line)
		}
		events = append(events, event)
	}
	return events
}

func open(t *testing.T) *auth.Service {
	t.Helper()
	service, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	return service
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWaitRenewsExpiredTokensUntilSetupCompletes(t *testing.T) {
	service := open(t)
	var mu sync.Mutex
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	service.SetClock(clock)
	out := &output{}
	result := make(chan error, 1)
	go func() {
		result <- setup.Run(context.Background(), service, out, setup.Options{
			Wait: true, JSON: true, Origin: "http://127.0.0.1:3000", Poll: time.Millisecond, Now: clock,
		})
	}()
	waitFor(t, func() bool { return len(out.events(t)) == 1 })
	first := out.events(t)[0]
	if first.Event != "token" || first.URL != setup.Link("http://127.0.0.1:3000", first.Token) || !strings.HasPrefix(first.URL, "http://127.0.0.1:3000/setup#token=") {
		t.Fatalf("unexpected first event: %+v", first)
	}
	mu.Lock()
	now = now.Add(auth.SetupTokenLifetime)
	mu.Unlock()
	waitFor(t, func() bool { return len(out.events(t)) == 2 })
	second := out.events(t)[1]
	if second.Event != "token" || second.Token == first.Token {
		t.Fatalf("expired token was not renewed: %+v", second)
	}
	if _, err := service.CompleteSetup(context.Background(), first.Token, "admin", password, "", "test-ip"); err == nil {
		t.Fatal("an expired token completed setup")
	}
	if _, err := service.CompleteSetup(context.Background(), second.Token, "admin", password, "", "test-ip"); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	events := out.events(t)
	if len(events) != 3 || events[2].Event != "complete" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestCompleteSetupIssuesNoToken(t *testing.T) {
	service := open(t)
	if err := service.CreateUser(context.Background(), "admin", password); err != nil {
		t.Fatal(err)
	}
	out := &output{}
	if err := setup.Run(context.Background(), service, out, setup.Options{Wait: true}); err != nil {
		t.Fatal(err)
	}
	if text := out.text(); !strings.Contains(text, "already exists") || strings.Contains(text, "#token=") {
		t.Fatalf("unexpected output: %q", text)
	}
}

func TestStoppingLeavesTheLastTokenValid(t *testing.T) {
	service := open(t)
	out := &output{}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- setup.Run(ctx, service, out, setup.Options{Wait: true, Poll: time.Millisecond}) }()
	waitFor(t, func() bool { return strings.Contains(out.text(), "Press Ctrl+C") })
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	text := out.text()
	start := strings.Index(text, "/setup#token=") + len("/setup#token=")
	token := strings.Fields(text[start:])[0]
	if _, err := service.CheckSetupToken(context.Background(), token, "test-ip"); err != nil {
		t.Fatalf("the last token must stay valid: %v", err)
	}
	if !strings.Contains(text, "Stopped waiting") || !strings.HasPrefix(text, "Open this path on the console address") {
		t.Fatalf("unexpected output: %q", text)
	}
}
