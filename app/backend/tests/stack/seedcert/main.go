// Command seedcert is a test-only helper of scripts/production-smoke.py. It
// writes one issued certificate for a reserved test domain into the data
// directory of a disposable production stack, so that the domain-mode
// stack test runs without a public ACME CA or DNS provider. Its CA and key
// are generated at run time and never stored anywhere else.
//
// Nothing under cmd/ or internal/ imports it, and no build, image or release
// includes it: the smoke test builds it and runs it once, with the backend
// stopped, in a container that mounts only the disposable stack's data
// volume and its database password, on the stack's database network. It
// reads the database settings from VPN_DATABASE_* like the backend.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/certs"
	"github.com/wheakerd/veilpost/app/backend/internal/config"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

// Output is printed as one JSON object: the throwaway root the test trusts,
// the SHA-256 of the leaf certificate the proxy must present, and SHA-256
// digests of the leaf key's DER encodings (SEC 1 and PKCS #8), which the
// test must never find in the proxy's files. No key material is printed.
type Output struct {
	CertificateID string   `json:"certificateId"`
	Root          string   `json:"root"`
	LeafSHA256    string   `json:"leafSha256"`
	KeyDigests    []string `json:"keyDigests"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seedcert:", err)
		os.Exit(1)
	}
}

func run() error {
	dataDir := flag.String("data", "/data", "data directory of the disposable stack")
	domain := flag.String("domain", "", "reserved test domain, under .test")
	flag.Parse()
	if os.Getenv("VPN_STACK_TEST") != "disposable" {
		return errors.New("refusing to run outside the disposable stack test (VPN_STACK_TEST=disposable)")
	}
	// RFC 2606 reserves .test; a real domain cannot be seeded.
	if !strings.HasSuffix(*domain, ".test") || strings.Count(*domain, ".") < 1 {
		return errors.New("-domain must be a name under .test")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx := context.Background()
	db, err := database.Open(ctx, cfg.Database, 30*time.Second)
	if err != nil {
		return err
	}
	service, err := auth.Open(ctx, *dataDir, db)
	if err != nil {
		return err
	}
	defer service.Close()
	certService := certs.New(service, slog.New(slog.NewTextHandler(io.Discard, nil)))
	id, err := insertRequest(ctx, service, *domain)
	if err != nil {
		return err
	}
	root, chain, leaf, key, err := throwawayChain(*domain)
	if err != nil {
		return err
	}
	if err := certService.RecordIssued(ctx, id, chain, key); err != nil {
		return err
	}
	served, err := certService.ServedCertificate(ctx, *domain)
	if err != nil {
		return err
	}
	if served == nil || served.ID != id {
		return errors.New("the seeded certificate does not cover the domain")
	}
	sec1, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(Output{CertificateID: id, Root: root, LeafSHA256: hexDigest(leaf),
		KeyDigests: []string{hexDigest(sec1), hexDigest(pkcs8)}})
}

func hexDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func randomID() string {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		panic("secure randomness unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

// insertRequest adds a pending certificate request with its DNS credential
// and ACME account, sealed like the console stores them. The credential is
// a placeholder that no provider accepts.
func insertRequest(ctx context.Context, service *auth.Service, domain string) (string, error) {
	credentialID, accountID, id := randomID(), randomID(), randomID()
	secrets, err := service.Seal(certs.CredentialPurpose(credentialID), []byte(`{"apiToken":"stack-test-placeholder"}`))
	if err != nil {
		return "", err
	}
	accountKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	sealedAccount, err := service.Seal(certs.AccountKeyPurpose(accountID), certcrypto.PEMEncode(accountKey))
	if err != nil {
		return "", err
	}
	names, _ := json.Marshal([]string{domain})
	now := time.Now()
	tx, err := service.Database().BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO dns_credentials(id,name,provider,secrets,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6)",
			[]any{credentialID, "Stack test", "cloudflare", secrets, now, now}},
		{"INSERT INTO acme_accounts(id,directory_url,email,private_key,created_at) VALUES($1,$2,$3,$4,$5)",
			[]any{accountID, "https://acme.invalid/directory", "stack-test@example.com", sealedAccount, now}},
		{`INSERT INTO certificates(id,domains,ca_directory,acme_account_id,dns_credential_id,status,created_at,updated_at)
 VALUES($1,$2,$3,$4,$5,'pending',$6,$7)`, []any{id, string(names), "https://acme.invalid/directory", accountID, credentialID, now, now}},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

// throwawayChain creates a CA and a leaf for domain, valid for 90 days. It
// returns the root PEM, the chain PEM, the leaf DER and the leaf key.
func throwawayChain(domain string) (string, []byte, []byte, *ecdsa.PrivateKey, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", nil, nil, nil, err
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Veilpost stack test CA (throwaway)"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(91 * 24 * time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return "", nil, nil, nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return "", nil, nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", nil, nil, nil, err
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: domain}, DNSNames: []string{domain},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(90 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &key.PublicKey, caKey)
	if err != nil {
		return "", nil, nil, nil, err
	}
	root := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), root...)
	return root, chain, leafDER, key, nil
}
