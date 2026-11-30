package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/database"
)

type Config struct {
	HTTPAddr        string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	// DataDir holds master.key.
	DataDir     string
	Development bool
	// Database is the PostgreSQL server, database and role (VPN_DATABASE_*).
	Database database.Config
	// AccessIP and AccessPort are the console address (VPN_ACCESS_IP and
	// VPN_ACCESS_PORT); both are zero when no access address is set.
	AccessIP   netip.Addr
	AccessPort int
	// AccessDomain is the bound domain (VPN_ACCESS_DOMAIN). When set, the
	// console answers only at https://AccessDomain, on port 443 of AccessIP.
	AccessDomain string
	// PublicOrigin is the only Origin accepted for write requests, derived
	// from the access address; empty accepts any same-origin request.
	PublicOrigin string
	// AccessHost is the only Host header served when the access address is
	// set (host:port, IPv6 in brackets); empty serves any host.
	AccessHost string
	// ProxyAdmin is the admin API of the managed Caddy proxy
	// (VPN_PROXY_ADMIN, http://host:port); empty manages no proxy.
	ProxyAdmin string
	// TrustedProxies lists the reverse proxies whose X-Forwarded-For header
	// identifies the client for rate limiting. Empty trusts no forwarded header.
	TrustedProxies []string
}

func Load() (Config, error) {
	return LoadFrom(os.LookupEnv)
}

// LoadFrom reads the configuration through lookup, which reports whether a
// variable is set, as os.LookupEnv does.
func LoadFrom(lookup func(string) (string, bool)) (Config, error) {
	value := func(name, fallback string) string {
		if result, exists := lookup(name); exists {
			return result
		}
		return fallback
	}
	cfg := Config{HTTPAddr: value("VPN_HTTP_ADDR", "127.0.0.1:8080")}
	environment := value("VPN_ENV", "production")
	if environment != "production" && environment != "development" {
		return Config{}, fmt.Errorf("VPN_ENV must be production or development")
	}
	cfg.Development = environment == "development"
	cfg.DataDir = value("VPN_DATA_DIR", "data")
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Config{}, fmt.Errorf("VPN_DATA_DIR must not be empty")
	}
	if err := loadDatabase(&cfg, value); err != nil {
		return Config{}, err
	}
	// A retired setting stops the service rather than being ignored.
	if value("VPN_PUBLIC_ORIGIN", "") != "" {
		return Config{}, fmt.Errorf("VPN_PUBLIC_ORIGIN is no longer supported; set VPN_ACCESS_IP and VPN_ACCESS_PORT")
	}
	if err := loadAccess(&cfg, value("VPN_ACCESS_IP", ""), value("VPN_ACCESS_PORT", "")); err != nil {
		return Config{}, err
	}
	if err := loadDomain(&cfg, value("VPN_ACCESS_DOMAIN", "")); err != nil {
		return Config{}, err
	}
	cfg.ProxyAdmin = value("VPN_PROXY_ADMIN", "")
	if cfg.ProxyAdmin != "" {
		admin, err := url.Parse(cfg.ProxyAdmin)
		if err != nil || admin.Scheme != "http" || admin.Hostname() == "" || admin.Port() == "" || admin.User != nil || admin.Path != "" || admin.RawQuery != "" || admin.Fragment != "" {
			return Config{}, fmt.Errorf("VPN_PROXY_ADMIN must be http://host:port")
		}
		if cfg.AccessHost == "" {
			return Config{}, fmt.Errorf("VPN_PROXY_ADMIN requires VPN_ACCESS_IP and VPN_ACCESS_PORT")
		}
	}
	for _, entry := range strings.Split(value("VPN_TRUSTED_PROXIES", ""), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			address, addressErr := netip.ParseAddr(entry)
			if addressErr != nil || address.Zone() != "" {
				return Config{}, fmt.Errorf("VPN_TRUSTED_PROXIES must be a comma-separated list of IP addresses or CIDR ranges")
			}
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		cfg.TrustedProxies = append(cfg.TrustedProxies, prefix.Masked().String())
	}
	_, port, err := net.SplitHostPort(cfg.HTTPAddr)
	if err != nil {
		return Config{}, fmt.Errorf("VPN_HTTP_ADDR must be a host:port address")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 0 || portNumber > 65535 {
		return Config{}, fmt.Errorf("VPN_HTTP_ADDR must use a port between 0 and 65535")
	}
	if err := cfg.LogLevel.UnmarshalText([]byte(value("VPN_LOG_LEVEL", "info"))); err != nil {
		return Config{}, fmt.Errorf("VPN_LOG_LEVEL must be a valid slog level")
	}
	cfg.ShutdownTimeout, err = time.ParseDuration(value("VPN_SHUTDOWN_TIMEOUT", "10s"))
	if err != nil || cfg.ShutdownTimeout <= 0 {
		return Config{}, fmt.Errorf("VPN_SHUTDOWN_TIMEOUT must be a positive duration, such as 10s")
	}
	return cfg, nil
}

