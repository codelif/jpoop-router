package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/chacha20poly1305"
)

// KeySize is the length of the database encryption key in bytes.
const KeySize = chacha20poly1305.KeySize

// ErrNoKey is returned when a sealed value must be opened but no key is loaded.
var ErrNoKey = errors.New("store: no encryption key is loaded")

// Sealer encrypts captive portal passwords at rest.
//
// Replaying a password to a captive portal requires the plaintext, so a one-way
// hash is not an option. Encrypting the column instead means the database file
// alone is not enough: the nightly backups under /var/backups, which get copied
// to other machines far more casually than the live database, carry ciphertext.
// The key stays in /etc at mode 0600 and is never backed up alongside the data.
type Sealer struct {
	aead interface {
		Seal(dst, nonce, plaintext, additionalData []byte) []byte
		Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
		NonceSize() int
	}
}

// NewSealer builds a Sealer from a 32-byte key.
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("store: key must be %d bytes, got %d", KeySize, len(key))
	}
	// XChaCha20-Poly1305's 24-byte nonce is large enough that random nonces
	// have a negligible collision probability, so we need no counter state.
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return &Sealer{aead: aead}, nil
}

// LoadOrCreateKey reads the key at path, generating one if it does not exist.
// It refuses to use a key that is readable by anyone but its owner.
func LoadOrCreateKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	switch {
	case err == nil:
		info, statErr := os.Stat(path)
		if statErr != nil {
			return nil, statErr
		}
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			return nil, fmt.Errorf(
				"store: key %s has permissions %#o, want 0600", path, mode)
		}
		if len(key) != KeySize {
			return nil, fmt.Errorf(
				"store: key %s is %d bytes, want %d", path, len(key), KeySize)
		}
		return key, nil

	case errors.Is(err, os.ErrNotExist):
		key = make([]byte, KeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("store: generating key: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, err
		}
		// Write through a temporary file so a crash cannot leave a truncated
		// key behind, which would silently orphan every stored password.
		temp := path + ".new"
		if err := os.WriteFile(temp, key, 0o600); err != nil {
			return nil, fmt.Errorf("store: writing key: %w", err)
		}
		if err := os.Rename(temp, path); err != nil {
			os.Remove(temp)
			return nil, fmt.Errorf("store: installing key: %w", err)
		}
		return key, nil

	default:
		return nil, fmt.Errorf("store: reading key %s: %w", path, err)
	}
}

// Seal encrypts plaintext, binding it to context so a ciphertext cannot be
// moved between rows. Passing the username as context means swapping two
// credentials' sealed passwords in the database produces a decryption failure
// rather than a silent identity mix-up.
func (s *Sealer) Seal(plaintext, context string) ([]byte, error) {
	if s == nil {
		return nil, ErrNoKey
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("store: nonce: %w", err)
	}
	return s.aead.Seal(nonce, nonce, []byte(plaintext), []byte(context)), nil
}

// Open decrypts a value sealed with the same context.
func (s *Sealer) Open(sealed []byte, context string) (string, error) {
	if s == nil {
		return "", ErrNoKey
	}
	nonceSize := s.aead.NonceSize()
	if len(sealed) < nonceSize {
		return "", errors.New("store: sealed value is truncated")
	}
	plaintext, err := s.aead.Open(nil, sealed[:nonceSize], sealed[nonceSize:], []byte(context))
	if err != nil {
		// Deliberately vague: the caller logs this, and distinguishing "wrong
		// key" from "tampered ciphertext" tells an attacker which they achieved.
		return "", errors.New("store: sealed value could not be decrypted")
	}
	return string(plaintext), nil
}
