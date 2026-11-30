package config_test

import (
	"strings"
	"testing"
)

func TestDatabaseSettings(t *testing.T) {
	cfg, err := fromValues(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Database; got.Host != "127.0.0.1" || got.Port != 5432 || got.Name != "veilpost" || got.User != "veilpost" || got.PasswordFile != "" {
		t.Fatalf("database defaults: %+v", got)
	}
	cfg, err = fromValues(map[string]string{"VPN_DATABASE_HOST": "database", "VPN_DATABASE_PORT": "6543",
		"VPN_DATABASE_NAME": "console", "VPN_DATABASE_USER": "console_app", "VPN_DATABASE_PASSWORD_FILE": "/run/secrets/database-password"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Database; got.Host != "database" || got.Port != 6543 || got.Name != "console" || got.User != "console_app" ||
		got.PasswordFile != "/run/secrets/database-password" || got.Address() != "database:6543" {
		t.Fatalf("database settings: %+v", got)
	}
	// The password comes only from a file; a value or a URL in the
	// environment stops the service instead of being ignored.
	for _, test := range []struct{ key, value string }{
		{"VPN_DATABASE_PASSWORD", "secret"}, {"VPN_DATABASE_URL", "postgres://veilpost:secret@database/veilpost"},
		{"VPN_DATABASE_PORT", "0"}, {"VPN_DATABASE_PORT", "05432"}, {"VPN_DATABASE_PORT", "65536"},
		{"VPN_DATABASE_HOST", "data base"}, {"VPN_DATABASE_NAME", "Veilpost"}, {"VPN_DATABASE_USER", "veilpost;"},
	} {
		if _, err := fromValues(map[string]string{test.key: test.value}); err == nil {
			t.Fatalf("%s=%s accepted", test.key, test.value)
		} else if strings.Contains(err.Error(), "secret") {
			t.Fatalf("the error repeats the value: %v", err)
		}
	}
}
