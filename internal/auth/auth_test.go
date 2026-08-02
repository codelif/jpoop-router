package auth

import (
	"encoding/base32"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"golang.org/x/crypto/argon2"
)

func TestHashAndVerify(t *testing.T) {
	const password = "a-perfectly-fine-passphrase"
	cfg, err := Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}

	if !cfg.Verify(password) {
		t.Error("the correct password should verify")
	}
	if cfg.Verify(password + "x") {
		t.Error("a wrong password must not verify")
	}
	if cfg.Verify("") {
		t.Error("an empty password must not verify")
	}
	if cfg.Algorithm != "argon2id" {
		t.Errorf("algorithm = %q", cfg.Algorithm)
	}
	// The stored form must not contain the password in any recoverable way.
	if strings.Contains(cfg.Hash, password) || strings.Contains(cfg.Salt, password) {
		t.Error("the stored verifier leaks the password")
	}
}

func TestHashUsesAFreshSalt(t *testing.T) {
	first, _ := Hash("a-perfectly-fine-passphrase")
	second, _ := Hash("a-perfectly-fine-passphrase")

	// Identical passwords must not produce identical stored values, or a
	// leaked database reveals which accounts share a password.
	if first.Salt == second.Salt {
		t.Error("two hashes of the same password share a salt")
	}
	if first.Hash == second.Hash {
		t.Error("two hashes of the same password are identical")
	}
	// Each password change must invalidate outstanding sessions.
	if first.Version == second.Version {
		t.Error("version should change with every password write")
	}
}

func TestValidatePassword(t *testing.T) {
	tests := []struct {
		name     string
		password string
		wantErr  bool
	}{
		{"too short", "short", true},
		{"exactly minimum", strings.Repeat("a", MinPasswordLength), false},
		{"blank", strings.Repeat(" ", 20), true},
		{"absurdly long", strings.Repeat("a", 2000), true},
		// Composition rules block strong passphrases while permitting
		// "Password1!", so length is the only thing enforced.
		{"a long lowercase passphrase is fine", "correct horse battery staple", false},
		// Rune counting, not byte counting: this is 12 characters but far
		// more bytes.
		{"non-latin passphrase at minimum length", "पासवर्डपासवर्ड", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePassword(tt.password)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidatePassword(%q) error = %v, wantErr %v",
					tt.password, err, tt.wantErr)
			}
		})
	}
}

func TestVerifyUsesStoredParameters(t *testing.T) {
	cfg, _ := Hash("a-perfectly-fine-passphrase")

	// Build a verifier the way an older build with cheaper parameters would
	// have. Verification must use the parameters the hash was made with, or
	// tuning the constants later would lock the operator out of their router.
	const weakTime, weakMemory, weakThreads = 1, 8 * 1024, 1
	salt, err := base64.StdEncoding.DecodeString(cfg.Salt)
	if err != nil {
		t.Fatal(err)
	}
	weak := &Config{
		Algorithm: "argon2id",
		Salt:      cfg.Salt,
		Hash: base64.StdEncoding.EncodeToString(argon2.IDKey(
			[]byte("a-perfectly-fine-passphrase"), salt,
			weakTime, weakMemory, weakThreads, argonKeyLen)),
		Time:    weakTime,
		Memory:  weakMemory,
		Threads: weakThreads,
		Version: cfg.Version,
	}

	if !weak.Verify("a-perfectly-fine-passphrase") {
		t.Fatal("a verifier made with older parameters should still verify")
	}
	if weak.Verify("the-wrong-passphrase") {
		t.Error("an old verifier must still reject wrong passwords")
	}
	if !weak.NeedsRehash() {
		t.Error("a weaker verifier should be flagged for upgrade")
	}
	if cfg.NeedsRehash() {
		t.Error("a current verifier should not be flagged for upgrade")
	}
}

func TestVerifyRejectsUnknownAlgorithm(t *testing.T) {
	cfg, _ := Hash("a-perfectly-fine-passphrase")
	// A future migration must be detected rather than silently misread as a
	// wrong password.
	cfg.Algorithm = "scrypt"
	if cfg.Verify("a-perfectly-fine-passphrase") {
		t.Error("a verifier with an unrecognised algorithm must not verify")
	}
}

func TestSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")

	if _, err := Load(path); err != ErrNotInitialized {
		t.Errorf("loading a missing file = %v, want ErrNotInitialized", err)
	}

	cfg, _ := Hash("a-perfectly-fine-passphrase")
	if err := cfg.Save(path, 0); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The console never reads this file; it asks the daemon to verify.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode = %#o, want 0600", mode)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Verify("a-perfectly-fine-passphrase") {
		t.Error("the round-tripped verifier does not work")
	}
	if loaded.Version != cfg.Version {
		t.Error("version did not survive the round trip")
	}
}

func TestLoadRejectsIncompleteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	// A truncated write must read as "not configured" rather than as a
	// verifier that rejects every password, which would be indistinguishable
	// from a forgotten password.
	os.WriteFile(path, []byte(`{"algorithm":"argon2id"}`), 0o600)
	if _, err := Load(path); err != ErrNotInitialized {
		t.Errorf("error = %v, want ErrNotInitialized", err)
	}
}

