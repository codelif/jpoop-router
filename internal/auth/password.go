// Package auth handles console authentication: password verification, second
// factors, and login rate limiting.
//
// Only the privileged daemon uses this package. The console process forwards a
// submitted password over the control socket and learns nothing but the
// verdict, so the stored hash never enters the address space of the process
// that terminates TLS and parses HTTP.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// MinPasswordLength is the shortest accepted administrator password.
//
// Length is the only property enforced. Composition rules — a digit, a symbol,
// mixed case — reliably produce predictable passwords like "Password1!" while
// blocking genuinely strong passphrases, so they are deliberately absent.
const MinPasswordLength = 12

// Argon2 parameters. Tuned for a Raspberry Pi 4: 64 MiB and three passes take
// roughly a fifth of a second on a Cortex-A72, which is a negligible delay at
// a login prompt and a substantial obstacle to offline cracking.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

// Config is the stored authentication material.
type Config struct {
	// Algorithm allows a future migration to be detected rather than
	// silently misinterpreted.
	Algorithm string `json:"algorithm"`
	Salt      string `json:"salt"`
	Hash      string `json:"hash"`
	Time      uint32 `json:"time"`
	Memory    uint32 `json:"memory"`
	Threads   uint8  `json:"threads"`

	// Version changes whenever the password changes. Sessions record the
	// version they were issued under, so changing the password invalidates
	// every existing session without needing to enumerate them.
	Version string `json:"version"`

	// TOTPSecret is set when a second factor is enrolled.
	TOTPSecret string `json:"totp_secret,omitempty"`
}

// ErrNotInitialized means no password has been set.
var ErrNotInitialized = errors.New("auth: no administrator password is configured")

// Hash derives a verifier for a password.
func Hash(password string) (*Config, error) {
	if err := ValidatePassword(password); err != nil {
		return nil, err
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	digest := argon2.IDKey([]byte(password), salt,
		argonTime, argonMemory, argonThreads, argonKeyLen)

	version := make([]byte, 18)
	if _, err := rand.Read(version); err != nil {
		return nil, err
	}

	return &Config{
		Algorithm: "argon2id",
		Salt:      base64.StdEncoding.EncodeToString(salt),
		Hash:      base64.StdEncoding.EncodeToString(digest),
		Time:      argonTime,
		Memory:    argonMemory,
		Threads:   argonThreads,
		Version:   base64.RawURLEncoding.EncodeToString(version),
	}, nil
}

// ValidatePassword checks a candidate password against policy.
func ValidatePassword(password string) error {
	// Count runes, not bytes: a passphrase in a non-Latin script would
	// otherwise pass a byte-length check while being far shorter than it
	// appears, and a Latin one would be judged by the wrong measure.
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return fmt.Errorf("auth: the password must be at least %d characters",
			MinPasswordLength)
	}
	if len(password) > 1024 {
		// An unbounded password is a way to make the KDF do arbitrary work.
		return errors.New("auth: the password is too long")
	}
	if strings.TrimSpace(password) == "" {
		return errors.New("auth: the password cannot be blank")
	}
	return nil
}

// Verify reports whether the password matches the stored verifier.
func (c *Config) Verify(password string) bool {
	if c == nil || c.Hash == "" {
		return false
	}
	if c.Algorithm != "" && c.Algorithm != "argon2id" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(c.Salt)
	if err != nil {
		return false
	}
	expected, err := base64.StdEncoding.DecodeString(c.Hash)
	if err != nil {
		return false
	}
	// Use the parameters the hash was created with, not the current
	// constants, so tuning them later does not lock the operator out.
	actual := argon2.IDKey([]byte(password), salt,
		c.Time, c.Memory, c.Threads, uint32(len(expected)))

	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// NeedsRehash reports whether a verifier was made with weaker parameters than
// the current ones, so it can be upgraded on the next successful login.
func (c *Config) NeedsRehash() bool {
	if c == nil {
		return false
	}
	return c.Time < argonTime || c.Memory < argonMemory
}

// Load reads the authentication file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotInitialized
	}
	if err != nil {
		return nil, fmt.Errorf("auth: reading %s: %w", path, err)
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("auth: parsing %s: %w", path, err)
	}
	if config.Hash == "" || config.Version == "" {
		return nil, ErrNotInitialized
	}
	return &config, nil
}

// Save writes the authentication file atomically.
func (c *Config) Save(path string, gid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return err
	}

	// Write to a temporary file and rename, so an interrupted write cannot
	// leave a truncated verifier that would lock the operator out.
	temp, err := os.CreateTemp(filepath.Dir(path), ".auth-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if _, err := temp.Write(append(encoded, '\n')); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// The console never reads this file — it asks the daemon to verify — so
	// it stays root-only.
	if err := os.Chmod(tempName, 0o600); err != nil {
		return err
	}
	if gid > 0 {
		if err := os.Chown(tempName, 0, gid); err != nil {
			return err
		}
	}
	return os.Rename(tempName, path)
}

// GenerateInitialPassword produces a random password for first setup.
func GenerateInitialPassword() (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
