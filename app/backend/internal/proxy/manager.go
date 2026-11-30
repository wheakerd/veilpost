package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"sync"
	"time"
)

// DefaultInterval is how often the running configuration is compared with
// the desired one.
const DefaultInterval = 10 * time.Second

// Options configure a Manager.
type Options struct {
	// AdminURL is the admin API base, http://host:port on the internal
	// network (VPN_PROXY_ADMIN).
	AdminURL string
	// Site is the served address; its Certificate is ignored and comes from
	// Certificate instead.
	Site Site
	// Certificate returns the certificate that currently covers Site.Domain,
	// or nil when none does. It is read before every comparison, so a renewed,
	// deleted or expired certificate takes effect at the next one. Required
	// with a domain.
	Certificate func(context.Context) (*Certificate, error)
	// Upstream is the backend address; empty means DefaultUpstream.
	Upstream string
	// Interval between comparisons; zero means DefaultInterval. Until the
	// first configuration is applied, attempts repeat every second.
	Interval time.Duration
	// Client sends admin requests; nil uses a client with a 10-second timeout
	// that ignores proxy environment variables and never follows redirects,
	// so a configuration that carries a private key goes only to AdminURL.
	Client *http.Client
	Logger *slog.Logger
	// Now is the clock that decides when a loaded certificate has expired;
	// nil means time.Now.
	Now func() time.Time
}

// Manager keeps Caddy on the desired configuration: it pushes the full
// configuration at startup and whenever the running one differs, for
// example after Caddy restarted with only its bootstrap configuration or
// after the bound domain's certificate changed.
type Manager struct {
	admin       *url.URL
	site        Site
	upstream    string
	certificate func(context.Context) (*Certificate, error)
	interval    time.Duration
	client      *http.Client
	logger      *slog.Logger
	now         func() time.Time
	wake        chan struct{}

	mu      sync.Mutex
	problem string
	// missing is whether the bound domain had no certificate last time.
	missing bool
	// applied is the configuration last loaded or found running.
	applied []byte
	// until is the expiry of the certificate in applied; zero without one.
	until  time.Time
	reason string
}

// New validates the options and the configuration they describe.
func New(options Options) (*Manager, error) {
	admin, err := url.Parse(options.AdminURL)
	if err != nil || admin.Scheme != "http" || admin.Port() == "" || admin.User != nil || (admin.Path != "" && admin.Path != "/") || admin.RawQuery != "" || admin.Fragment != "" {
		return nil, fmt.Errorf("the proxy admin address must be http://host:port")
	}
	upstream := options.Upstream
	if upstream == "" {
		upstream = DefaultUpstream
	}
	site := options.Site
	site.Certificate = nil
	if _, err := Build(site, admin.Host, upstream); err != nil {
		return nil, err
	}
	if site.Domain != "" && options.Certificate == nil {
		return nil, fmt.Errorf("a bound domain needs a certificate source")
	}
	interval := options.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{admin: admin, site: site, upstream: upstream, certificate: options.Certificate, interval: interval, client: client,
		logger: logger, now: now, wake: make(chan struct{}, 1)}, nil
}

// Desired returns the configuration the manager applies now. With a bound
// domain it carries the certificate that currently covers the domain, or
// none, so that every TLS handshake fails instead of falling back to IP
// access.
//
// When the certificate store cannot be read, the running configuration is
// kept (Desired fails) while the certificate it carries is valid; otherwise
// the configuration without a certificate is returned.
func (m *Manager) Desired(ctx context.Context) ([]byte, error) {
	config, _, err := m.desired(ctx)
	return config, err
}

