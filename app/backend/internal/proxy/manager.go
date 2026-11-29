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
	Site     Site
	// Upstream is the backend address; empty means DefaultUpstream.
	Upstream string
	// Interval between comparisons; zero means DefaultInterval. Until the
	// first configuration is applied, attempts repeat every second.
	Interval time.Duration
	// Client sends admin requests; nil uses a client with a 10-second timeout
	// that ignores proxy environment variables.
	Client *http.Client
	Logger *slog.Logger
}

// Manager keeps Caddy on the desired configuration: it pushes the full
// configuration at startup and whenever the running one differs, for
// example after Caddy restarted with only its bootstrap configuration.
type Manager struct {
	admin    *url.URL
	desired  []byte
	interval time.Duration
	client   *http.Client
	logger   *slog.Logger
	wake     chan struct{}

	mu      sync.Mutex
	problem string
}

// New validates the options and builds the desired configuration.
func New(options Options) (*Manager, error) {
	admin, err := url.Parse(options.AdminURL)
	if err != nil || admin.Scheme != "http" || admin.Port() == "" || admin.User != nil || (admin.Path != "" && admin.Path != "/") || admin.RawQuery != "" || admin.Fragment != "" {
		return nil, fmt.Errorf("the proxy admin address must be http://host:port")
	}
	upstream := options.Upstream
	if upstream == "" {
		upstream = DefaultUpstream
	}
	desired, err := Build(options.Site, admin.Host, upstream)
	if err != nil {
		return nil, err
	}
	interval := options.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	client := options.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{admin: admin, desired: desired, interval: interval, client: client, logger: logger, wake: make(chan struct{}, 1)}, nil
}

// Desired returns the configuration the manager applies.
func (m *Manager) Desired() []byte { return bytes.Clone(m.desired) }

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
	running, err := m.request(ctx, http.MethodGet, "/config/", nil)
	if err != nil {
		return false, err
	}
	if same, err := equalJSON(running, m.desired); err != nil {
		return false, fmt.Errorf("proxy returned an unreadable configuration")
	} else if same {
		return false, nil
	}
	if _, err := m.request(ctx, http.MethodPost, "/load", m.desired); err != nil {
		return false, err
	}
	return true, nil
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
		m.report(err, loaded, applied)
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

func (m *Manager) report(err error, loaded, applied bool) {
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
		reason := "startup"
		if applied {
			reason = "drift"
		}
		m.logger.Info("proxy configuration applied", "reason", reason)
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
