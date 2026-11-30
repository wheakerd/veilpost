package certs_test

import (
	"context"
	"testing"

	"github.com/wheakerd/veilpost/app/backend/internal/certs"
)

// User text that reaches text columns rejects NUL with its own code, so it
// never reaches PostgreSQL (which refuses NUL with an error).
func TestNULIsRejectedBeforeStorage(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.certs.CreateCredential(ctx, f.session, "name\x00", "cloudflare", map[string]string{"apiToken": cloudflareToken}, testPassword)
	expectCode(t, err, "INVALID_CREDENTIAL_NAME")
	credential := f.cloudflare(t)
	for _, test := range []struct {
		input certs.RequestInput
		code  string
	}{
		{certs.RequestInput{Domains: []string{"example\x00.com"}, CredentialID: credential.ID}, "INVALID_DOMAIN"},
		{certs.RequestInput{Domains: []string{"example.com"}, CredentialID: credential.ID, Email: "ops\x00@example.com"}, "INVALID_EMAIL"},
		{certs.RequestInput{Domains: []string{"example.com"}, CredentialID: "id\x00"}, "CREDENTIAL_NOT_FOUND"},
	} {
		_, err := f.certs.Request(ctx, f.session, test.input)
		expectCode(t, err, test.code)
	}
}
