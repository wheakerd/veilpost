package certs_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/certs"
)

// issued records a certificate request for names as issued, with a leaf
// valid from notBefore to notAfter signed by a throwaway CA.
func (f fixture) issued(t *testing.T, names []string, notBefore, notAfter time.Time) certs.Certificate {
	t.Helper()
	ctx := context.Background()
	request, err := f.certs.Request(ctx, f.session, certs.RequestInput{Domains: names, CredentialID: f.cloudflare(t).ID})
	if err != nil {
		t.Fatal(err)
	}
	chain, key := testChain(t, names, notBefore, notAfter)
	if err := f.certs.RecordIssued(ctx, request.ID, chain, key); err != nil {
		t.Fatal(err)
	}
	certificate, err := f.certs.Certificate(ctx, request.ID)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func testChain(t *testing.T, names []string, notBefore, notAfter time.Time) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Throwaway test CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: notBefore.Add(-time.Hour), NotAfter: notAfter.Add(time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	chain := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
	return chain, key
}

func served(t *testing.T, f fixture, domain string) string {
	t.Helper()
	result, err := f.certs.ServedCertificate(context.Background(), domain)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		return ""
	}
	if !strings.Contains(result.Chain, "BEGIN CERTIFICATE") || !strings.Contains(result.Key, "PRIVATE KEY") {
		t.Fatalf("served certificate without chain or key")
	}
	return result.ID
}

func TestServedCertificateSelection(t *testing.T) {
	f := newFixture(t)
	now := f.certs.Now()
	day := 24 * time.Hour
	if id := served(t, f, "console.example.com"); id != "" {
		t.Fatalf("nothing covers the domain yet: %s", id)
	}
	short := f.issued(t, []string{"console.example.com"}, now.Add(-day), now.Add(30*day))
	if id := served(t, f, "console.example.com"); id != short.ID {
		t.Fatalf("the only certificate: %s", id)
	}
	// The latest expiry wins, a one-label wildcard counts.
	wildcard := f.issued(t, []string{"*.example.com"}, now.Add(-day), now.Add(60*day))
	if id := served(t, f, "console.example.com"); id != wildcard.ID {
		t.Fatalf("latest expiry: %s", id)
	}
	if id := served(t, f, "a.console.example.com"); id != "" {
		t.Fatalf("a wildcard covers one label only: %s", id)
	}
	if id := served(t, f, "example.com"); id != "" {
		t.Fatalf("a wildcard does not cover its parent: %s", id)
	}
	// Not yet valid, other names, and failed or pending requests never count.
	f.issued(t, []string{"console.example.com"}, now.Add(day), now.Add(90*day))
	f.issued(t, []string{"other.example.org"}, now.Add(-day), now.Add(90*day))
	if id := served(t, f, "console.example.com"); id != wildcard.ID {
		t.Fatalf("a future certificate must not be served: %s", id)
	}
	// Equal expiry: the latest update wins, then the smallest ID.
	f.advance(time.Minute)
	tie := f.issued(t, []string{"console.example.com", "www.example.com"}, now.Add(-day), now.Add(60*day))
	if id := served(t, f, "console.example.com"); id != tie.ID {
		t.Fatalf("latest update: %s", id)
	}
	db := f.auth.Database()
	db.Exec("UPDATE certificates SET updated_at=? WHERE id IN (?,?)", now.UnixMilli(), tie.ID, wildcard.ID)
	want := min(tie.ID, wildcard.ID)
	if id := served(t, f, "console.example.com"); id != want {
		t.Fatalf("smallest ID: %s, want %s", id, want)
	}
	// Expiry takes effect at once, before the hourly check marks it.
	f.advance(91 * day)
	if id := served(t, f, "console.example.com"); id != "" {
		t.Fatalf("every certificate expired: %s", id)
	}
	// A key that does not match its chain is never served.
	f.advance(-91 * day)
	db.Exec("UPDATE certificates SET status='failed' WHERE id IN (?,?)", tie.ID, wildcard.ID)
	db.Exec("UPDATE certificates SET private_key=(SELECT private_key FROM certificates WHERE id=?) WHERE id=?", wildcard.ID, short.ID)
	if id := served(t, f, "console.example.com"); id != "" {
		t.Fatalf("a key sealed for another record must not be served: %s", id)
	}
}

