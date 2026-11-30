package certs_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/certs"
)

// together runs the attempts at once and returns their errors in order.
func together(attempts ...func() error) []error {
	start := make(chan struct{})
	results := make([]error, len(attempts))
	var wait sync.WaitGroup
	for i, attempt := range attempts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			results[i] = attempt()
		}()
	}
	close(start)
	wait.Wait()
	return results
}

func apiCode(t *testing.T, err error, allowed ...string) string {
	t.Helper()
	if err == nil {
		return ""
	}
	var api *auth.APIError
	if !errors.As(err, &api) || !slices.Contains(allowed, api.Code) {
		t.Fatalf("unexpected failure under concurrency: %v", err)
	}
	return api.Code
}

// A certificate requested while its credential is deleted either keeps the
// credential (CREDENTIAL_IN_USE) or fails because it is gone; both never
// succeed, and nothing fails otherwise.
func TestConcurrentRequestAndCredentialDeletion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for range 6 {
		credential := f.cloudflare(t)
		var requested certs.Certificate
		results := together(
			func() (err error) {
				requested, err = f.certs.Request(ctx, f.session, certs.RequestInput{Domains: []string{"race.example.com"}, CredentialID: credential.ID})
				return err
			},
			func() error { return f.certs.DeleteCredential(ctx, f.session, credential.ID, testPassword) },
		)
		request := apiCode(t, results[0], "CREDENTIAL_NOT_FOUND")
		deletion := apiCode(t, results[1], "CREDENTIAL_IN_USE")
		switch {
		case request == "" && deletion == "CREDENTIAL_IN_USE":
			if _, err := f.certs.Credential(ctx, credential.ID); err != nil {
				t.Fatalf("the credential of a certificate is gone: %v", err)
			}
			if err := f.certs.DeleteCertificate(ctx, f.session, requested.ID); err != nil {
				t.Fatal(err)
			}
		case request == "CREDENTIAL_NOT_FOUND" && deletion == "":
		default:
			t.Fatalf("request %q and deletion %q", request, deletion)
		}
	}
}

// Two certificates cover the bound domain; deleting both at once must leave
// one, because each deletion alone would rely on the other.
func TestConcurrentDeletionKeepsTheServedCertificate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := f.certs.Now()
	day := 24 * time.Hour
	f.certs.SetBoundDomain("console.example.com")
	for range 4 {
		first := f.issued(t, []string{"console.example.com"}, now.Add(-day), now.Add(30*day))
		second := f.issued(t, []string{"*.example.com"}, now.Add(-day), now.Add(20*day))
		results := together(
			func() error { return f.certs.DeleteCertificate(ctx, f.session, first.ID) },
			func() error { return f.certs.DeleteCertificate(ctx, f.session, second.ID) },
		)
		codes := []string{apiCode(t, results[0], "CERTIFICATE_IN_USE"), apiCode(t, results[1], "CERTIFICATE_IN_USE")}
		slices.Sort(codes)
		if codes[0] != "" || codes[1] != "CERTIFICATE_IN_USE" {
			t.Fatalf("concurrent deletions: %q", codes)
		}
		remaining, err := f.certs.ServedCertificate(ctx, "console.example.com")
		if err != nil || remaining == nil {
			t.Fatalf("no certificate serves the bound domain: %v", err)
		}
		// Unbound, the survivor can go, so the next round starts empty.
		f.certs.SetBoundDomain("")
		if err := f.certs.DeleteCertificate(ctx, f.session, remaining.ID); err != nil {
			t.Fatal(err)
		}
		f.certs.SetBoundDomain("console.example.com")
	}
}
