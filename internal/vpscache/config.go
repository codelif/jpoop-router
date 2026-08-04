// Package vpscache implements the standalone cache in front of a router's
// public chunk origin.
package vpscache

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultCapacityBytes int64 = 20_000_000_000
	publicPath                 = "/api/browse/chunk/public"
	originPath                 = "/api/browse/chunk/origin"
)

// Config is the complete standalone service configuration.
type Config struct {
	Listen   string `toml:"listen"`
	CacheDir string `toml:"cache_dir"`
	// CapacityBytes is a hard bound on stored and incomplete chunk payload
	// bytes. index.json and filesystem metadata are intentionally outside it.
	CapacityBytes    int64  `toml:"capacity_bytes"`
	OriginURL        string `toml:"origin_url"`
	OriginCAFile     string `toml:"origin_ca_file"`
	OriginServerName string `toml:"origin_server_name"`
}

// LoadConfig reads and strictly validates a TOML configuration file.
func LoadConfig(path string) (*Config, error) {
	var cfg Config
	meta, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, key := range undecoded {
			keys = append(keys, key.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	client, err := cfg.httpClient()
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	client.CloseIdleConnections()
	return &cfg, nil
}

// Validate applies defaults and rejects unsafe service or origin addresses.
func (c *Config) Validate() error {
	if c.CapacityBytes == 0 {
		c.CapacityBytes = DefaultCapacityBytes
	}
	if c.CapacityBytes < 1 {
		return errors.New("capacity_bytes must be positive")
	}
	if c.CacheDir == "" {
		return errors.New("cache_dir is required")
	}

	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil || port == "" {
		return fmt.Errorf("listen must be a loopback IP and port: %q", c.Listen)
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber > 65535 {
		return fmt.Errorf("listen must use a numeric port: %q", c.Listen)
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.IsLoopback() {
		return fmt.Errorf("listen must use a numeric loopback IP: %q", c.Listen)
	}

	origin, err := c.originURL()
	if err != nil {
		return err
	}
	if c.OriginServerName != "" {
		if strings.ContainsAny(c.OriginServerName, "/:\\") {
			return errors.New("origin_server_name must be a DNS name")
		}
	}
	if origin.Hostname() == "" {
		return errors.New("origin_url must include a host")
	}
	return nil
}

func (c Config) originURL() (*url.URL, error) {
	origin, err := url.Parse(c.OriginURL)
	if err != nil {
		return nil, fmt.Errorf("origin_url: %w", err)
	}
	if origin.Scheme != "https" {
		return nil, errors.New("origin_url must use https")
	}
	if origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("origin_url must not contain credentials, a query, or a fragment")
	}
	if origin.Path != "" && origin.Path != "/" && origin.Path != originPath {
		return nil, fmt.Errorf("origin_url path must be %s", originPath)
	}
	origin.Path = originPath
	origin.RawPath = ""
	return origin, nil
}

func (c Config) httpClient() (*http.Client, error) {
	var roots *x509.CertPool
	if c.OriginCAFile != "" {
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		pem, err := os.ReadFile(c.OriginCAFile)
		if err != nil {
			return nil, fmt.Errorf("read origin_ca_file: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("origin_ca_file contains no certificates")
		}
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
			ServerName: c.OriginServerName,
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("origin redirects are disabled")
		},
	}, nil
}
