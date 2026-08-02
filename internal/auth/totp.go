package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP parameters, matching what every authenticator app expects by default.
const (
	totpPeriod = 30 * time.Second
	totpDigits = 6
	// totpSkew accepts the adjacent steps, tolerating modest clock drift
	// between the router and a phone. Wider windows meaningfully enlarge the
	// space an attacker can guess into.
	totpSkew = 1
)

// GenerateTOTPSecret produces a new base32 shared secret.
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, 20) // 160 bits, the RFC 4226 recommendation
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw), nil
}

// TOTPURI builds the otpauth:// URI an authenticator app scans.
func TOTPURI(secret, account, issuer string) string {
	values := url.Values{}
	values.Set("secret", secret)
	values.Set("issuer", issuer)
	values.Set("algorithm", "SHA1")
	values.Set("digits", fmt.Sprint(totpDigits))
	values.Set("period", fmt.Sprint(int(totpPeriod.Seconds())))

	label := url.PathEscape(issuer + ":" + account)
	return "otpauth://totp/" + label + "?" + values.Encode()
}

// VerifyTOTP checks a submitted code against the secret.
func VerifyTOTP(secret, code string, now time.Time) bool {
	secret = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil || len(key) == 0 {
		return false
	}

	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return false
	}

	counter := uint64(now.Unix()) / uint64(totpPeriod.Seconds())
	// Compare against every candidate rather than returning on the first
	// match, so the time taken does not reveal which step matched.
	var matched int
	for offset := -totpSkew; offset <= totpSkew; offset++ {
		candidate := generateTOTP(key, uint64(int64(counter)+int64(offset)))
		matched |= subtle.ConstantTimeCompare([]byte(candidate), []byte(code))
	}
	return matched == 1
}

// generateTOTP computes one HOTP value.
func generateTOTP(key []byte, counter uint64) string {
	var buffer [8]byte
	binary.BigEndian.PutUint64(buffer[:], counter)

	mac := hmac.New(sha1.New, key)
	mac.Write(buffer[:])
	sum := mac.Sum(nil)

	// Dynamic truncation, per RFC 4226.
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff

	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}
