package store

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	store, err := Open(Options{
		Path: filepath.Join(t.TempDir(), "router.db"),
		Key:  key,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store, t.Context()
}

func addCredential(t *testing.T, s *Store, ctx context.Context, username, password string) int64 {
	t.Helper()
	id, err := s.SaveCredential(ctx, SaveCredentialRequest{
		Username: username, Password: password, Enabled: true,
	}, "test")
	if err != nil {
		t.Fatalf("SaveCredential(%s): %v", username, err)
	}
	return id
}

func TestMigrationsAreIdempotent(t *testing.T) {
	key := make([]byte, KeySize)
	rand.Read(key)
	path := filepath.Join(t.TempDir(), "router.db")

	for range 3 {
		store, err := Open(Options{Path: path, Key: key})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		version, err := store.SchemaVersion(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if version != len(migrations) {
			t.Errorf("schema version = %d, want %d", version, len(migrations))
		}
		store.Close()
	}
}

func TestPasswordsAreEncryptedAtRest(t *testing.T) {
	store, ctx := newTestStore(t)
	const password = "unmistakable-portal-password"
	addCredential(t, store, ctx, "2401030232", password)

	// The nightly backups under /var/backups are copied around far more
	// casually than the live database. Ciphertext in the column is what makes
	// that acceptable.
	var sealed []byte
	err := store.DB().QueryRowContext(ctx,
		`SELECT secret FROM credentials WHERE username = ?`, "2401030232").Scan(&sealed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), password) {
		t.Fatal("password is stored in plaintext")
	}

	order, err := store.LoginOrder(ctx)
	if err != nil {
		t.Fatalf("LoginOrder: %v", err)
	}
	if len(order) != 1 || order[0].Password != password {
		t.Fatalf("round trip failed: %+v", order)
	}
}

func TestSealedValueIsBoundToItsRow(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "alice", "alice-password")
	addCredential(t, store, ctx, "bob", "bob-password")

	// Swapping two sealed passwords must fail loudly rather than silently
	// authenticating as the wrong account.
	var aliceSecret []byte
	if err := store.DB().QueryRowContext(ctx,
		`SELECT secret FROM credentials WHERE username = 'alice'`).Scan(&aliceSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE credentials SET secret = ? WHERE username = 'bob'`, aliceSecret); err != nil {
		t.Fatal(err)
	}

	if _, err := store.LoginOrder(ctx); err == nil {
		t.Fatal("expected a decryption failure for a relocated ciphertext")
	}
}

func TestUsernamesAreImmutable(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "original", "password-value")

	_, err := store.SaveCredential(ctx, SaveCredentialRequest{
		ID: id, Username: "renamed", Enabled: true,
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("error = %v, want a complaint about immutability", err)
	}
}

func TestLastEnabledCredentialCannotBeDisabled(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "only", "password-value")

	// Disabling the last one would strand the router with no way to
	// re-authenticate once the portal session lapses.
	err := store.SetCredentialEnabled(ctx, id, false, "test")
	if err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Fatalf("error = %v, want a last-credential complaint", err)
	}

	second := addCredential(t, store, ctx, "second", "password-value")
	if err := store.SetCredentialEnabled(ctx, id, false, "test"); err != nil {
		t.Fatalf("disabling with a spare available: %v", err)
	}
	if err := store.SetCredentialEnabled(ctx, second, false, "test"); err == nil {
		t.Fatal("expected the now-last credential to be protected")
	}
}

func TestActiveCredentialCannotBeArchived(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "active", "password-value")
	addCredential(t, store, ctx, "spare", "password-value")

	if _, err := store.RecordSuccess(ctx, id); err != nil {
		t.Fatal(err)
	}
	err := store.ArchiveCredential(ctx, id, "test")
	if err == nil || !strings.Contains(err.Error(), "current portal session") {
		t.Fatalf("error = %v, want an active-session complaint", err)
	}
}

func TestLoginOrderStartsAtPreferred(t *testing.T) {
	store, ctx := newTestStore(t)
	first := addCredential(t, store, ctx, "first", "password-value")
	second := addCredential(t, store, ctx, "second", "password-value")
	third := addCredential(t, store, ctx, "third", "password-value")

	order, err := store.LoginOrder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if order[0].ID != first {
		t.Errorf("without a preference the order should start at the top, got %d", order[0].ID)
	}

	// Portals commonly bind a session to one account; restarting the sweep
	// from the top every time would keep re-authenticating as someone else.
	if err := store.PreferCredential(ctx, second, "test"); err != nil {
		t.Fatal(err)
	}
	order, err = store.LoginOrder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{second, third, first}
	for i, id := range want {
		if order[i].ID != id {
			t.Errorf("order[%d] = %d, want %d", i, order[i].ID, id)
		}
	}
}

func TestRecordSuccessReportsSwitching(t *testing.T) {
	store, ctx := newTestStore(t)
	first := addCredential(t, store, ctx, "first", "password-value")
	second := addCredential(t, store, ctx, "second", "password-value")

	switched, err := store.RecordSuccess(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if !switched {
		t.Error("the first success should count as a switch")
	}
	if switched, _ = store.RecordSuccess(ctx, first); switched {
		t.Error("re-authenticating as the same account is not a switch")
	}
	if switched, _ = store.RecordSuccess(ctx, second); !switched {
		t.Error("moving to another account is a switch")
	}
}

func TestChangingPasswordClearsCooldown(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "user", "old-password")

	if err := store.RecordFailure(ctx, id, StatusRejected, "invalid credentials"); err != nil {
		t.Fatal(err)
	}
	// The portal's verdict was about the old password; holding the account in
	// a five-minute penalty after it is corrected would be nonsense.
	if _, err := store.SaveCredential(ctx, SaveCredentialRequest{
		ID: id, Username: "user", Password: "new-password", Enabled: true,
	}, "test"); err != nil {
		t.Fatal(err)
	}

	cred, err := store.Credential(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cred.LastStatus != StatusUnknown {
		t.Errorf("status = %q, want %q", cred.LastStatus, StatusUnknown)
	}
	if remaining := Cooldown(cred, time.Now(), testPolicy); remaining != 0 {
		t.Errorf("cooldown = %v, want 0", remaining)
	}
}

// testPolicy is the shipped default: a long wait for the two verdicts a human
// has to clear, and a very short one for everything that clears itself.
var testPolicy = RetryPolicy{Account: 5 * time.Minute, Transient: 5 * time.Second}

func TestCooldownDependsOnFailureKind(t *testing.T) {
	now := time.Now()
	recent := now.Add(-time.Second).Unix()

	tests := []struct {
		status string
		want   bool // whether a cooldown should still be pending
	}{
		{StatusRejected, true},
		{StatusAccountLocked, true},
		{StatusQuotaExceeded, true},
		{StatusTimeExpired, true},
		{StatusNetworkError, true},
		{StatusSessionLimit, true},
		{StatusPortalError, true},
		{StatusWorking, false},
		{StatusUnknown, false},
	}
	for _, tt := range tests {
		cred := Credential{LastStatus: tt.status, LastFailureAt: recent}
		got := Cooldown(cred, now, testPolicy) > 0
		if got != tt.want {
			t.Errorf("%s: pending = %v, want %v", tt.status, got, tt.want)
		}
	}

	// The whole point of the short penalty: a login limit ends when the other
	// device signs out, so ten seconds later the account is worth trying again.
	// Under the old policy this was still a minute from being retried.
	limited := Credential{
		LastStatus:    StatusSessionLimit,
		LastFailureAt: now.Add(-10 * time.Second).Unix(),
	}
	if remaining := Cooldown(limited, now, testPolicy); remaining != 0 {
		t.Errorf("a 10s-old login limit should have cleared a 5s cooldown, got %v", remaining)
	}

	// A wrong password does not, because retrying it fast is what trips
	// lockout upstream.
	wrong := Credential{
		LastStatus:    StatusRejected,
		LastFailureAt: now.Add(-10 * time.Second).Unix(),
	}
	if remaining := Cooldown(wrong, now, testPolicy); remaining <= 0 {
		t.Error("a 10s-old rejection should still be waiting out the 5m penalty")
	}
}

func TestSpentQuotaWaitsUntilMidnight(t *testing.T) {
	// Mid-afternoon, so "until midnight" is unambiguously more than any
	// penalty in the policy and unambiguously less than a day.
	now := time.Date(2026, 8, 15, 14, 30, 0, 0, time.Local)

	for _, status := range []string{StatusQuotaExceeded, StatusTimeExpired} {
		cred := Credential{
			LastStatus:    status,
			LastFailureAt: now.Add(-time.Minute).Unix(),
		}
		remaining := Cooldown(cred, now, testPolicy)
		if want := 9*time.Hour + 30*time.Minute; remaining != want {
			t.Errorf("%s: cooldown = %v, want %v", status, remaining, want)
		}
	}

	// Yesterday's exhaustion says nothing about today's allowance: the
	// portal's own quota has reset in between. Without this the account would
	// be parked until tonight's midnight over a failure that is already stale.
	stale := Credential{
		LastStatus:    StatusQuotaExceeded,
		LastFailureAt: now.AddDate(0, 0, -1).Unix(),
	}
	if remaining := Cooldown(stale, now, testPolicy); remaining != 0 {
		t.Errorf("yesterday's exhaustion = %v, want 0", remaining)
	}
}

func TestSampleWANAttributesTrafficToActiveCredential(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "user", "password-value")
	if _, err := store.RecordSuccess(ctx, id); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	// The first sample only establishes a baseline; there is nothing to
	// attribute yet.
	first, err := store.SampleWAN(ctx, Counters{Rx: 1000, Tx: 500, BootID: "boot-a", At: start})
	if err != nil {
		t.Fatal(err)
	}
	if first.Rx != 0 || first.Tx != 0 {
		t.Errorf("baseline sample = %+v, want zero deltas", first)
	}

	second, err := store.SampleWAN(ctx, Counters{
		Rx: 9000, Tx: 4500, BootID: "boot-a", At: start.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Rx != 8000 || second.Tx != 4000 {
		t.Errorf("delta = %+v, want rx 8000 tx 4000", second)
	}
	if second.RxBps != 8000*8/10 {
		t.Errorf("rx bps = %d, want %d", second.RxBps, 8000*8/10)
	}

	creds, err := store.Credentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if creds[0].TodayRx != 8000 || creds[0].TodayTx != 4000 {
		t.Errorf("attributed usage = %d/%d, want 8000/4000", creds[0].TodayRx, creds[0].TodayTx)
	}
}

func TestSampleWANIgnoresCounterResets(t *testing.T) {
	store, ctx := newTestStore(t)
	id := addCredential(t, store, ctx, "user", "password-value")
	store.RecordSuccess(ctx, id)

	start := time.Now()
	store.SampleWAN(ctx, Counters{Rx: 5_000_000, Tx: 2_000_000, BootID: "boot-a", At: start})

	// After a reboot the kernel's counters restart at zero. Subtracting the
	// pre-reboot reading would produce a huge negative, and treating the new
	// reading as a delta would invent gigabytes of traffic.
	afterReboot, err := store.SampleWAN(ctx, Counters{
		Rx: 1000, Tx: 500, BootID: "boot-b", At: start.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterReboot.Rx != 0 || afterReboot.Tx != 0 {
		t.Errorf("delta across a reboot = %+v, want zero", afterReboot)
	}
	if !afterReboot.Rebooted {
		t.Error("the sample should be flagged as spanning a reboot")
	}

	// A counter that moves backwards within one boot is equally untrustworthy.
	backwards, err := store.SampleWAN(ctx, Counters{
		Rx: 10, Tx: 5, BootID: "boot-b", At: start.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if backwards.Rx != 0 || backwards.Tx != 0 {
		t.Errorf("delta for a backwards counter = %+v, want zero", backwards)
	}
}

func TestTransitionOnlyLogsEdges(t *testing.T) {
	store, ctx := newTestStore(t)

	// The health loop evaluates the same conditions every few seconds. If
	// every evaluation logged, the moments that matter would be buried.
	if changed, _ := store.Transition(ctx, "tunnel", "healthy", LevelInfo, "vpn", "up"); changed {
		t.Error("the first observation is not a transition")
	}
	for range 5 {
		if changed, _ := store.Transition(ctx, "tunnel", "healthy", LevelInfo, "vpn", "up"); changed {
			t.Error("an unchanged value is not a transition")
		}
	}
	changed, err := store.Transition(ctx, "tunnel", "failed", LevelError, "vpn", "down")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("a changed value is a transition")
	}

	events, err := store.Events(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var vpnEvents int
	for _, event := range events {
		if event.Component == "vpn" {
			vpnEvents++
		}
	}
	if vpnEvents != 1 {
		t.Errorf("logged %d vpn events, want exactly 1", vpnEvents)
	}
}

func TestCleanCollapsesAndTruncates(t *testing.T) {
	if got := Clean("  a\n\tb   c  ", 100); got != "a b c" {
		t.Errorf("Clean = %q, want %q", got, "a b c")
	}
	if got := Clean(strings.Repeat("x", 500), 10); len(got) != 10 {
		t.Errorf("Clean length = %d, want 10", len(got))
	}
	// Truncation must not split a multi-byte rune and emit invalid UTF-8 into
	// the log or the JSON API.
	if got := Clean(strings.Repeat("é", 50), 11); !isValidUTF8(got) {
		t.Errorf("Clean produced invalid UTF-8: %q", got)
	}
}

func isValidUTF8(value string) bool {
	for _, r := range value {
		if r == '�' {
			return false
		}
	}
	return true
}

func TestSessionLifecycle(t *testing.T) {
	store, ctx := newTestStore(t)

	token, session, err := store.CreateSession(ctx, time.Hour, "192.168.50.32", "curl/8")
	if err != nil {
		t.Fatal(err)
	}

	// The database holds only a hash, so a stolen backup cannot be replayed
	// as a live session.
	if strings.Contains(session.ID, token) {
		t.Fatal("the raw token is recoverable from the stored session")
	}

	found, err := store.LookupSession(ctx, token, time.Hour)
	if err != nil {
		t.Fatalf("LookupSession: %v", err)
	}
	if !found.CheckCSRF(session.CSRFToken) {
		t.Error("the session's own CSRF token should validate")
	}
	if found.CheckCSRF("wrong-token") {
		t.Error("a foreign CSRF token must not validate")
	}

	if err := store.RevokeSessionToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LookupSession(ctx, token, time.Hour); err != ErrSessionInvalid {
		t.Errorf("error after revocation = %v, want ErrSessionInvalid", err)
	}
}

func TestSessionExpiryAndIdleTimeout(t *testing.T) {
	clock := time.Now()
	key := make([]byte, KeySize)
	rand.Read(key)
	store, err := Open(Options{
		Path: filepath.Join(t.TempDir(), "router.db"),
		Key:  key,
		Now:  func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	token, _, err := store.CreateSession(ctx, time.Hour, "src", "agent")
	if err != nil {
		t.Fatal(err)
	}

	// An abandoned tab on a shared machine should stop being a way in well
	// before the absolute lifetime runs out.
	clock = clock.Add(20 * time.Minute)
	if _, err := store.LookupSession(ctx, token, 10*time.Minute); err != ErrSessionInvalid {
		t.Errorf("idle session error = %v, want ErrSessionInvalid", err)
	}

	token, _, _ = store.CreateSession(ctx, time.Hour, "src", "agent")
	clock = clock.Add(2 * time.Hour)
	if _, err := store.LookupSession(ctx, token, time.Hour); err != ErrSessionInvalid {
		t.Errorf("expired session error = %v, want ErrSessionInvalid", err)
	}
}

func TestRevokeAllSessions(t *testing.T) {
	store, ctx := newTestStore(t)
	tokens := make([]string, 3)
	for i := range tokens {
		token, _, err := store.CreateSession(ctx, time.Hour, "src", "agent")
		if err != nil {
			t.Fatal(err)
		}
		tokens[i] = token
	}

	// Changing the password must invalidate everything already signed in,
	// otherwise a stolen session outlives the credential rotation meant to
	// stop it.
	count, err := store.RevokeAllSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Errorf("revoked %d sessions, want 3", count)
	}
	for _, token := range tokens {
		if _, err := store.LookupSession(ctx, token, time.Hour); err != ErrSessionInvalid {
			t.Errorf("session survived a global revoke")
		}
	}
}

func TestClientAccounting(t *testing.T) {
	store, ctx := newTestStore(t)

	err := store.ObserveLeases(ctx, []Lease{
		{MAC: "B8:F7:75:34:33:0C", IP: "192.168.50.179", Hostname: "codelif"},
		{MAC: "3a:60:21:a9:7e:f2", IP: "192.168.50.69", Hostname: "Pixel-7a"},
	})
	if err != nil {
		t.Fatal(err)
	}

	err = store.AddClientUsage(ctx, []ClientDelta{
		{MAC: "b8:f7:75:34:33:0c", Rx: 5000, Tx: 1000},
		// A device can pass traffic before its lease entry is flushed; that
		// must not lose the accounting.
		{MAC: "ee:30:ae:a8:4c:45", Rx: 700, Tx: 200},
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	clients, err := store.Clients(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 3 {
		t.Fatalf("got %d clients, want 3", len(clients))
	}
	// Busiest first.
	if clients[0].MAC != "b8:f7:75:34:33:0c" || clients[0].TodayRx != 5000 {
		t.Errorf("top client = %+v", clients[0])
	}
	if clients[0].Hostname != "codelif" {
		t.Errorf("hostname = %q, want codelif", clients[0].Hostname)
	}
}

func TestNormalizeMACRejectsGarbage(t *testing.T) {
	// The same device must not appear twice under different spellings.
	if got := NormalizeMAC("B8:F7:75:34:33:0C"); got != "b8:f7:75:34:33:0c" {
		t.Errorf("NormalizeMAC = %q", got)
	}
	if got := NormalizeMAC("not-a-mac"); got != "" {
		t.Errorf("NormalizeMAC(garbage) = %q, want empty", got)
	}
}

func TestPruning(t *testing.T) {
	clock := time.Now()
	key := make([]byte, KeySize)
	rand.Read(key)
	store, err := Open(Options{
		Path: filepath.Join(t.TempDir(), "router.db"),
		Key:  key,
		Now:  func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	for range 5 {
		if err := store.AddEvent(ctx, LevelInfo, "test", "old event", 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	clock = clock.Add(100 * 24 * time.Hour)
	if err := store.AddEvent(ctx, LevelInfo, "test", "new event", 0, ""); err != nil {
		t.Fatal(err)
	}

	removed, err := store.PruneEvents(ctx, 90)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 5 {
		t.Errorf("pruned %d events, want 5", removed)
	}
	events, _ := store.Events(ctx, 10)
	if len(events) != 1 || events[0].Message != "new event" {
		t.Errorf("remaining events = %+v", events)
	}
}

func TestMoveCredential(t *testing.T) {
	store, ctx := newTestStore(t)
	first := addCredential(t, store, ctx, "first", "password-value")
	second := addCredential(t, store, ctx, "second", "password-value")

	if err := store.MoveCredential(ctx, second, true); err != nil {
		t.Fatal(err)
	}
	creds, _ := store.Credentials(ctx)
	if creds[0].ID != second || creds[1].ID != first {
		t.Errorf("order after move up = %d, %d", creds[0].ID, creds[1].ID)
	}

	// Moving past the end is a no-op, not an error: the console sends the
	// same request regardless of position.
	if err := store.MoveCredential(ctx, second, true); err != nil {
		t.Errorf("moving past the top should be a no-op, got %v", err)
	}
}

func TestReorderCredentials(t *testing.T) {
	store, ctx := newTestStore(t)
	first := addCredential(t, store, ctx, "first", "password-value")
	second := addCredential(t, store, ctx, "second", "password-value")
	third := addCredential(t, store, ctx, "third", "password-value")

	if err := store.ReorderCredentials(ctx, []int64{third, first, second}, "test"); err != nil {
		t.Fatal(err)
	}
	creds, _ := store.Credentials(ctx)
	for index, want := range []int64{third, first, second} {
		if creds[index].ID != want {
			t.Fatalf("position %d = %d, want %d", index, creds[index].ID, want)
		}
	}
	// Positions must come out contiguous, or the next drag renumbers around
	// gaps left by the last one.
	for index, cred := range creds {
		if cred.Position != index+1 {
			t.Errorf("%s position = %d, want %d", cred.Username, cred.Position, index+1)
		}
	}
}

func TestReorderCredentialsRejectsAStaleOrder(t *testing.T) {
	store, ctx := newTestStore(t)
	first := addCredential(t, store, ctx, "first", "password-value")
	second := addCredential(t, store, ctx, "second", "password-value")

	// A page that has not seen a credential added or archived elsewhere would
	// otherwise silently drop it to the end of the rotation.
	for _, order := range [][]int64{
		{first},
		{first, second, second},
		{first, second, 9999},
	} {
		if err := store.ReorderCredentials(ctx, order, "test"); err == nil {
			t.Errorf("order %v should have been rejected", order)
		}
	}
}

func TestRestoreCredential(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "keep", "password-value")
	retired := addCredential(t, store, ctx, "retired", "password-value")

	if err := store.ArchiveCredential(ctx, retired, "test"); err != nil {
		t.Fatal(err)
	}
	archived, err := store.ArchivedCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(archived) != 1 || archived[0].ID != retired {
		t.Fatalf("archived = %v, want just the retired one", archived)
	}

	if err := store.RestoreCredential(ctx, retired, "test"); err != nil {
		t.Fatal(err)
	}
	creds, _ := store.Credentials(ctx)
	if len(creds) != 2 {
		t.Fatalf("rotation has %d credentials, want 2", len(creds))
	}
	// It left the rotation for a reason: it comes back last and switched off,
	// rather than silently taking the session at its old position.
	restored := creds[len(creds)-1]
	if restored.ID != retired {
		t.Errorf("restored credential is at position %d, want last", restored.Position)
	}
	if restored.Enabled {
		t.Error("a restored credential should come back disabled")
	}

	if err := store.RestoreCredential(ctx, retired, "test"); err == nil {
		t.Error("restoring a credential already in the rotation should fail")
	}
}

func TestTouchActiveLeavesADisabledCredentialAlone(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "other", "password-value")
	id := addCredential(t, store, ctx, "holder", "password-value")

	if _, err := store.RecordSuccess(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredentialEnabled(ctx, id, false, "test"); err != nil {
		t.Fatal(err)
	}
	// Between the operator switching an account off and the session actually
	// being released upstream, the next probe must not re-mark it "working".
	if err := store.SetCredentialEnabled(ctx, id, false, "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(ctx, id, StatusRejected, "wrong"); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchActive(ctx); err != nil {
		t.Fatal(err)
	}
	credential, err := store.Credential(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if credential.LastStatus == StatusWorking {
		t.Error("a disabled credential must not be refreshed to working")
	}
}

func TestDuplicateUsernameRejected(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "user", "password-value")

	_, err := store.SaveCredential(ctx, SaveCredentialRequest{
		Username: "user", Password: "other-password", Enabled: true,
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want a duplicate complaint", err)
	}
}

func TestOutagesOpenOnceAndCloseOnce(t *testing.T) {
	database, ctx := newTestStore(t)

	database.OpenOutage(ctx, "uplink", "no route", 1000)
	// a second report of the same outage must not start a second one
	database.OpenOutage(ctx, "uplink", "still no route", 2000)
	database.OpenOutage(ctx, "tunnel", "probe failed", 1500)
	database.CloseOutage(ctx, "uplink", 5000)

	outages, err := database.Outages(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(outages) != 2 {
		t.Fatalf("outages = %+v, want two", outages)
	}
	if outages[0].Kind != "uplink" || outages[0].StartedAt != 1000 || outages[0].EndedAt != 5000 {
		t.Errorf("uplink outage = %+v", outages[0])
	}
	if outages[1].EndedAt != 0 {
		t.Errorf("tunnel outage closed by an uplink recovery: %+v", outages[1])
	}

	// a restart closes whatever was left open
	database.CloseOutage(ctx, "", 9000)
	outages, _ = database.Outages(ctx, 0, 0)
	if outages[1].EndedAt != 9000 {
		t.Errorf("tunnel outage after restart = %+v", outages[1])
	}
}

func TestClientRates(t *testing.T) {
	store, ctx := newTestStore(t)

	if err := store.ObserveLeases(ctx, []Lease{
		{MAC: "aa:bb:cc:dd:ee:01", IP: "192.168.50.10", Hostname: "laptop"},
		{MAC: "aa:bb:cc:dd:ee:02", IP: "192.168.50.11", Hostname: "phone"},
	}); err != nil {
		t.Fatal(err)
	}

	int64Ptr := func(v int64) *int64 { return &v }

	// unknown and malformed MACs must return ErrNotFound
	if err := store.SetClientRates(ctx, "aa:bb:cc:dd:ee:99", int64Ptr(5_000_000), nil, "test"); err != ErrNotFound {
		t.Fatalf("unknown MAC error = %v, want ErrNotFound", err)
	}
	if err := store.SetClientRates(ctx, "not-a-mac", int64Ptr(5_000_000), nil, "test"); err != ErrNotFound {
		t.Fatalf("malformed MAC error = %v, want ErrNotFound", err)
	}

	// set caps on both devices (uppercase MAC tests normalization)
	if err := store.SetClientRates(ctx, "AA:BB:CC:DD:EE:01", int64Ptr(4_000_000), int64Ptr(3_000_000), "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetClientRates(ctx, "aa:bb:cc:dd:ee:02", int64Ptr(2_000_000), nil, "test"); err != nil {
		t.Fatal(err)
	}

	rated, err := store.RatedClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rated) != 2 {
		t.Fatalf("rated = %+v, want 2 entries", rated)
	}
	if rated[0] != (RatedClient{MAC: "aa:bb:cc:dd:ee:01", Down: 4_000_000, Up: 3_000_000}) {
		t.Errorf("rated[0] = %+v", rated[0])
	}
	if rated[1] != (RatedClient{MAC: "aa:bb:cc:dd:ee:02", Down: 2_000_000, Up: 0}) {
		t.Errorf("rated[1] = %+v", rated[1])
	}

	// verify Clients() also returns RateDown/RateUp
	clients, err := store.Clients(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	byMAC := make(map[string]Client, len(clients))
	for _, c := range clients {
		byMAC[c.MAC] = c
	}
	if c := byMAC["aa:bb:cc:dd:ee:01"]; c.RateDown == nil || *c.RateDown != 4_000_000 || c.RateUp == nil || *c.RateUp != 3_000_000 {
		t.Errorf("client 01 rates = %v/%v, want 4M/3M", c.RateDown, c.RateUp)
	}
	if c := byMAC["aa:bb:cc:dd:ee:02"]; c.RateDown == nil || *c.RateDown != 2_000_000 || c.RateUp != nil {
		t.Errorf("client 02 rates = %v/%v, want 2M/nil", c.RateDown, c.RateUp)
	}

	// zero lifts upload cap while keeping download cap
	if err := store.SetClientRates(ctx, "aa:bb:cc:dd:ee:01", int64Ptr(4_000_000), int64Ptr(0), "test"); err != nil {
		t.Fatal(err)
	}
	// nil lifts download cap on second device, removing it from RatedClients
	if err := store.SetClientRates(ctx, "aa:bb:cc:dd:ee:02", nil, int64Ptr(0), "test"); err != nil {
		t.Fatal(err)
	}

	rated, err = store.RatedClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rated) != 1 || rated[0] != (RatedClient{MAC: "aa:bb:cc:dd:ee:01", Down: 4_000_000, Up: 0}) {
		t.Fatalf("rated after lifting = %+v", rated)
	}

	// lifting remaining cap leaves RatedClients empty
	if err := store.SetClientRates(ctx, "aa:bb:cc:dd:ee:01", nil, nil, "test"); err != nil {
		t.Fatal(err)
	}
	rated, err = store.RatedClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rated) != 0 {
		t.Fatalf("rated after lifting all = %+v, want empty", rated)
	}
}