// desired also returns the expiry of the certificate the configuration
// carries, zero without one.
func (m *Manager) desired(ctx context.Context) ([]byte, time.Time, error) {
	site := m.site
	if site.Domain != "" {
		certificate, err := m.certificate(ctx)
		if err != nil {
			m.mu.Lock()
			until := m.until
			m.mu.Unlock()
			if !until.IsZero() && m.now().Before(until) {
				return nil, time.Time{}, fmt.Errorf("the certificate store is unavailable")
			}
			// No certificate is running, or it expired during the outage:
			// serve none until the store answers again.
			m.reportStore()
			certificate = nil
		}
		site.Certificate = certificate
		m.noteCertificate(certificate != nil)
	}
	config, err := Build(site, m.admin.Host, m.upstream)
	if err != nil || site.Certificate == nil {
		return config, time.Time{}, err
	}
	return config, site.Certificate.NotAfter, nil
}

// reportStore logs a certificate store outage that unloads the certificate.
func (m *Manager) reportStore() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.missing {
		m.logger.Error("the certificate store is unavailable and no valid certificate is loaded")
	}
}

// noteCertificate logs when the bound domain loses or regains a certificate.
func (m *Manager) noteCertificate(present bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case !present && !m.missing:
		m.missing = true
		m.logger.Error("no valid certificate covers the bound domain; the proxy refuses every TLS connection until one is issued or the domain is unbound")
	case present && m.missing:
		m.missing = false
		m.logger.Info("a valid certificate covers the bound domain again")
	}
}

// Trigger asks Run to compare and push now instead of at the next interval,
// for example after a certificate the configuration carries was renewed.
func (m *Manager) Trigger() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Reconcile reads the running configuration and loads the desired one when
// they differ. It reports whether it loaded a configuration.
func (m *Manager) Reconcile(ctx context.Context) (bool, error) {
	desired, until, err := m.desired(ctx)
	if err != nil {
		return false, err
	}
	running, err := m.request(ctx, http.MethodGet, "/config/", nil)
	if err != nil {
		return false, err
	}
	if same, err := equalJSON(running, desired); err != nil {
		return false, fmt.Errorf("proxy returned an unreadable configuration")
	} else if same {
		m.remember(desired, until, "")
		return false, nil
	}
	if _, err := m.request(ctx, http.MethodPost, "/load", desired); err != nil {
		return false, err
	}
	m.remember(desired, until, "load")
	return true, nil
}

// remember records what is running and why it was loaded: "startup" for
// the first load, "update" when the desired configuration changed (a new
// certificate), and "drift" when Caddy lost an unchanged one.
func (m *Manager) remember(desired []byte, until time.Time, event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case event == "":
	case m.applied == nil:
		m.reason = "startup"
	case bytes.Equal(m.applied, desired):
		m.reason = "drift"
	default:
		m.reason = "update"
	}
	m.applied = desired
	m.until = until
}

// Run reconciles until ctx ends: immediately, then every interval or on
// Trigger. Failures are logged once per distinct problem and retried.
func (m *Manager) Run(ctx context.Context) {
	applied := false
	for {
		loaded, err := m.Reconcile(ctx)
		if ctx.Err() != nil {
			return
		}
		m.report(err, loaded)
		if err == nil {
			applied = true
		}
		wait := m.interval
		if !applied && wait > time.Second {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (m *Manager) report(err error, loaded bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if message := err.Error(); message != m.problem {
			m.problem = message
			m.logger.Error("proxy configuration not applied", "error", message)
		}
		return
	}
	m.problem = ""
	if loaded {
		m.logger.Info("proxy configuration applied", "reason", m.reason)
	}
}

// request calls the admin API with the Host and Origin it accepts. Response
// bodies are never logged: a configuration may carry private keys.
func (m *Manager) request(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, m.admin.Scheme+"://"+m.admin.Host+path, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Origin", m.admin.Scheme+"://"+m.admin.Host)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := m.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("proxy admin API unreachable")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("proxy admin API response unreadable")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy admin API answered %s %s with status %d", method, path, response.StatusCode)
	}
	return data, nil
}

// equalJSON compares two JSON documents by value, since Caddy re-encodes the
// configuration it returns.
func equalJSON(left, right []byte) (bool, error) {
	var a, b any
	if err := json.Unmarshal(left, &a); err != nil {
		return false, err
	}
	if err := json.Unmarshal(right, &b); err != nil {
		return false, err
	}
	return reflect.DeepEqual(a, b), nil
}
