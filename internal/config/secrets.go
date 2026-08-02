package config

import (
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Secrets resolves the named values referenced by the site configuration.
//
// Keeping them in a separate root-only file means the site configuration —
// which describes topology and is useful in bug reports, backups, and version
// control — never contains a wireless key or a tunnel identifier.
type Secrets struct {
	values map[string]string
	path   string
}

// LoadSecrets reads the secrets file, refusing to proceed if its permissions
// would let anyone but its owner read it.
func LoadSecrets(path string) (*Secrets, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("secrets %s: %w", path, err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf(
			"secrets %s: permissions %#o are too permissive, want 0600", path, mode)
	}

	var raw map[string]any
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return nil, fmt.Errorf("secrets %s: %w", path, err)
	}

	values := map[string]string{}
	if err := flatten("", raw, values); err != nil {
		return nil, fmt.Errorf("secrets %s: %w", path, err)
	}
	return &Secrets{values: values, path: path}, nil
}

// NewSecrets builds an in-memory secret set. Used by tests and by converge
// dry-runs that must not touch the real file.
func NewSecrets(values map[string]string) *Secrets {
	return &Secrets{values: maps.Clone(values), path: "(memory)"}
}

// flatten turns nested tables into dotted keys, so a reference of
// "uplink.ap-5g.key" resolves against either a nested table or a literal
// dotted key, whichever the operator finds more readable.
func flatten(prefix string, node map[string]any, out map[string]string) error {
	for key, value := range node {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		switch typed := value.(type) {
		case string:
			out[path] = typed
		case map[string]any:
			if err := flatten(path, typed, out); err != nil {
				return err
			}
		default:
			return fmt.Errorf("key %q must be a string or a table, got %T", path, value)
		}
	}
	return nil
}

// Get returns the secret registered under ref.
func (s *Secrets) Get(ref string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("secret %q requested but no secrets file is loaded", ref)
	}
	value, ok := s.values[ref]
	if !ok {
		return "", fmt.Errorf("secret %q is not defined in %s", ref, s.path)
	}
	if value == "" {
		return "", fmt.Errorf("secret %q in %s is empty", ref, s.path)
	}
	return value, nil
}

// Has reports whether ref is defined and non-empty.
func (s *Secrets) Has(ref string) bool {
	if s == nil {
		return false
	}
	return s.values[ref] != ""
}

// Missing returns every secret the configuration references but the secrets
// file does not define. Converge calls this up front so a deploy fails before
// it starts rewriting the network rather than halfway through.
func (c *Config) Missing(secrets *Secrets) []string {
	refs := map[string]bool{}
	for _, profile := range c.Uplink.Profiles {
		if profile.SecretRef != "" {
			refs[profile.SecretRef] = true
		}
	}
	if c.Egress.Mode == EgressXray && c.Egress.Xray.SecretRef != "" {
		refs[c.Egress.Xray.SecretRef] = true
	}

	var missing []string
	for ref := range refs {
		if !secrets.Has(ref) {
			missing = append(missing, ref)
		}
	}
	sort.Strings(missing)
	return missing
}

// Redact replaces every known secret value found in text with a placeholder.
// Applied to command output and driver errors before they reach the event log,
// which is readable through the console and copied into backups.
func (s *Secrets) Redact(text string) string {
	if s == nil || text == "" {
		return text
	}
	for _, value := range s.values {
		// Very short secrets would match everywhere and mangle the message
		// without meaningfully protecting anything.
		if len(value) < 6 {
			continue
		}
		text = strings.ReplaceAll(text, value, "[redacted]")
	}
	return text
}