func TestRateLimiterAllowsHonestMistakes(t *testing.T) {
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 5, GlobalBurst: 60})

	// An operator who mistypes a few times must not be inconvenienced.
	for range 4 {
		if delay := limiter.Delay("192.168.50.32"); delay != 0 {
			t.Fatalf("delay after a few mistakes = %v, want 0", delay)
		}
		limiter.RecordFailure("192.168.50.32")
	}
}

func TestRateLimiterDelaysRatherThanLocksOut(t *testing.T) {
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 5, GlobalBurst: 60})

	for range 40 {
		limiter.RecordFailure("203.0.113.9")
	}

	// This is the crucial property. The console is reached through a relay,
	// so every remote request shares one source address. Refusing further
	// attempts would let anyone on the internet lock the operator out of
	// their own router. Delay costs an attacker dearly and the operator
	// only seconds.
	delay := limiter.Delay("203.0.113.9")
	if delay == 0 {
		t.Error("sustained failures should attract a delay")
	}
	maximum := 10 * time.Second
	if delay > maximum {
		t.Errorf("delay = %v, want it capped at %v", delay, maximum)
	}
}

func TestRateLimiterGlobalBudgetCoversSharedSource(t *testing.T) {
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 100, GlobalBurst: 10})

	// Distinct sources, each well under the per-source allowance, but
	// together far past the global one — the distributed case, and also what
	// a relay looks like if source extraction ever changes.
	for i := range 30 {
		limiter.RecordFailure(string(rune('a'+i%26)) + "-source")
	}
	if delay := limiter.Delay("fresh-source"); delay == 0 {
		t.Error("the global budget should apply to a previously unseen source")
	}
}

func TestRateLimiterSuccessClearsSourceButNotGlobal(t *testing.T) {
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 3, GlobalBurst: 5})

	for range 10 {
		limiter.RecordFailure("192.168.50.32")
	}
	limiter.RecordSuccess("192.168.50.32")

	// One correct password does not retroactively make the previous nine
	// guesses legitimate, so global pressure persists.
	if _, global := limiter.Stats(); global == 0 {
		t.Error("a successful login should not clear the global failure record")
	}
}

func TestRateLimiterExpiresOldFailures(t *testing.T) {
	clock := time.Now()
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 3, GlobalBurst: 5})
	limiter.now = func() time.Time { return clock }

	for range 10 {
		limiter.RecordFailure("192.168.50.32")
	}
	if limiter.Delay("192.168.50.32") == 0 {
		t.Fatal("expected an immediate delay")
	}

	// Failures age out, so a delay does not persist forever after an attack
	// stops.
	clock = clock.Add(10 * time.Minute)
	if delay := limiter.Delay("192.168.50.32"); delay != 0 {
		t.Errorf("delay after the window elapsed = %v, want 0", delay)
	}
}

func TestRateLimiterBoundsMemory(t *testing.T) {
	limiter := NewLimiter(config.RateLimitConfig{PerSourceBurst: 5, GlobalBurst: 60})

	// A sustained attack from spoofed sources must not turn the failure log
	// into an unbounded allocation channel.
	for i := range 20000 {
		limiter.RecordFailure(string(rune(i%1000)) + "-src")
	}
	tracked, _ := limiter.Stats()
	if tracked > 8192 {
		t.Errorf("tracking %d sources; memory is unbounded", tracked)
	}
}

func TestTOTPRoundTrip(t *testing.T) {
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	code := generateTOTPForTest(t, secret, now)
	if !VerifyTOTP(secret, code, now) {
		t.Error("a freshly generated code should verify")
	}
	if VerifyTOTP(secret, "000000", now) && code != "000000" {
		t.Error("an arbitrary code should not verify")
	}
	if VerifyTOTP(secret, "12345", now) {
		t.Error("a code of the wrong length should not verify")
	}
}

func TestTOTPToleratesModestClockDrift(t *testing.T) {
	secret, _ := GenerateTOTPSecret()
	now := time.Now()
	code := generateTOTPForTest(t, secret, now)

	// A phone whose clock is a step out should still work.
	if !VerifyTOTP(secret, code, now.Add(totpPeriod)) {
		t.Error("a code one step old should still verify")
	}
	if !VerifyTOTP(secret, code, now.Add(-totpPeriod)) {
		t.Error("a code one step early should still verify")
	}
	// But the window must not be wide enough to meaningfully help an
	// attacker guessing.
	if VerifyTOTP(secret, code, now.Add(5*totpPeriod)) {
		t.Error("a long-expired code should not verify")
	}
}

func TestTOTPRejectsGarbageSecret(t *testing.T) {
	if VerifyTOTP("not-valid-base32!!!", "123456", time.Now()) {
		t.Error("an unparseable secret must not verify anything")
	}
	if VerifyTOTP("", "123456", time.Now()) {
		t.Error("an empty secret must not verify anything")
	}
}

func TestTOTPURIIsScannable(t *testing.T) {
	uri := TOTPURI("JBSWY3DPEHPK3PXP", "admin", "pi-router")
	for _, want := range []string{
		"otpauth://totp/", "secret=JBSWY3DPEHPK3PXP",
		"issuer=pi-router", "digits=6", "period=30",
	} {
		if !strings.Contains(uri, want) {
			t.Errorf("URI missing %q: %s", want, uri)
		}
	}
}

// generateTOTPForTest computes the code an authenticator app would show,
// exercising the same primitive the verifier uses.
func generateTOTPForTest(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return generateTOTP(key, uint64(now.Unix())/uint64(totpPeriod.Seconds()))
}
