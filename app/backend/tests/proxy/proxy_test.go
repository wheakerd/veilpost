package proxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/proxy"
)

const adminHost = "caddy-admin:2019"

func build(t *testing.T, ip string) map[string]any {
	t.Helper()
	data, err := proxy.Build(proxy.Site{IP: netip.MustParseAddr(ip)}, adminHost, proxy.DefaultUpstream)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

// path walks nested JSON objects and arrays ("0" indexes an array).
func path(t *testing.T, value any, keys ...string) any {
	t.Helper()
	for _, key := range keys {
		switch node := value.(type) {
		case map[string]any:
			next, exists := node[key]
			if !exists {
				t.Fatalf("missing %q in %v", key, keys)
			}
			value = next
		case []any:
			index := int(key[0] - '0')
			if len(key) != 1 || index >= len(node) {
				t.Fatalf("bad index %q in %v", key, keys)
			}
			value = node[index]
		default:
			t.Fatalf("cannot descend into %T at %q", value, key)
		}
	}
	return value
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAdminIsRestrictedAndNeverPersists(t *testing.T) {
	config := build(t, "127.0.0.1")
	admin := path(t, config, "admin").(map[string]any)
	if admin["listen"] != adminHost || encoded(t, admin["origins"]) != `["caddy-admin:2019"]` || admin["enforce_origin"] != true {
		t.Fatalf("admin API not restricted: %v", admin)
	}
	if path(t, admin, "config", "persist") != false {
		t.Fatal("configuration autosave must be off")
	}
}

func TestLoopbackIsPlainHTTP(t *testing.T) {
	config := build(t, "127.0.0.1")
	server := path(t, config, "apps", "http", "servers", "console").(map[string]any)
	if encoded(t, server["listen"]) != `[":8443"]` {
		t.Fatalf("listen: %v", server["listen"])
	}
	if _, exists := server["tls_connection_policies"]; exists {
		t.Fatal("loopback must not use TLS")
	}
	for _, app := range []string{"tls", "pki"} {
		if _, exists := path(t, config, "apps").(map[string]any)[app]; exists {
			t.Fatalf("loopback configures no %s app", app)
		}
	}
	if path(t, server, "automatic_https", "disable") != true {
		t.Fatal("automatic HTTPS must be off; certificates are configured explicitly")
	}
	if encoded(t, path(t, server, "routes", "0", "match", "0", "host")) != `["127.0.0.1"]` {
		t.Fatal("only the access IP is routed")
	}
	if path(t, server, "routes", "1", "handle", "0", "status_code") != float64(421) {
		t.Fatal("other hosts must be refused")
	}
}

func TestNetworkAddressUsesTheInternalCA(t *testing.T) {
	config := build(t, "192.0.2.10")
	server := path(t, config, "apps", "http", "servers", "console")
	if path(t, server, "tls_connection_policies", "0", "default_sni") != "192.0.2.10" {
		t.Fatal("IP clients send no SNI; the IP certificate must be the default")
	}
	tls := path(t, config, "apps", "tls")
	if encoded(t, path(t, tls, "certificates", "automate")) != `["192.0.2.10"]` {
		t.Fatal("the IP certificate must be managed")
	}
	policy := path(t, tls, "automation", "policies", "0")
	if encoded(t, path(t, policy, "subjects")) != `["192.0.2.10"]` || encoded(t, path(t, policy, "issuers")) != `[{"ca":"local","module":"internal"}]` {
		t.Fatalf("policy: %v", policy)
	}
	if path(t, config, "apps", "pki", "certificate_authorities", "local", "install_trust") != false {
		t.Fatal("the container must not install the root into a trust store")
	}
}

func TestAddressesAreNormalized(t *testing.T) {
	for ip, want := range map[string]string{"::1": "::1", "::ffff:192.0.2.10": "192.0.2.10", "2001:db8::1": "2001:db8::1"} {
		config := build(t, ip)
		if got := encoded(t, path(t, config, "apps", "http", "servers", "console", "routes", "0", "match", "0", "host")); got != `["`+want+`"]` {
			t.Fatalf("%s: host %s", ip, got)
		}
	}
	if _, exists := path(t, build(t, "::1"), "apps").(map[string]any)["tls"]; exists {
		t.Fatal("IPv6 loopback is plain HTTP")
	}
}

func TestSiteRoutes(t *testing.T) {
	config := build(t, "192.0.2.10")
	routes := path(t, config, "apps", "http", "servers", "console", "routes", "0", "handle", "0", "routes").([]any)
	headers := path(t, routes[0], "handle", "0", "response")
	set := encoded(t, path(t, headers, "set"))
	for _, want := range []string{`"X-Content-Type-Options":["nosniff"]`, `"X-Frame-Options":["DENY"]`, `"Referrer-Policy":["no-referrer"]`, "frame-ancestors 'none'", "connect-src 'self'", "object-src 'none'"} {
		if !strings.Contains(set, want) {
			t.Fatalf("security header %s missing: %s", want, set)
		}
	}
	if encoded(t, path(t, headers, "delete")) != `["Server"]` {
		t.Fatal("the Server header is removed")
	}
	api := routes[1]
	if encoded(t, path(t, api, "match", "0", "path")) != `["/api/*"]` || path(t, api, "handle", "0", "upstreams", "0", "dial") != "backend:8080" || path(t, api, "terminal") != true {
		t.Fatalf("API route: %v", api)
	}
	if strings.Contains(encoded(t, api), "encode") {
		t.Fatal("API responses are not compressed")
	}
	assets := routes[2]
	if encoded(t, path(t, assets, "match", "0", "path")) != `["/static/*"]` || path(t, assets, "terminal") != true {
		t.Fatal("hashed assets never fall back to index.html")
	}
	fallback := path(t, routes[3], "match", "0", "file")
	if encoded(t, path(t, fallback, "try_files")) != `["{http.request.uri.path}","/index.html"]` || path(t, fallback, "root") != proxy.StaticRoot {
		t.Fatalf("History fallback: %v", fallback)
	}
	if !strings.Contains(encoded(t, routes[4]), `"handler":"file_server","root":"/srv"`) {
		t.Fatal("static files are served from the image")
	}
}

func TestBootstrapMatchesTheManagedAdminSettings(t *testing.T) {
	// The proxy image starts with docker/proxy/bootstrap.json; the backend
	// later loads Build's configuration. Their admin and logging settings must
	// agree so that loading never moves or opens the admin API.
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docker", "proxy", "bootstrap.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap map[string]any
	if err := json.Unmarshal(data, &bootstrap); err != nil {
		t.Fatal(err)
	}
	config := build(t, "127.0.0.1")
	if len(bootstrap) != 2 || encoded(t, bootstrap["admin"]) != encoded(t, config["admin"]) || encoded(t, bootstrap["logging"]) != encoded(t, config["logging"]) {
		t.Fatalf("bootstrap %s differs from the managed admin settings", data)
	}
}

func TestAssetCachingNeedsAFoundFile(t *testing.T) {
	routes := path(t, build(t, "127.0.0.1"), "apps", "http", "servers", "console", "routes", "0", "handle", "0", "routes").([]any)
	response := path(t, routes[2], "handle", "0", "response")
	if encoded(t, path(t, response, "require", "status_code")) != `[2,3]` || path(t, response, "deferred") != true {
		t.Fatalf("immutable caching must apply only to found files: %v", response)
	}
}

func TestBuildRejects(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.10")
	for name, call := range map[string]func() error{
		"domain": func() error {
			_, err := proxy.Build(proxy.Site{IP: ip, Domain: "Console.example"}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"wildcard": func() error {
			_, err := proxy.Build(proxy.Site{IP: ip, Domain: "*.example.com"}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"certificate without domain": func() error {
			_, err := proxy.Build(proxy.Site{IP: ip, Certificate: &proxy.Certificate{Chain: "c", Key: "k"}}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"empty key": func() error {
			_, err := proxy.Build(proxy.Site{IP: ip, Domain: "console.example", Certificate: &proxy.Certificate{Chain: "c"}}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"no IP": func() error { _, err := proxy.Build(proxy.Site{}, adminHost, proxy.DefaultUpstream); return err },
		"unspecified": func() error {
			_, err := proxy.Build(proxy.Site{IP: netip.IPv4Unspecified()}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"multicast": func() error {
			_, err := proxy.Build(proxy.Site{IP: netip.MustParseAddr("224.0.0.1")}, adminHost, proxy.DefaultUpstream)
			return err
		},
		"admin": func() error {
			_, err := proxy.Build(proxy.Site{IP: ip}, "caddy-admin", proxy.DefaultUpstream)
			return err
		},
		"upstream": func() error { _, err := proxy.Build(proxy.Site{IP: ip}, adminHost, "backend"); return err },
	} {
		if call() == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
	if _, err := proxy.New(proxy.Options{AdminURL: "http://caddy-admin:2019", Site: proxy.Site{IP: ip, Domain: "console.example"}}); err == nil {
		t.Fatal("a bound domain needs a certificate source")
	}
	for _, admin := range []string{"", "caddy-admin:2019", "https://caddy-admin:2019", "http://caddy-admin", "http://caddy-admin:2019/config", "http://u@caddy-admin:2019"} {
		if _, err := proxy.New(proxy.Options{AdminURL: admin, Site: proxy.Site{IP: ip}}); err == nil {
			t.Fatalf("%q: expected an invalid admin address to fail", admin)
		}
	}
}

// fakeCaddy is the part of Caddy's admin API the manager uses: it keeps the
// loaded configuration in memory, enforces Host and Origin, and can restart
// with its bootstrap configuration.
type fakeCaddy struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	config []byte
	loads  int
	reads  int
	fail   int // status for /load, 0 = success
	loaded chan struct{}
}

const bootstrap = `{"admin":{"listen":"caddy-admin:2019","origins":["caddy-admin:2019"],"enforce_origin":true,"config":{"persist":false}}}`

func newFakeCaddy(t *testing.T) *fakeCaddy {
	fake := &fakeCaddy{t: t, config: []byte(bootstrap), loaded: make(chan struct{}, 16)}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeCaddy) url() string { return f.server.URL }

func (f *fakeCaddy) serve(w http.ResponseWriter, r *http.Request) {
	host := strings.TrimPrefix(f.server.URL, "http://")
	if r.Host != host || r.Header.Get("Origin") != "http://"+host {
		http.Error(w, `{"error":"host or origin not allowed"}`, http.StatusForbidden)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/config/":
		f.reads++
		// Caddy re-encodes the stored configuration: same values, other layout.
		var value any
		if err := json.Unmarshal(f.config, &value); err != nil {
			f.t.Error(err)
		}
		data, _ := json.MarshalIndent(value, "", "\t")
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	case r.Method == http.MethodPost && r.URL.Path == "/load":
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "content type", http.StatusBadRequest)
			return
		}
		if f.fail != 0 {
			http.Error(w, `{"error":"loading config: secret detail"}`, f.fail)
			return
		}
		data, _ := io.ReadAll(r.Body)
		if !json.Valid(data) {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		f.config = data
		f.loads++
		f.loaded <- struct{}{}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCaddy) restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config = []byte(bootstrap)
}

func (f *fakeCaddy) counts() (loads, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads, f.reads
}

func (f *fakeCaddy) current() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.config)
}

func manager(t *testing.T, admin string, interval time.Duration, logs io.Writer) *proxy.Manager {
	t.Helper()
	if logs == nil {
		logs = io.Discard
	}
	m, err := proxy.New(proxy.Options{AdminURL: admin, Site: proxy.Site{IP: netip.MustParseAddr("192.0.2.10")}, Interval: interval,
		Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func desired(t *testing.T, m *proxy.Manager) []byte {
	t.Helper()
	data, err := m.Desired(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReconcilePushesOnlyWhenDifferent(t *testing.T) {
	fake := newFakeCaddy(t)
	m := manager(t, fake.url(), time.Hour, nil)
	ctx := context.Background()
	if loaded, err := m.Reconcile(ctx); err != nil || !loaded {
		t.Fatalf("first reconcile must load: %v %v", loaded, err)
	}
	if !bytes.Equal(fake.current(), desired(t, m)) {
		t.Fatal("the full desired configuration is loaded")
	}
	if loaded, err := m.Reconcile(ctx); err != nil || loaded {
		t.Fatalf("an equal configuration must not be loaded again: %v %v", loaded, err)
	}
	fake.restart()
	if loaded, err := m.Reconcile(ctx); err != nil || !loaded {
		t.Fatalf("a restarted proxy must be configured again: %v %v", loaded, err)
	}
	if loads, _ := fake.counts(); loads != 2 {
		t.Fatalf("loads: %d", loads)
	}
}

func TestReconcileErrors(t *testing.T) {
	fake := newFakeCaddy(t)
	fake.fail = http.StatusBadRequest
	m := manager(t, fake.url(), time.Hour, nil)
	_, err := m.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "secret detail") {
		t.Fatalf("a rejected load reports only its status: %v", err)
	}
	unreachable := httptest.NewServer(http.NotFoundHandler())
	address := unreachable.URL
	unreachable.Close()
	if _, err := manager(t, address, time.Hour, nil).Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("unreachable: %v", err)
	}
	wrongHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer wrongHost.Close()
	if _, err := manager(t, wrongHost.URL, time.Hour, nil).Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("forbidden: %v", err)
	}
}

type lockedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

func waitLoad(t *testing.T, fake *fakeCaddy) {
	t.Helper()
	select {
	case <-fake.loaded:
	case <-time.After(5 * time.Second):
		t.Fatal("no configuration was loaded")
	}
}

func TestRunRestoresDriftAndTrigger(t *testing.T) {
	fake := newFakeCaddy(t)
	logs := &lockedBuffer{}
	m := manager(t, fake.url(), 20*time.Millisecond, logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	waitLoad(t, fake)
	// After a restart, the periodic comparison restores the configuration.
	fake.restart()
	waitLoad(t, fake)
	// The manager logs after the load returns.
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), `"reason":"drift"`) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if !bytes.Equal(fake.current(), desired(t, m)) {
		t.Fatal("drift was not repaired")
	}
	output := logs.String()
	if !strings.Contains(output, `"reason":"startup"`) || !strings.Contains(output, `"reason":"drift"`) {
		t.Fatalf("logs: %s", output)
	}
	if strings.Contains(output, "reverse_proxy") || strings.Contains(output, "192.0.2.10") {
		t.Fatalf("logs must not carry the configuration: %s", output)
	}

	// Trigger compares at once instead of waiting for the interval.
	slow := newFakeCaddy(t)
	triggered := manager(t, slow.url(), time.Hour, nil)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go triggered.Run(ctx)
	waitLoad(t, slow)
	slow.restart()
	triggered.Trigger()
	waitLoad(t, slow)
}

func TestRunRetriesUntilTheProxyAnswers(t *testing.T) {
	fake := newFakeCaddy(t)
	fake.fail = http.StatusServiceUnavailable
	logs := &lockedBuffer{}
	// The interval is long; before the first success attempts repeat every second.
	m := manager(t, fake.url(), time.Hour, logs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, reads := fake.counts(); reads >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no retry before the first success")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fake.mu.Lock()
	fake.fail = 0
	fake.mu.Unlock()
	waitLoad(t, fake)
	if count := strings.Count(logs.String(), "proxy configuration not applied"); count != 1 {
		t.Fatalf("a repeated problem is logged once, got %d: %s", count, logs.String())
	}
}

const (
	testChain = "-----BEGIN CERTIFICATE-----\nchain-fixture\n-----END CERTIFICATE-----\n"
	testKey   = "-----BEGIN EC PRIVATE KEY-----\nkey-fixture\n-----END EC PRIVATE KEY-----\n"
)

func buildDomain(t *testing.T, ip string, certificate *proxy.Certificate) map[string]any {
	t.Helper()
	data, err := proxy.Build(proxy.Site{IP: netip.MustParseAddr(ip), Domain: "console.example.com", Certificate: certificate}, adminHost, proxy.DefaultUpstream)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestDomainServesOnlyTheDomainOverHTTPS(t *testing.T) {
	// The access IP only decides where Compose publishes port 443; even a
	// loopback IP is served over HTTPS once a domain is bound.
	for _, ip := range []string{"127.0.0.1", "192.0.2.10"} {
		config := buildDomain(t, ip, &proxy.Certificate{Chain: testChain, Key: testKey})
		server := path(t, config, "apps", "http", "servers", "console").(map[string]any)
		if encoded(t, server["listen"]) != `[":8443"]` || path(t, server, "automatic_https", "disable") != true {
			t.Fatalf("%s: one listener, no automatic HTTPS and no port 80: %v", ip, server)
		}
		if encoded(t, path(t, server, "routes", "0", "match", "0", "host")) != `["console.example.com"]` {
			t.Fatalf("%s: only the domain is routed", ip)
		}
		if strings.Contains(encoded(t, server["routes"]), ip) {
			t.Fatalf("%s: the IP must not be routed", ip)
		}
		if path(t, server, "routes", "1", "handle", "0", "status_code") != float64(421) {
			t.Fatal("other hosts must be refused")
		}
		// The only connection policy needs the domain's SNI, so clients that
		// connect by IP (no SNI) or name another host get no certificate.
		policies := path(t, server, "tls_connection_policies").([]any)
		if len(policies) != 1 || encoded(t, path(t, policies[0], "match", "sni")) != `["console.example.com"]` ||
			encoded(t, path(t, policies[0], "certificate_selection", "any_tag")) != `["`+proxy.CertificateTag+`"]` {
			t.Fatalf("policies: %v", policies)
		}
		if _, exists := policies[0].(map[string]any)["default_sni"]; exists {
			t.Fatal("no default certificate may answer IP clients")
		}
		if encoded(t, server["protocols"]) != `["h1","h2"]` {
			t.Fatal("HTTP/3 is off; only the TCP port is published")
		}
		loaded := path(t, config, "apps", "tls", "certificates", "load_pem", "0")
		if path(t, loaded, "certificate") != testChain || path(t, loaded, "key") != testKey || encoded(t, path(t, loaded, "tags")) != `["`+proxy.CertificateTag+`"]` {
			t.Fatalf("certificate: %v", loaded)
		}
		tls := path(t, config, "apps", "tls").(map[string]any)
		if _, exists := tls["automation"]; exists {
			t.Fatal("the domain certificate comes from the certificate module, never from Caddy's issuers")
		}
		if _, exists := path(t, config, "apps").(map[string]any)["pki"]; exists {
			t.Fatal("the internal CA is not used for a domain")
		}
		if path(t, config, "admin", "config", "persist") != false {
			t.Fatal("a configuration with a private key is never persisted")
		}
	}
}

func TestDomainSendsHSTS(t *testing.T) {
	headers := func(config map[string]any) string {
		routes := path(t, config, "apps", "http", "servers", "console", "routes", "0", "handle", "0", "routes").([]any)
		return encoded(t, path(t, routes[0], "handle", "0", "response", "set"))
	}
	if set := headers(buildDomain(t, "192.0.2.10", nil)); !strings.Contains(set, `"Strict-Transport-Security":["max-age=31536000"]`) {
		t.Fatalf("HSTS missing: %s", set)
	}
	if set := headers(build(t, "192.0.2.10")); strings.Contains(set, "Strict-Transport-Security") {
		t.Fatal("browsers ignore HSTS for IP addresses; IP access sends none")
	}
}

func TestDomainWithoutCertificateFailsClosed(t *testing.T) {
	config := buildDomain(t, "192.0.2.10", nil)
	if tls := path(t, config, "apps", "tls").(map[string]any); len(tls) != 0 {
		t.Fatalf("no certificate is loaded: %v", tls)
	}
	server := path(t, config, "apps", "http", "servers", "console")
	if encoded(t, path(t, server, "tls_connection_policies", "0", "match", "sni")) != `["console.example.com"]` {
		t.Fatal("the server stays TLS-only for the domain")
	}
	if strings.Contains(encoded(t, config), "192.0.2.10") {
		t.Fatal("access by IP stays closed")
	}
}

type certificateSource struct {
	mu          sync.Mutex
	certificate *proxy.Certificate
	err         error
}

func (s *certificateSource) get(context.Context) (*proxy.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.certificate, s.err
}

func (s *certificateSource) set(certificate *proxy.Certificate, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.certificate, s.err = certificate, err
}

func TestManagerFollowsTheDomainCertificate(t *testing.T) {
	fake := newFakeCaddy(t)
	logs := &lockedBuffer{}
	source := &certificateSource{}
	m, err := proxy.New(proxy.Options{AdminURL: fake.url(), Site: proxy.Site{IP: netip.MustParseAddr("192.0.2.10"), Domain: "console.example.com",
		Certificate: &proxy.Certificate{Chain: "ignored", Key: "ignored"}}, Certificate: source.get, Interval: time.Hour,
		Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	// Without a certificate the domain-only configuration is pushed anyway.
	waitLoad(t, fake)
	if strings.Contains(string(fake.current()), "load_pem") || !strings.Contains(string(fake.current()), "console.example.com") {
		t.Fatal("fail-closed configuration expected")
	}
	// A new certificate is loaded when the certificate module reports it.
	source.set(&proxy.Certificate{Chain: testChain, Key: testKey, NotAfter: time.Now().Add(time.Hour)}, nil)
	m.Trigger()
	waitLoad(t, fake)
	if !strings.Contains(string(fake.current()), "key-fixture") {
		t.Fatal("the certificate was not loaded")
	}
	// A store failure keeps the running configuration instead of dropping
	// the certificate.
	source.set(nil, errors.New("database locked"))
	m.Trigger()
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), "certificate store is unavailable") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(string(fake.current()), "key-fixture") {
		t.Fatal("a store failure must not unload the certificate")
	}
	// A deleted or expired certificate is unloaded.
	source.set(nil, nil)
	m.Trigger()
	waitLoad(t, fake)
	if strings.Contains(string(fake.current()), "key-fixture") {
		t.Fatal("the certificate must be unloaded")
	}
	cancel()
	output := logs.String()
	for _, want := range []string{`"reason":"startup"`, `"reason":"update"`, "no valid certificate covers the bound domain", "a valid certificate covers the bound domain again"} {
		if !strings.Contains(output, want) {
			t.Fatalf("log %q missing: %s", want, output)
		}
	}
	if strings.Count(output, "no valid certificate covers the bound domain") != 2 {
		t.Fatalf("a missing certificate is logged once per loss: %s", output)
	}
	for _, secret := range []string{"key-fixture", "chain-fixture", "console.example.com"} {
		if strings.Contains(output, secret) {
			t.Fatalf("logs must not carry %s: %s", secret, output)
		}
	}
}

func TestStoreOutageKeepsTheCertificateOnlyUntilItExpires(t *testing.T) {
	fake := newFakeCaddy(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	source := &certificateSource{}
	source.set(&proxy.Certificate{Chain: testChain, Key: testKey, NotAfter: now.Add(time.Hour)}, nil)
	m, err := proxy.New(proxy.Options{AdminURL: fake.url(), Site: proxy.Site{IP: netip.MustParseAddr("192.0.2.10"), Domain: "console.example.com"},
		Certificate: source.get, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if loaded, err := m.Reconcile(ctx); err != nil || !loaded {
		t.Fatalf("load: %v %v", loaded, err)
	}
	// While the certificate is valid, an outage keeps it running.
	source.set(nil, errors.New("database locked"))
	if _, err := m.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), "certificate store is unavailable") {
		t.Fatalf("outage: %v", err)
	}
	if !strings.Contains(string(fake.current()), "key-fixture") {
		t.Fatal("a valid certificate stays loaded during an outage")
	}
	// An outage that outlasts the certificate unloads it.
	mu.Lock()
	now = now.Add(time.Hour)
	mu.Unlock()
	if loaded, err := m.Reconcile(ctx); err != nil || !loaded {
		t.Fatalf("expired during the outage: %v %v", loaded, err)
	}
	if current := string(fake.current()); strings.Contains(current, "key-fixture") || !strings.Contains(current, "console.example.com") {
		t.Fatal("the expired key must be unloaded and the domain stay closed to IP access")
	}
	// It stays unloaded while the outage lasts.
	if loaded, err := m.Reconcile(ctx); err != nil || loaded {
		t.Fatalf("unchanged after expiry: %v %v", loaded, err)
	}
	// An outage at startup serves the domain without a certificate, never by IP.
	fresh := newFakeCaddy(t)
	started, err := proxy.New(proxy.Options{AdminURL: fresh.url(), Site: proxy.Site{IP: netip.MustParseAddr("192.0.2.10"), Domain: "console.example.com"},
		Certificate: source.get, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if loaded, err := started.Reconcile(ctx); err != nil || !loaded || strings.Contains(string(fresh.current()), "load_pem") {
		t.Fatalf("startup outage: %v %v", loaded, err)
	}
}

func TestAdminRedirectsAreNotFollowed(t *testing.T) {
	var forwarded []string
	var mu sync.Mutex
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		forwarded = append(forwarded, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()
	}))
	defer elsewhere.Close()
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(bootstrap))
			return
		}
		// 307 and 308 would make a following client replay the body.
		http.Redirect(w, r, elsewhere.URL+"/load", http.StatusTemporaryRedirect)
	}))
	defer admin.Close()
	source := &certificateSource{}
	source.set(&proxy.Certificate{Chain: testChain, Key: testKey, NotAfter: time.Now().Add(time.Hour)}, nil)
	m, err := proxy.New(proxy.Options{AdminURL: admin.URL, Site: proxy.Site{IP: netip.MustParseAddr("192.0.2.10"), Domain: "console.example.com"},
		Certificate: source.get})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("a redirect is a failed load: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(forwarded) != 0 {
		t.Fatalf("the configuration was sent elsewhere: %q", forwarded)
	}
}
