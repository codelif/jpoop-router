package vpscache

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	CapabilityVersion = 1
	maxCapabilitySize = 1024
	// MaxCapabilityLifetime is shared by issuers and verifiers.
	MaxCapabilityLifetime = 8 * time.Hour
)

var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// CapabilityClaims are the signed identity and bounds of one file version.
type CapabilityClaims struct {
	Version    uint8
	KeyID      string
	ObjectID   string
	Digest     string
	Size       uint64
	ChunkSize  uint32
	ChunkCount uint64
	Profile    string
	Public     bool
	Issued     int64
	Expires    int64
}

// CapabilitySigner owns the router's current Ed25519 key.
type CapabilitySigner struct {
	private ed25519.PrivateKey
	public  ed25519.PublicKey
	keyID   string
}

// NewCapabilitySigner loads a PKCS#8 PEM key. An empty path generates a
// process-local key for development and tests.
func NewCapabilitySigner(path string) (*CapabilitySigner, error) {
	var private ed25519.PrivateKey
	if path == "" {
		_, generated, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("generate chunk signing key: %w", err)
		}
		private = generated
	} else {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat chunk signing key: %w", err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o007 != 0 {
			return nil, errors.New("chunk signing key must be a regular file not readable by other users")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read chunk signing key: %w", err)
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
			return nil, errors.New("chunk signing key must be one PKCS#8 PRIVATE KEY PEM block")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse chunk signing key: %w", err)
		}
		var ok bool
		private, ok = parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("chunk signing key is not Ed25519")
		}
	}
	public := private.Public().(ed25519.PublicKey)
	return &CapabilitySigner{private: private, public: public, keyID: PublicKeyID(public)}, nil
}

func (s *CapabilitySigner) KeyID() string { return s.keyID }

func (s *CapabilitySigner) PublicKey() ed25519.PublicKey {
	return append(ed25519.PublicKey(nil), s.public...)
}

func (s *CapabilitySigner) Sign(claims CapabilityClaims) (string, error) {
	claims.Version = CapabilityVersion
	claims.KeyID = s.keyID
	payload, err := encodeClaims(claims)
	if err != nil {
		return "", err
	}
	signature := ed25519.Sign(s.private, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(signature), nil
}

// PublicKeyID derives the identifier carried by capabilities and the key route.
func PublicKeyID(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:16])
}

// ParseCapability strictly decodes claims without trusting their signature.
// It is used only to select the pinned key before VerifyCapability is called.
func ParseCapability(token string) (CapabilityClaims, error) {
	claims, _, _, err := decodeCapability(token)
	return claims, err
}

// VerifyCapability validates the canonical token, key, signature, and time.
func VerifyCapability(token string, public ed25519.PublicKey, now time.Time) (CapabilityClaims, error) {
	claims, payload, signature, err := decodeCapability(token)
	if err != nil {
		return CapabilityClaims{}, err
	}
	if claims.KeyID != PublicKeyID(public) {
		return CapabilityClaims{}, errors.New("capability names a different key")
	}
	if !ed25519.Verify(public, payload, signature) {
		return CapabilityClaims{}, errors.New("invalid capability signature")
	}
	unix := now.Unix()
	if claims.Issued > unix+300 {
		return CapabilityClaims{}, errors.New("capability was issued in the future")
	}
	if claims.Issued < unix-int64(MaxCapabilityLifetime/time.Second) {
		return CapabilityClaims{}, errors.New("capability was issued too long ago")
	}
	if claims.Expires <= unix {
		return CapabilityClaims{}, errors.New("capability has expired")
	}
	return claims, nil
}

