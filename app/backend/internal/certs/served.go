package certs

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"slices"
	"strings"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
)

// Served is the certificate the console's proxy serves for its bound domain:
// the PEM chain (leaf first) and the PEM private key. The key leaves this
// package only towards the proxy's admin API on the internal network.
type Served struct {
	ID        string
	Chain     string
	Key       string
	NotAfter  time.Time
	UpdatedAt time.Time
}

// SetBoundDomain names the domain the console is bound to (VPN_ACCESS_DOMAIN).
// The certificate served for it cannot be deleted while no other one covers
// the domain.
func (s *Service) SetBoundDomain(domain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boundDomain = domain
}

// OnChange registers a function called after a certificate was issued,
// renewed, deleted or marked expired, so the proxy can load the certificate
// that now covers its domain.
func (s *Service) OnChange(notify func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = notify
}

func (s *Service) changed() {
	s.mu.Lock()
	notify := s.onChange
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// ServedCertificate returns the certificate to serve for domain, or nil when
// none covers it. Only valid certificates with a stored chain and key that
// are inside their validity period count, and coverage is decided by the leaf
// as a TLS client would (a wildcard covers one label). The latest expiry
// wins; ties go to the latest update, then to the smallest ID.
func (s *Service) ServedCertificate(ctx context.Context, domain string) (*Served, error) {
	candidates, err := s.covering(ctx, s.db, domain)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	return &candidates[0], nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// covering lists the certificates that can serve domain, best first.
func (s *Service) covering(ctx context.Context, db querier, domain string) ([]Served, error) {
	if domain == "" {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id,certificate_pem,private_key,updated_at FROM certificates
 WHERE status='valid' AND certificate_pem IS NOT NULL AND private_key IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	type stored struct {
		id, chain string
		key       []byte
		updated   int64
	}
	var records []stored
	for rows.Next() {
		var record stored
		if err := rows.Scan(&record.id, &record.chain, &record.key, &record.updated); err != nil {
			rows.Close()
			return nil, err
		}
		records = append(records, record)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := s.now()
	var result []Served
	for _, record := range records {
		leaf := leafOf(record.chain)
		if leaf == nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || leaf.VerifyHostname(domain) != nil {
			continue
		}
		key, err := s.auth.Unseal(certificateKeyPurpose(record.id), record.key)
		// A key that does not belong to the chain is never served.
		if err != nil {
			continue
		}
		if _, err := tls.X509KeyPair([]byte(record.chain), key); err != nil {
			continue
		}
		result = append(result, Served{ID: record.id, Chain: record.chain, Key: string(key), NotAfter: leaf.NotAfter, UpdatedAt: time.UnixMilli(record.updated)})
	}
	slices.SortFunc(result, func(a, b Served) int {
		if order := b.NotAfter.Compare(a.NotAfter); order != 0 {
			return order
		}
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return result, nil
}

// leafOf parses the first certificate of a PEM chain.
func leafOf(chain string) *x509.Certificate {
	block, _ := pem.Decode([]byte(strings.TrimSpace(chain)))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

// inUse reports whether deleting id would leave the bound domain without a
// certificate: id is the one served and no other covers the domain.
func (s *Service) inUse(ctx context.Context, tx querier, id string) error {
	s.mu.Lock()
	domain := s.boundDomain
	s.mu.Unlock()
	candidates, err := s.covering(ctx, tx, domain)
	if err != nil {
		return err
	}
	if len(candidates) == 1 && candidates[0].ID == id {
		return auth.Failure("CERTIFICATE_IN_USE", 409)
	}
	return nil
}
