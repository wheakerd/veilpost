// Package access implements the `veilpost-api access` commands, which the
// host-side `veilpost` manager runs inside the backend container before it
// changes the access settings.
package access

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/certs"
	"github.com/wheakerd/veilpost/app/backend/internal/config"
)

// ErrNotCovered ends check-domain when no valid certificate covers the
// domain; the reason has been printed already.
var ErrNotCovered = errors.New("no valid certificate covers the domain")

// Result is the outcome of check-domain. Domain is the canonical name to
// store as VPN_ACCESS_DOMAIN.
type Result struct {
	Domain        string `json:"domain"`
	Covered       bool   `json:"covered"`
	CertificateID string `json:"certificateId,omitempty"`
	NotAfter      string `json:"notAfter,omitempty"`
}

// Domain returns the canonical form of a domain to bind: one DNS name,
// lower case, Unicode in Punycode, without a wildcard or trailing dot.
func Domain(input string) (string, error) {
	names, err := certs.NormalizeDomains([]string{input})
	if err != nil || len(names) != 1 || strings.HasPrefix(names[0], "*.") || !config.ValidDomain(names[0]) {
		return "", fmt.Errorf("give one domain name such as console.example.com, without a wildcard")
	}
	return names[0], nil
}

// CheckDomain reports whether a certificate that the proxy would serve
// covers the domain, and which one.
func CheckDomain(ctx context.Context, service *certs.Service, input string) (Result, error) {
	domain, err := Domain(input)
	if err != nil {
		return Result{}, err
	}
	served, err := service.ServedCertificate(ctx, domain)
	if err != nil {
		return Result{}, err
	}
	result := Result{Domain: domain}
	if served != nil {
		result.Covered = true
		result.CertificateID = served.ID
		result.NotAfter = served.NotAfter.UTC().Format(time.RFC3339)
	}
	return result, nil
}

// Run executes `access SUBCOMMAND ...`.
func Run(ctx context.Context, service func() (*certs.Service, func(), error), out io.Writer, args []string) error {
	if len(args) == 0 || args[0] != "check-domain" {
		return fmt.Errorf("usage: veilpost-api access check-domain [--json] DOMAIN")
	}
	flags := flag.NewFlagSet("access check-domain", flag.ContinueOnError)
	flags.SetOutput(out)
	jsonOutput := flags.Bool("json", false, "print the result as one JSON object")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("usage: veilpost-api access check-domain [--json] DOMAIN")
	}
	certService, done, err := service()
	if err != nil {
		return err
	}
	defer done()
	result, err := CheckDomain(ctx, certService, flags.Arg(0))
	if err != nil {
		return err
	}
	if *jsonOutput {
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "%s\n", data); err != nil {
			return err
		}
	} else if result.Covered {
		fmt.Fprintf(out, "Certificate %s covers %s and is valid until %s.\n", result.CertificateID, result.Domain, result.NotAfter)
	} else {
		fmt.Fprintf(out, "No valid certificate covers %s. Issue one under Certificates in the console first.\n", result.Domain)
	}
	if !result.Covered {
		return ErrNotCovered
	}
	return nil
}