func decodeCapability(token string) (CapabilityClaims, []byte, []byte, error) {
	if token == "" || len(token) > maxCapabilitySize || strings.Count(token, ".") != 1 {
		return CapabilityClaims{}, nil, nil, errors.New("malformed capability")
	}
	encodedPayload, encodedSignature, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil || base64.RawURLEncoding.EncodeToString(payload) != encodedPayload {
		return CapabilityClaims{}, nil, nil, errors.New("malformed capability payload")
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil || len(signature) != ed25519.SignatureSize ||
		base64.RawURLEncoding.EncodeToString(signature) != encodedSignature {
		return CapabilityClaims{}, nil, nil, errors.New("malformed capability signature")
	}
	claims, err := decodeClaims(payload)
	if err != nil {
		return CapabilityClaims{}, nil, nil, err
	}
	canonical, _ := encodeClaims(claims)
	if !bytes.Equal(canonical, payload) {
		return CapabilityClaims{}, nil, nil, errors.New("non-canonical capability")
	}
	return claims, payload, signature, nil
}

func encodeClaims(claims CapabilityClaims) ([]byte, error) {
	if err := validateClaims(claims); err != nil {
		return nil, err
	}
	var payload bytes.Buffer
	payload.WriteString("PCHK")
	payload.WriteByte(claims.Version)
	writeString := func(value string) {
		payload.WriteByte(byte(len(value)))
		payload.WriteString(value)
	}
	writeString(claims.KeyID)
	writeString(claims.ObjectID)
	digest, _ := hex.DecodeString(claims.Digest)
	payload.Write(digest)
	_ = binary.Write(&payload, binary.BigEndian, claims.Size)
	_ = binary.Write(&payload, binary.BigEndian, claims.ChunkSize)
	_ = binary.Write(&payload, binary.BigEndian, claims.ChunkCount)
	writeString(claims.Profile)
	if claims.Public {
		payload.WriteByte(1)
	} else {
		payload.WriteByte(0)
	}
	_ = binary.Write(&payload, binary.BigEndian, claims.Issued)
	_ = binary.Write(&payload, binary.BigEndian, claims.Expires)
	return payload.Bytes(), nil
}

func decodeClaims(payload []byte) (CapabilityClaims, error) {
	reader := bytes.NewReader(payload)
	magic := make([]byte, 4)
	if _, err := reader.Read(magic); err != nil || string(magic) != "PCHK" {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	version, err := reader.ReadByte()
	if err != nil {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	readString := func() (string, error) {
		length, err := reader.ReadByte()
		if err != nil || length == 0 {
			return "", errors.New("malformed capability claims")
		}
		value := make([]byte, int(length))
		if _, err := reader.Read(value); err != nil {
			return "", errors.New("malformed capability claims")
		}
		return string(value), nil
	}
	keyID, err := readString()
	if err != nil {
		return CapabilityClaims{}, err
	}
	objectID, err := readString()
	if err != nil {
		return CapabilityClaims{}, err
	}
	digest := make([]byte, sha256.Size)
	if _, err := reader.Read(digest); err != nil {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	claims := CapabilityClaims{Version: version, KeyID: keyID, ObjectID: objectID,
		Digest: hex.EncodeToString(digest)}
	if binary.Read(reader, binary.BigEndian, &claims.Size) != nil ||
		binary.Read(reader, binary.BigEndian, &claims.ChunkSize) != nil ||
		binary.Read(reader, binary.BigEndian, &claims.ChunkCount) != nil {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	claims.Profile, err = readString()
	if err != nil {
		return CapabilityClaims{}, err
	}
	public, err := reader.ReadByte()
	if err != nil || public > 1 {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	claims.Public = public == 1
	if binary.Read(reader, binary.BigEndian, &claims.Issued) != nil ||
		binary.Read(reader, binary.BigEndian, &claims.Expires) != nil || reader.Len() != 0 {
		return CapabilityClaims{}, errors.New("malformed capability claims")
	}
	if err := validateClaims(claims); err != nil {
		return CapabilityClaims{}, err
	}
	return claims, nil
}

func validateClaims(claims CapabilityClaims) error {
	maxLifetime := int64(MaxCapabilityLifetime / time.Second)
	if claims.Version != CapabilityVersion || len(claims.KeyID) != 32 ||
		!objectIDPattern.MatchString(claims.ObjectID) || !profilePattern.MatchString(claims.Profile) ||
		claims.ChunkSize == 0 || claims.Expires <= claims.Issued ||
		claims.Issued > math.MaxInt64-maxLifetime || claims.Expires > claims.Issued+maxLifetime {
		return errors.New("invalid capability claims")
	}
	if decoded, err := hex.DecodeString(claims.KeyID); err != nil || len(decoded) != 16 {
		return errors.New("invalid capability key id")
	}
	if decoded, err := hex.DecodeString(claims.Digest); err != nil || len(decoded) != sha256.Size ||
		strings.ToLower(claims.Digest) != claims.Digest {
		return errors.New("invalid capability digest")
	}
	want := claims.Size / uint64(claims.ChunkSize)
	if claims.Size%uint64(claims.ChunkSize) != 0 {
		want++
	}
	if claims.ChunkCount != want {
		return errors.New("invalid capability chunk count")
	}
	return nil
}
