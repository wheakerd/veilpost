// Package proxy manages the Caddy reverse proxy of the production Compose
// stack through Caddy's admin API: it builds the complete configuration from
// the access settings and keeps the running proxy on it.
package proxy

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"
)

const (
	// ListenPort is the port Caddy listens on inside its container; Compose
	// publishes it on VPN_ACCESS_IP:VPN_ACCESS_PORT.
	ListenPort = 8443
	// StaticRoot holds the production frontend build in the proxy image.
	StaticRoot = "/srv"
	// DefaultUpstream is the backend address on the internal network.
	DefaultUpstream = "backend:8080"
)

// contentSecurityPolicy keeps scripts, styles, connections and frames on
// the console's own origin. The page boots with one inline script and
// components set inline styles, so both allow 'unsafe-inline'.
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// Site is the address the console is served under.
type Site struct {
	// IP is the access IP. A loopback address is served over plain HTTP;
	// any other address over HTTPS with a certificate from Caddy's internal
	// CA, whose root stays in the proxy's data volume.
	IP netip.Addr
	// Domain binding (serving only https://DOMAIN with a certificate from the
	// certificate module) is not implemented yet. It belongs here, next to
	// IP, and Build must keep refusing it until it is.
	Domain string
}

// HTTPS reports whether the site is served over TLS.
func (s Site) HTTPS() bool { return !s.IP.Unmap().IsLoopback() }

// Build returns the complete Caddy configuration for site. adminHost is the
// host:port the admin API listens on (only on the internal network) and the
// only Host and Origin it accepts; upstream is the backend address.
func Build(site Site, adminHost, upstream string) ([]byte, error) {
	if site.Domain != "" {
		return nil, fmt.Errorf("domain binding is not supported yet")
	}
	if !site.IP.IsValid() || site.IP.Zone() != "" || site.IP.IsUnspecified() || site.IP.IsMulticast() {
		return nil, fmt.Errorf("the access IP must be a single unicast address")
	}
	if _, _, err := net.SplitHostPort(adminHost); err != nil {
		return nil, fmt.Errorf("the admin address must be host:port")
	}
	if _, _, err := net.SplitHostPort(upstream); err != nil {
		return nil, fmt.Errorf("the upstream must be host:port")
	}
	ip := site.IP.Unmap().String()
	server := map[string]any{
		"listen": []string{":" + strconv.Itoa(ListenPort)},
		// Certificates and listeners are configured explicitly below; no
		// automatic certificates, redirects or port 80 listener.
		"automatic_https": map[string]any{"disable": true},
		"routes": []any{
			map[string]any{
				"match":    []any{map[string]any{"host": []string{ip}}},
				"handle":   []any{map[string]any{"handler": "subroute", "routes": siteRoutes(upstream)}},
				"terminal": true,
			},
			// Caddy routes only the accepted host; the backend checks Host
			// and Origin again.
			map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 421, "close": true}}},
		},
	}
	apps := map[string]any{"http": map[string]any{"servers": map[string]any{"console": server}}}
	if site.HTTPS() {
		// Browsers send no SNI for an IP address, so the certificate is chosen
		// by default_sni.
		server["tls_connection_policies"] = []any{map[string]any{"default_sni": ip}}
		apps["tls"] = map[string]any{
			"certificates": map[string]any{"automate": []string{ip}},
			"automation": map[string]any{"policies": []any{map[string]any{
				"subjects": []string{ip},
				"issuers":  []any{map[string]any{"module": "internal", "ca": "local"}},
			}}},
		}
		// The container cannot and must not change the host's trust store.
		apps["pki"] = map[string]any{"certificate_authorities": map[string]any{"local": map[string]any{"install_trust": false}}}
	}
	config := map[string]any{
		"admin": map[string]any{
			"listen":         adminHost,
			"origins":        []string{adminHost},
			"enforce_origin": true,
			// The configuration is pushed again after a restart; it is never
			// written to the proxy's volumes.
			"config": map[string]any{"persist": false},
		},
		"logging": Logging(),
		"apps":    apps,
	}
	return json.Marshal(config)
}

// Logging keeps Caddy's per-request admin API log out of the proxy log: the
// backend and the health check call it every few seconds. The proxy image's
// bootstrap configuration uses the same setting.
func Logging() map[string]any {
	return map[string]any{"logs": map[string]any{"default": map[string]any{"exclude": []string{"admin.api"}}}}
}

// siteRoutes serves the console. HSTS is left out: browsers ignore it for IP
// addresses, and domain binding will add it.
func siteRoutes(upstream string) []any {
	headers := map[string]any{
		"X-Content-Type-Options":       []string{"nosniff"},
		"X-Frame-Options":              []string{"DENY"},
		"Referrer-Policy":              []string{"no-referrer"},
		"Cross-Origin-Opener-Policy":   []string{"same-origin"},
		"Cross-Origin-Resource-Policy": []string{"same-origin"},
		"Permissions-Policy":           []string{"camera=(), microphone=(), geolocation=(), payment=(), usb=()"},
		"Content-Security-Policy":      []string{contentSecurityPolicy},
	}
	fileServer := map[string]any{"handler": "file_server", "root": StaticRoot}
	encode := map[string]any{"handler": "encode", "encodings": map[string]any{"zstd": map[string]any{}, "gzip": map[string]any{}}, "prefer": []string{"zstd", "gzip"}}
	return []any{
		map[string]any{"handle": []any{map[string]any{
			"handler":  "headers",
			"response": map[string]any{"set": headers, "delete": []string{"Server"}, "deferred": true},
		}}},
		// The API keeps the browser's Host; Caddy replaces X-Forwarded-For
		// with the client address, which the backend trusts from this proxy.
		map[string]any{
			"match":    []any{map[string]any{"path": []string{"/api/*"}}},
			"handle":   []any{map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": upstream}}}},
			"terminal": true,
		},
		// Hashed build assets: immutable, and never the History fallback.
		map[string]any{
			"match": []any{map[string]any{"path": []string{"/static/*"}}},
			"handle": []any{
				// Only found files are cacheable; a 404 must not stick.
				map[string]any{"handler": "headers", "response": map[string]any{
					"set":      map[string]any{"Cache-Control": []string{"public, max-age=31536000, immutable"}},
					"deferred": true,
					"require":  map[string]any{"status_code": []int{2, 3}},
				}},
				encode, fileServer,
			},
			"terminal": true,
		},
		// History fallback: unknown paths serve index.html for the router.
		map[string]any{
			"match":  []any{map[string]any{"file": map[string]any{"root": StaticRoot, "try_files": []string{"{http.request.uri.path}", "/index.html"}}}},
			"handle": []any{map[string]any{"handler": "rewrite", "uri": "{http.matchers.file.relative}"}},
		},
		map[string]any{"handle": []any{
			map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{"Cache-Control": []string{"no-cache"}}}},
			encode, fileServer,
		}},
	}
}
