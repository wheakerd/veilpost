package access_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/access"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/certs"
	"github.com/wheakerd/veilpost/app/backend/internal/config"
)

const password = "correct-password-for-access-tests"

// issue stores a certificate for names, valid for a day, as issuance does.
func issue(t *testing.T, authentication *auth.Service, service *certs.Service, names ...string) string {
	t.Helper()
	ctx := context.Background()
	if err := authentication.CreateUser(ctx, "access-admin", password); err != nil {
		t.Fatal(err)
	}
	login, err := authentication.Login(ctx, "access-admin", password, "", "test-ip")
	if err != nil {
		t.Fatal(err)
	}
	credential, err := service.CreateCredential(ctx, login.Token, "", "cloudflare", map[string]string{"apiToken": "access-test-token"}, password)
	if err != nil {
		t.Fatal(err)
	}
	request, err := service.Request(ctx, login.Token, certs.RequestInput{Domains: names, CredentialID: credential.ID})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RecordIssued(ctx, request.ID, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key); err != nil {
		t.Fatal(err)
	}
	return request.ID
}

func TestDomainIsCanonical(t *testing.T) {
	for input, want := range map[string]string{
		"console.example.com": "console.example.com", " Console.Example.COM. ": "console.example.com", "控制台.example": "xn--xcrx5b1z3a.example",
	} {
		got, err := access.Domain(input)
		if err != nil || got != want {
			t.Fatalf("%q: %q %v", input, got, err)
		}
		// What check-domain prints is what the backend accepts as VPN_ACCESS_DOMAIN.
		if !config.ValidDomain(got) {
			t.Fatalf("%q is not accepted as VPN_ACCESS_DOMAIN", got)
		}
	}
	for _, input := range []string{"", "*.example.com", "localhost", "192.0.2.10", "console.example.com:443", "https://console.example.com", "a,b.example", "a b.example"} {
		if _, err := access.Domain(input); err == nil {
			t.Fatalf("%q must be refused", input)
		}
	}
}

func TestCheckDomain(t *testing.T) {
	ctx := context.Background()
	authentication, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer authentication.Close()
	certService := certs.New(authentication, slog.New(slog.NewTextHandler(io.Discard, nil)))
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := access.Run(ctx, func() (*certs.Service, func(), error) { return certService, func() {}, nil }, &out, args)
		return out.String(), err
	}
	output, err := run("check-domain", "--json", "Console.Example.com")
	if !errors.Is(err, access.ErrNotCovered) {
		t.Fatalf("not covered: %v", err)
	}
	var result access.Result
	if json.Unmarshal([]byte(output), &result) != nil || result.Domain != "console.example.com" || result.Covered || result.CertificateID != "" {
		t.Fatalf("output: %s", output)
	}
	id := issue(t, authentication, certService, "*.example.com")
	output, err = run("check-domain", "--json", "console.example.com")
	if err != nil || json.Unmarshal([]byte(output), &result) != nil || !result.Covered || result.CertificateID != id || result.NotAfter == "" {
		t.Fatalf("covered: %s %v", output, err)
	}
	if strings.Contains(output, "PRIVATE") || strings.Contains(output, "CERTIFICATE") {
		t.Fatalf("the check prints no certificate material: %s", output)
	}
	output, err = run("check-domain", "console.example.com")
	if err != nil || !strings.Contains(output, "Certificate "+id+" covers console.example.com") {
		t.Fatalf("text: %s %v", output, err)
	}
	if output, err := run("check-domain", "a.console.example.com"); !errors.Is(err, access.ErrNotCovered) || !strings.Contains(output, "No valid certificate covers") {
		t.Fatalf("one wildcard label: %s %v", output, err)
	}
	for _, args := range [][]string{{}, {"bind"}, {"check-domain"}, {"check-domain", "a.example", "b.example"}, {"check-domain", "*.example.com"}} {
		if _, err := run(args...); err == nil || errors.Is(err, access.ErrNotCovered) {
			t.Fatalf("%v: expected a usage error, got %v", args, err)
		}
	}
}
