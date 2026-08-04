package vpscache

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testClaims(now time.Time) CapabilityClaims {
	return CapabilityClaims{
		ObjectID: strings.Repeat("1", 32), Digest: strings.Repeat("a", 64),
		Size: 81, ChunkSize: 40, ChunkCount: 3, Profile: "br6-v1", Public: true,
		Issued: now.Add(-time.Minute).Unix(), Expires: now.Add(time.Hour).Unix(),
	}
}

func TestCapabilityTamperingExpiryAndKeyMismatch(t *testing.T) {
	now := time.Now()
	signer, err := NewCapabilitySigner("")
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.Sign(testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyCapability(token, signer.PublicKey(), now)
	if err != nil || !claims.Public || claims.ChunkCount != 3 {
		t.Fatalf("valid capability = %+v, %v", claims, err)
	}

	parts := strings.Split(token, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(parts[0])
	payload[len(payload)-1] ^= 1
	tampered := base64.RawURLEncoding.EncodeToString(payload) + "." + parts[1]
	if _, err := VerifyCapability(tampered, signer.PublicKey(), now); err == nil {
		t.Fatal("tampered capability was accepted")
	}
	other, _ := NewCapabilitySigner("")
	if _, err := VerifyCapability(token, other.PublicKey(), now); err == nil {
		t.Fatal("capability was accepted under a different key")
	}
	if _, err := VerifyCapability(token, signer.PublicKey(), now.Add(2*time.Hour)); err == nil {
		t.Fatal("expired capability was accepted")
	}
	for _, malformed := range []string{"", token + ".extra", parts[0] + "==." + parts[1], strings.Repeat("x", maxCapabilitySize+1)} {
		if _, err := ParseCapability(malformed); err == nil {
			t.Errorf("malformed capability %q was accepted", malformed)
		}
	}
}

func TestCapabilityBindsPublicAndChunkLayout(t *testing.T) {
	signer, _ := NewCapabilitySigner("")
	now := time.Now()
	claims := testClaims(now)
	claims.Public = false
	token, err := signer.Sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := VerifyCapability(token, signer.PublicKey(), now)
	if err != nil || got.Public {
		t.Fatalf("private claim changed during verification: %+v, %v", got, err)
	}
	claims.ChunkCount = 2
	if _, err := signer.Sign(claims); err == nil {
		t.Fatal("inconsistent chunk count was signed")
	}
}

func TestCapabilityLifetimeIsBounded(t *testing.T) {
	signer, _ := NewCapabilitySigner("")
	now := time.Now()
	claims := testClaims(now)
	claims.Issued = now.Unix()
	claims.Expires = now.Add(MaxCapabilityLifetime + time.Second).Unix()
	if _, err := signer.Sign(claims); err == nil {
		t.Fatal("capability longer than the shared maximum was signed")
	}

	claims.Expires = now.Add(MaxCapabilityLifetime).Unix()
	token, err := signer.Sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCapability(token, signer.PublicKey(), now); err != nil {
		t.Fatalf("maximum lifetime capability was rejected: %v", err)
	}
	if _, err := VerifyCapability(token, signer.PublicKey(), now.Add(MaxCapabilityLifetime+time.Second)); err == nil ||
		!strings.Contains(err.Error(), "issued too long ago") {
		t.Fatalf("old issuance result = %v", err)
	}
}

func TestCapabilitySignerLoadsDedicatedPKCS8Key(t *testing.T) {
	generated, _ := NewCapabilitySigner("")
	der, err := x509.MarshalPKCS8PrivateKey(generated.private)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "chunk-key.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, data, 0o640); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewCapabilitySigner(path)
	if err != nil || loaded.KeyID() != generated.KeyID() {
		t.Fatalf("loaded signer = %v, %v", loaded, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCapabilitySigner(path); err == nil {
		t.Fatal("world-readable signing key was accepted")
	}
}