// loadDatabase reads the PostgreSQL settings. The password is only ever
// read from VPN_DATABASE_PASSWORD_FILE, never from the environment.
func loadDatabase(cfg *Config, value func(name, fallback string) string) error {
	if value("VPN_DATABASE_PASSWORD", "") != "" || value("VPN_DATABASE_URL", "") != "" {
		return errors.New("the database password is read only from VPN_DATABASE_PASSWORD_FILE; unset VPN_DATABASE_PASSWORD and VPN_DATABASE_URL")
	}
	port := value("VPN_DATABASE_PORT", "5432")
	number, err := strconv.Atoi(port)
	if err != nil || strconv.Itoa(number) != port {
		return errors.New("VPN_DATABASE_PORT must be a port between 1 and 65535")
	}
	cfg.Database = database.Config{
		Host: value("VPN_DATABASE_HOST", "127.0.0.1"), Port: number,
		Name: value("VPN_DATABASE_NAME", "veilpost"), User: value("VPN_DATABASE_USER", "veilpost"),
		PasswordFile: value("VPN_DATABASE_PASSWORD_FILE", ""),
	}
	return cfg.Database.Validate()
}

// loadAccess derives the accepted Host and Origin from the access address:
// the console is reached at ip:port, over HTTP on a loopback address or in
// development and over HTTPS otherwise.
func loadAccess(cfg *Config, ip, port string) error {
	if ip == "" && port == "" {
		return nil
	}
	address, err := netip.ParseAddr(ip)
	if err != nil || address.Zone() != "" || address.IsUnspecified() || address.IsMulticast() {
		return fmt.Errorf("VPN_ACCESS_IP must be a single IP address of this host")
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 || strconv.Itoa(number) != port {
		return fmt.Errorf("VPN_ACCESS_PORT must be a port between 1 and 65535")
	}
	address = address.Unmap()
	cfg.AccessIP, cfg.AccessPort = address, number
	scheme := "https"
	if address.IsLoopback() || cfg.Development {
		scheme = "http"
	}
	// Browsers omit the default port of the scheme from Host and Origin.
	cfg.AccessHost = net.JoinHostPort(address.String(), port)
	if (scheme == "https" && number == 443) || (scheme == "http" && number == 80) {
		cfg.AccessHost = strings.TrimSuffix(cfg.AccessHost, ":"+port)
	}
	cfg.PublicOrigin = scheme + "://" + cfg.AccessHost
	return nil
}

// domainLabel is one label of a domain in the form `veilpost-api access
// check-domain` prints: lower case ASCII, Unicode already in Punycode.
var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidDomain reports whether domain is a single DNS name of at least two
// labels in canonical form, without a wildcard or trailing dot, whose last
// label is not numeric.
func ValidDomain(domain string) bool {
	labels := strings.Split(domain, ".")
	if len(domain) > 253 || len(labels) < 2 || strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return false
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// loadDomain switches the accepted Host and Origin to the bound domain. A
// domain is served only by the production proxy, over HTTPS on port 443 of
// the access IP.
func loadDomain(cfg *Config, domain string) error {
	if domain == "" {
		return nil
	}
	if !ValidDomain(domain) {
		return fmt.Errorf("VPN_ACCESS_DOMAIN must be one lower-case DNS name such as console.example.com")
	}
	if cfg.Development {
		return fmt.Errorf("VPN_ACCESS_DOMAIN requires VPN_ENV=production")
	}
	if cfg.AccessHost == "" || cfg.AccessPort != 443 {
		return fmt.Errorf("VPN_ACCESS_DOMAIN requires VPN_ACCESS_IP and VPN_ACCESS_PORT=443")
	}
	cfg.AccessDomain = domain
	cfg.AccessHost = domain
	cfg.PublicOrigin = "https://" + domain
	return nil
}