func TestBoundCertificateCannotBeDeleted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := f.certs.Now()
	day := 24 * time.Hour
	var changes atomic.Int32
	f.certs.OnChange(func() { changes.Add(1) })
	first := f.issued(t, []string{"console.example.com"}, now.Add(-day), now.Add(30*day))
	if changes.Load() != 1 {
		t.Fatalf("an issued certificate is announced: %d", changes.Load())
	}
	// Without a bound domain any certificate can be deleted.
	other := f.issued(t, []string{"other.example.com"}, now.Add(-day), now.Add(30*day))
	if err := f.certs.DeleteCertificate(ctx, f.session, other.ID); err != nil {
		t.Fatal(err)
	}
	f.certs.SetBoundDomain("console.example.com")
	expectCode(t, f.certs.DeleteCertificate(ctx, f.session, first.ID), "CERTIFICATE_IN_USE")
	// Once another certificate covers the domain, either can go.
	second := f.issued(t, []string{"*.example.com"}, now.Add(-day), now.Add(20*day))
	before := changes.Load()
	if err := f.certs.DeleteCertificate(ctx, f.session, first.ID); err != nil {
		t.Fatalf("the served certificate has a replacement: %v", err)
	}
	if changes.Load() != before+1 {
		t.Fatal("a deletion is announced")
	}
	expectCode(t, f.certs.DeleteCertificate(ctx, f.session, second.ID), "CERTIFICATE_IN_USE")
	if id := served(t, f, "console.example.com"); id != second.ID {
		t.Fatalf("served: %s", id)
	}
	// An expired certificate serves nothing and can always be deleted.
	f.advance(21 * day)
	before = changes.Load()
	if err := f.certs.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if changes.Load() != before+1 {
		t.Fatal("an expiry is announced")
	}
	if err := f.certs.DeleteCertificate(ctx, f.session, second.ID); err != nil {
		t.Fatalf("an expired certificate is deletable: %v", err)
	}
	// Pending and failed requests are never in use.
	f.certs.SetBoundDomain("console.example.com")
	pending, err := f.certs.Request(ctx, f.session, certs.RequestInput{Domains: []string{"console.example.com"}, CredentialID: f.cloudflare(t).ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.certs.DeleteCertificate(ctx, f.session, pending.ID); err != nil {
		t.Fatalf("a pending request is deletable: %v", err)
	}
	expectCode(t, f.certs.DeleteCertificate(ctx, f.session, pending.ID), "CERTIFICATE_NOT_FOUND")
}

func TestServedCertificateKeyStaysSealed(t *testing.T) {
	f := newFixture(t)
	now := f.certs.Now()
	certificate := f.issued(t, []string{"console.example.com"}, now.Add(-time.Hour), now.Add(24*time.Hour))
	result, err := f.certs.ServedCertificate(context.Background(), "console.example.com")
	if err != nil || result == nil || result.ID != certificate.ID {
		t.Fatalf("served: %+v %v", result, err)
	}
	var stored []byte
	f.auth.Database().QueryRow("SELECT private_key FROM certificates WHERE id=?", certificate.ID).Scan(&stored)
	if strings.Contains(string(stored), "PRIVATE KEY") {
		t.Fatal("the key is stored sealed")
	}
	f.assertNoSecrets(t, result.Key)
	if strings.Contains(f.logs.String(), "PRIVATE KEY") || strings.Contains(f.logs.String(), "console.example.com") {
		t.Fatalf("logs: %s", f.logs.String())
	}
}
