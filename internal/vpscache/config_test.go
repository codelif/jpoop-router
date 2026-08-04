package vpscache

import (
	"crypto/tls"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigRequiresLoopbackAndVerifiedHTTPS(t *testing.T) {
	base := Config{
		Listen:        "127.0.0.1:8080",
		CacheDir:      t.TempDir(),
		CapacityBytes: 1,
		OriginURL:     "https://router.example",
	}
	tests := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"public listen", func(c *Config) { c.Listen = "0.0.0.0:8080" }, "loopback"},
		{"hostname listen", func(c *Config) { c.Listen = "localhost:8080" }, "numeric loopback"},
		{"plain origin", func(c *Config) { c.OriginURL = "http://router.example" }, "must use https"},
		{"origin path", func(c *Config) { c.OriginURL = "https://router.example/other" }, "path must be " + originPath},
		{"origin credentials", func(c *Config) { c.OriginURL = "https://user@router.example" }, "must not contain credentials"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			test.change(&cfg)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Validate() error = %v, want containing %q", err, test.want)
			}
		})
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid TLS configuration: %v", err)
	}
	withFixedPath := base
	withFixedPath.OriginURL += originPath
	if err := withFixedPath.Validate(); err != nil {
		t.Fatalf("fixed origin path was rejected: %v", err)
	}
	client, err := base.httpClient()
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*http.Transport)
	if transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("origin TLS verification is disabled")
	}
	if transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("minimum TLS version = %x", transport.TLSClientConfig.MinVersion)
	}
}

func TestLoadConfigIsStrictAndDefaultsCapacity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.toml")
	data := []byte("listen = \"[::1]:8080\"\ncache_dir = \"/tmp/cache\"\norigin_url = \"https://router.example\"\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CapacityBytes != DefaultCapacityBytes {
		t.Fatalf("capacity = %d, want %d", cfg.CapacityBytes, DefaultCapacityBytes)
	}
	if err := os.WriteFile(path, append(data, []byte("mystery = true\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "unknown keys: mystery") {
		t.Fatalf("unknown key error = %v", err)
	}
}
