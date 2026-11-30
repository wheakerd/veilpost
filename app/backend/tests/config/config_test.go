package config_test

import (
	"github.com/wheakerd/veilpost/app/backend/internal/config"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func fromValues(values map[string]string) (config.Config, error) {
	return config.LoadFrom(func(key string) (string, bool) {
		value, exists := values[key]
		return value, exists
	})
}

func TestDefaults(t *testing.T) {
	cfg, err := fromValues(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != "127.0.0.1:8080" || cfg.LogLevel != slog.LevelInfo || cfg.ShutdownTimeout != 10*time.Second {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestEnvironmentOverrides(t *testing.T) {
	cfg, err := fromValues(map[string]string{
		"VPN_HTTP_ADDR": "[::1]:9090", "VPN_LOG_LEVEL": "debug", "VPN_SHUTDOWN_TIMEOUT": "250ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != "[::1]:9090" || cfg.LogLevel != slog.LevelDebug || cfg.ShutdownTimeout != 250*time.Millisecond {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestInvalidConfigurationFails(t *testing.T) {
	for _, test := range []struct{ key, value string }{
		{"VPN_HTTP_ADDR", ""}, {"VPN_HTTP_ADDR", "8080"},
		{"VPN_HTTP_ADDR", "127.0.0.1:-1"}, {"VPN_HTTP_ADDR", "127.0.0.1:65536"},
		{"VPN_HTTP_ADDR", "127.0.0.1:http"}, {"VPN_LOG_LEVEL", "verbose"},
		{"VPN_SHUTDOWN_TIMEOUT", "0s"}, {"VPN_SHUTDOWN_TIMEOUT", "-1s"},
		{"VPN_SHUTDOWN_TIMEOUT", "10"}, {"VPN_SHUTDOWN_TIMEOUT", ""},
		{"VPN_TRUSTED_PROXIES", "frontend"}, {"VPN_TRUSTED_PROXIES", "10.0.0.0/33"},
		{"VPN_TRUSTED_PROXIES", "fe80::1%eth0"},
	} {
		t.Run(test.key+"/"+test.value, func(t *testing.T) {
			if _, err := fromValues(map[string]string{test.key: test.value}); err == nil {
				t.Fatal("expected invalid configuration to fail")
			}
		})
	}
}

func TestOperatingSystemAssignedPort(t *testing.T) {
	cfg, err := fromValues(map[string]string{"VPN_HTTP_ADDR": "127.0.0.1:0"})
	if err != nil || cfg.HTTPAddr != "127.0.0.1:0" {
		t.Fatalf("port zero should be available for development: %+v, %v", cfg, err)
	}
}

func TestTrustedProxies(t *testing.T) {
	cfg, err := fromValues(nil)
	if err != nil || cfg.TrustedProxies != nil {
		t.Fatalf("no proxy is trusted by default: %+v, %v", cfg, err)
	}
	cfg, err = fromValues(map[string]string{"VPN_TRUSTED_PROXIES": " 10.1.2.3 , 172.16.5.0/12,::1,"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.1.2.3/32", "172.16.0.0/12", "::1/128"}
	if len(cfg.TrustedProxies) != len(want) {
		t.Fatalf("got %v, want %v", cfg.TrustedProxies, want)
	}
	for index := range want {
		if cfg.TrustedProxies[index] != want[index] {
			t.Fatalf("got %v, want %v", cfg.TrustedProxies, want)
		}
	}
}

func TestAccessAddress(t *testing.T) {
	for _, test := range []struct {
		values       map[string]string
		host, origin string
	}{
		{map[string]string{"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "3000"}, "127.0.0.1:3000", "http://127.0.0.1:3000"},
		{map[string]string{"VPN_ACCESS_IP": "::1", "VPN_ACCESS_PORT": "8443"}, "[::1]:8443", "http://[::1]:8443"},
		{map[string]string{"VPN_ACCESS_IP": "192.0.2.10", "VPN_ACCESS_PORT": "8443"}, "192.0.2.10:8443", "https://192.0.2.10:8443"},
		{map[string]string{"VPN_ACCESS_IP": "192.0.2.10", "VPN_ACCESS_PORT": "443"}, "192.0.2.10", "https://192.0.2.10"},
		{map[string]string{"VPN_ACCESS_IP": "::ffff:192.0.2.10", "VPN_ACCESS_PORT": "9000"}, "192.0.2.10:9000", "https://192.0.2.10:9000"},
		// The development stack stays on HTTP, also on a network address.
		{map[string]string{"VPN_ENV": "development", "VPN_ACCESS_IP": "192.0.2.10", "VPN_ACCESS_PORT": "80"}, "192.0.2.10", "http://192.0.2.10"},
	} {
		cfg, err := fromValues(test.values)
		if err != nil || cfg.AccessHost != test.host || cfg.PublicOrigin != test.origin {
			t.Fatalf("%v: got %q %q %v", test.values, cfg.AccessHost, cfg.PublicOrigin, err)
		}
	}
	if cfg, err := fromValues(nil); err != nil || cfg.AccessHost != "" || cfg.PublicOrigin != "" {
		t.Fatalf("no access address by default: %+v %v", cfg, err)
	}
}

func TestInvalidAccessAddressFails(t *testing.T) {
	for _, values := range []map[string]string{
		{"VPN_ACCESS_IP": "127.0.0.1"}, {"VPN_ACCESS_PORT": "3000"},
		{"VPN_ACCESS_IP": "0.0.0.0", "VPN_ACCESS_PORT": "3000"}, {"VPN_ACCESS_IP": "::", "VPN_ACCESS_PORT": "3000"},
		{"VPN_ACCESS_IP": "console.example", "VPN_ACCESS_PORT": "3000"}, {"VPN_ACCESS_IP": "fe80::1%eth0", "VPN_ACCESS_PORT": "3000"},
		{"VPN_ACCESS_IP": "224.0.0.1", "VPN_ACCESS_PORT": "3000"},
		{"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "0"}, {"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "65536"},
		{"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "03000"},
	} {
		if _, err := fromValues(values); err == nil {
			t.Fatalf("%v: expected invalid configuration to fail", values)
		}
	}
}

func TestPublicOriginIsRetired(t *testing.T) {
	// A leftover setting must stop the service instead of being ignored.
	for _, values := range []map[string]string{
		{"VPN_PUBLIC_ORIGIN": "https://console.example"},
		{"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "3000", "VPN_PUBLIC_ORIGIN": "https://console.example"},
	} {
		if _, err := fromValues(values); err == nil || !strings.Contains(err.Error(), "VPN_ACCESS_IP") {
			t.Fatalf("%v: expected VPN_PUBLIC_ORIGIN to be refused, got %v", values, err)
		}
	}
}

func TestAccessAddressParts(t *testing.T) {
	cfg, err := fromValues(map[string]string{"VPN_ACCESS_IP": "::ffff:192.0.2.10", "VPN_ACCESS_PORT": "9000"})
	if err != nil || cfg.AccessIP != netip.MustParseAddr("192.0.2.10") || cfg.AccessPort != 9000 {
		t.Fatalf("got %v %d %v", cfg.AccessIP, cfg.AccessPort, err)
	}
	if cfg, err := fromValues(nil); err != nil || cfg.AccessIP.IsValid() || cfg.AccessPort != 0 {
		t.Fatalf("no access address by default: %+v %v", cfg, err)
	}
}

func TestProxyAdmin(t *testing.T) {
	access := map[string]string{"VPN_ACCESS_IP": "127.0.0.1", "VPN_ACCESS_PORT": "3000"}
	with := func(admin string) map[string]string {
		values := map[string]string{"VPN_PROXY_ADMIN": admin}
		for key, value := range access {
			values[key] = value
		}
		return values
	}
	cfg, err := fromValues(with("http://caddy-admin:2019"))
	if err != nil || cfg.ProxyAdmin != "http://caddy-admin:2019" {
		t.Fatalf("got %q %v", cfg.ProxyAdmin, err)
	}
	if cfg, err := fromValues(access); err != nil || cfg.ProxyAdmin != "" {
		t.Fatalf("no proxy is managed by default: %q %v", cfg.ProxyAdmin, err)
	}
	for _, admin := range []string{"caddy-admin:2019", "https://caddy-admin:2019", "http://caddy-admin", "http://caddy-admin:2019/config",
		"http://user@caddy-admin:2019", "http://caddy-admin:2019?x=1", "http://:2019"} {
		if _, err := fromValues(with(admin)); err == nil {
			t.Fatalf("%q: expected invalid proxy admin address to fail", admin)
		}
	}
	if _, err := fromValues(map[string]string{"VPN_PROXY_ADMIN": "http://caddy-admin:2019"}); err == nil {
		t.Fatal("the proxy needs the access address")
	}
}

func TestBoundDomain(t *testing.T) {
	domain := map[string]string{"VPN_ACCESS_IP": "192.0.2.10", "VPN_ACCESS_PORT": "443", "VPN_ACCESS_DOMAIN": "console.example.com"}
	with := func(changes map[string]string) map[string]string {
		values := map[string]string{}
		for key, value := range domain {
			values[key] = value
		}
		for key, value := range changes {
			if value == "-" {
				delete(values, key)
			} else {
				values[key] = value
			}
		}
		return values
	}
	cfg, err := fromValues(domain)
	if err != nil {
		t.Fatal(err)
	}
	// The domain replaces the IP as the only accepted Host and Origin.
	if cfg.AccessDomain != "console.example.com" || cfg.AccessHost != "console.example.com" || cfg.PublicOrigin != "https://console.example.com" ||
		cfg.AccessIP != netip.MustParseAddr("192.0.2.10") || cfg.AccessPort != 443 {
		t.Fatalf("domain mode: %+v", cfg)
	}
	// Any access IP, loopback included, is served over HTTPS for a domain.
	if cfg, err := fromValues(with(map[string]string{"VPN_ACCESS_IP": "127.0.0.1"})); err != nil || cfg.PublicOrigin != "https://console.example.com" {
		t.Fatalf("loopback with a domain: %+v %v", cfg, err)
	}
	// An empty value is no domain.
	if cfg, err := fromValues(with(map[string]string{"VPN_ACCESS_DOMAIN": "", "VPN_ACCESS_PORT": "8443"})); err != nil || cfg.AccessDomain != "" || cfg.AccessHost != "192.0.2.10:8443" {
		t.Fatalf("empty domain: %+v %v", cfg, err)
	}
	for name, changes := range map[string]map[string]string{
		"development": {"VPN_ENV": "development"},
		"other port":  {"VPN_ACCESS_PORT": "8443"},
		"no address":  {"VPN_ACCESS_IP": "-", "VPN_ACCESS_PORT": "-"},
		"upper case":  {"VPN_ACCESS_DOMAIN": "Console.example.com"},
		"wildcard":    {"VPN_ACCESS_DOMAIN": "*.example.com"},
		"single":      {"VPN_ACCESS_DOMAIN": "localhost"},
		"trailing":    {"VPN_ACCESS_DOMAIN": "console.example.com."},
		"numeric":     {"VPN_ACCESS_DOMAIN": "192.0.2.10"},
		"port":        {"VPN_ACCESS_DOMAIN": "console.example.com:443"},
		"unicode":     {"VPN_ACCESS_DOMAIN": "控制台.example"},
		"hyphen":      {"VPN_ACCESS_DOMAIN": "-console.example.com"},
		"url":         {"VPN_ACCESS_DOMAIN": "https://console.example.com"},
	} {
		if _, err := fromValues(with(changes)); err == nil || !strings.Contains(err.Error(), "VPN_ACCESS_DOMAIN") {
			t.Fatalf("%s: expected VPN_ACCESS_DOMAIN to be refused, got %v", name, err)
		}
	}
	for _, valid := range []string{"console.example.com", "xn--3ds443g.example", "a.b", "a-1.example"} {
		if !config.ValidDomain(valid) {
			t.Fatalf("%s must be valid", valid)
		}
	}
}
