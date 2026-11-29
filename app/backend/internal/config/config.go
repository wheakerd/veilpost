package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HTTPAddr        string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	DataDir         string
	Development     bool
	// PublicOrigin is the only Origin accepted for write requests. It comes
	// from VPN_ACCESS_IP and VPN_ACCESS_PORT, or from the older
	// VPN_PUBLIC_ORIGIN; empty accepts any same-origin request.
	PublicOrigin string
	// AccessHost is the only Host header served when the access address is
	// set (host:port, IPv6 in brackets); empty serves any host.
	AccessHost string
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
	cfg.PublicOrigin = strings.TrimRight(value("VPN_PUBLIC_ORIGIN", ""), "/")
	if cfg.PublicOrigin != "" {
		origin, err := url.Parse(cfg.PublicOrigin)
		if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || (!cfg.Development && origin.Scheme != "https") || (origin.Scheme != "http" && origin.Scheme != "https") {
			return Config{}, fmt.Errorf("VPN_PUBLIC_ORIGIN must be an origin (HTTPS in production)")
		}
	}
	if err := loadAccess(&cfg, value("VPN_ACCESS_IP", ""), value("VPN_ACCESS_PORT", "")); err != nil {
		return Config{}, err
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

// loadAccess derives the accepted Host and Origin from the access address:
// the console is reached at ip:port, over HTTP on a loopback address or in
// development and over HTTPS otherwise.
func loadAccess(cfg *Config, ip, port string) error {
	if ip == "" && port == "" {
		return nil
	}
	if cfg.PublicOrigin != "" {
		return fmt.Errorf("set either VPN_ACCESS_IP and VPN_ACCESS_PORT or VPN_PUBLIC_ORIGIN, not both")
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
