package vpscache

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const keyPath = "/api/browse/chunk-key"

const unknownKeyRefreshInterval = time.Minute

// ErrVerifierUnavailable distinguishes an origin/key transport failure from a
// capability that was parsed and rejected. The public client can safely bypass
// the cache for the former, but must not do so for forged authorization.
var ErrVerifierUnavailable = errors.New("capability verifier unavailable")

type originVerifier struct {
	mu                 sync.RWMutex
	refreshMu          sync.Mutex
	client             *http.Client
	keyURL             string
	keyID              string
	public             ed25519.PublicKey
	now                func() time.Time
	lastUnknownRefresh time.Time
}

func newOriginVerifier(client *http.Client, origin *url.URL) *originVerifier {
	keyURL := *origin
	keyURL.Path = keyPath
	keyURL.RawPath = ""
	keyURL.RawQuery = ""
	return &originVerifier{client: client, keyURL: keyURL.String(), now: time.Now}
}

func (v *originVerifier) Verify(token string, key Key) (CapabilityClaims, error) {
	unverified, err := ParseCapability(token)
	if err != nil {
		return CapabilityClaims{}, err
	}
	keyID, public := v.keySnapshot()
	if public == nil {
		if err := v.refresh(context.Background(), false, true); err != nil {
			return CapabilityClaims{}, fmt.Errorf("%w: %v", ErrVerifierUnavailable, err)
		}
		keyID, public = v.keySnapshot()
	}
	if unverified.KeyID != keyID {
		if err := v.refresh(context.Background(), true, false); err != nil {
			return CapabilityClaims{}, fmt.Errorf("%w: %v", ErrVerifierUnavailable, err)
		}
		keyID, public = v.keySnapshot()
	}
	now := v.now()
	if unverified.KeyID != keyID {
		return CapabilityClaims{}, errors.New("capability names an unknown key")
	}
	claims, err := VerifyCapability(token, public, now)
	if err != nil {
		return CapabilityClaims{}, err
	}
	if !claims.Public || claims.Digest != key.Digest || claims.Profile != key.Profile || key.Chunk >= claims.ChunkCount {
		return CapabilityClaims{}, errors.New("capability does not authorize this public chunk")
	}
	return claims, nil
}

func (v *originVerifier) Ready(ctx context.Context) error {
	return v.refresh(ctx, false, false)
}

func (v *originVerifier) keySnapshot() (string, ed25519.PublicKey) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.keyID, append(ed25519.PublicKey(nil), v.public...)
}

func (v *originVerifier) refresh(parent context.Context, throttleUnknown, skipIfLoaded bool) error {
	v.refreshMu.Lock()
	defer v.refreshMu.Unlock()
	if skipIfLoaded {
		_, public := v.keySnapshot()
		if public != nil {
			return nil
		}
	}

	if throttleUnknown {
		now := v.now()
		v.mu.Lock()
		if !v.lastUnknownRefresh.IsZero() && now.Sub(v.lastUnknownRefresh) < unknownKeyRefreshInterval {
			v.mu.Unlock()
			return nil
		}
		// Record before I/O so failed attacker-triggered refreshes are throttled.
		v.lastUnknownRefresh = now
		v.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, v.keyURL, nil)
	if err != nil {
		return err
	}
	response, err := v.client.Do(request)
	if err != nil {
		return fmt.Errorf("fetch chunk public key: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch chunk public key: status %d", response.StatusCode)
	}
	limited := io.LimitReader(response.Body, 4097)
	var payload struct {
		KeyID     string `json:"key_id"`
		PublicKey string `json:"public_key"`
	}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return errors.New("decode chunk public key")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("chunk public key response has trailing data")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(payload.PublicKey)
	if err != nil || len(decoded) != ed25519.PublicKeySize ||
		base64.RawURLEncoding.EncodeToString(decoded) != payload.PublicKey {
		return errors.New("chunk public key is malformed")
	}
	public := ed25519.PublicKey(decoded)
	if payload.KeyID == "" || !strings.EqualFold(payload.KeyID, PublicKeyID(public)) || payload.KeyID != strings.ToLower(payload.KeyID) {
		return errors.New("chunk public key id does not match key")
	}
	v.mu.Lock()
	v.keyID = payload.KeyID
	v.public = append(v.public[:0], public...)
	v.mu.Unlock()
	return nil
}
