package store

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// siteLimits is the shipped default policy, in the units the store holds it in.
var siteLimits = Limits{
	Credential:  4e9,
	Client:      15e9,
	LowUsage:    1e9,
	WindowStart: 8 * 60,
	WindowEnd:   17 * 60,
}

// A Wednesday, so "wed" is today and every other name is not.
func wednesdayAt(hour, minute int) time.Time {
	at := time.Date(2026, 8, 12, hour, minute, 0, 0, time.Local)
	if at.Weekday() != time.Wednesday {
		panic("the fixture date is not a Wednesday")
	}
	return at
}

func ptr(value int64) *int64 { return &value }

func TestParseDaysIsForgivingAndFormatIsOrdered(t *testing.T) {
	// A column is parsed, not validated: nonsense in the database should cost
	// a forgotten restriction, not a router that cannot log in.
	got := ParseDays(" WED , nonsense ,mon,,mon ")
	want := []time.Weekday{time.Monday, time.Wednesday}
	if len(got) != len(want) {
		t.Fatalf("ParseDays = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ParseDays = %v, want %v", got, want)
		}
	}

	// Storage is written in week order however it was supplied, so two equal
	// selections cannot produce two different-looking rows.
	if formatted := FormatDays([]time.Weekday{time.Wednesday, time.Monday}); formatted != "mon,wed" {
		t.Errorf("FormatDays = %q, want %q", formatted, "mon,wed")
	}
	if formatted := FormatDays(nil); formatted != "" {
		t.Errorf("FormatDays(nil) = %q, want empty", formatted)
	}
}

func TestParseDayNamesRejectsWhatItDoesNotRecognise(t *testing.T) {
	if _, err := ParseDayNames([]string{"mon", "wensday"}); err == nil {
		t.Error("a misspelled weekday should be refused, not silently dropped")
	}
	days, err := ParseDayNames([]string{"MON", " fri "})
	if err != nil {
		t.Fatal(err)
	}
	if FormatDays(days) != "mon,fri" {
		t.Errorf("ParseDayNames = %v", days)
	}
}

func TestCredentialLimitResolvesTheLowUsageWindow(t *testing.T) {
	s := &Store{limits: siteLimits}

	tests := []struct {
		name      string
		cred      Credential
		at        time.Time
		want      int64
		wantState LowUsageState
	}{
		{
			name: "an ordinary day takes the site default",
			cred: Credential{},
			at:   wednesdayAt(9, 0),
			want: 4e9,
		},
		{
			name: "an override replaces the site default",
			cred: Credential{DailyLimit: ptr(8e9)},
			at:   wednesdayAt(9, 0),
			want: 8e9,
		},
		{
			name: "a zero override means never capped",
			cred: Credential{DailyLimit: ptr(0)},
			at:   wednesdayAt(9, 0),
			want: 0,
		},
		{
			name: "a low-usage day that is not today changes nothing",
			cred: Credential{LowUsageDays: "mon,fri"},
			at:   wednesdayAt(9, 0),
			want: 4e9,
		},

		// The three periods of a low-usage day.
		{
			name:      "before the window opens, a small allowance",
			cred:      Credential{LowUsageDays: "wed"},
			at:        wednesdayAt(7, 59),
			want:      1e9,
			wantState: LowUsageRestrained,
		},
		{
			// The hours the account's owner is in the lab. Unusable, not merely
			// capped: the gateway grants one session per account.
			name:      "the moment the window opens, unusable",
			cred:      Credential{LowUsageDays: "wed"},
			at:        wednesdayAt(8, 0),
			want:      LimitUnusable,
			wantState: LowUsageBlackout,
		},
		{
			name:      "still unusable a minute before it closes",
			cred:      Credential{LowUsageDays: "wed"},
			at:        wednesdayAt(16, 59),
			want:      LimitUnusable,
			wantState: LowUsageBlackout,
		},
		{
			// The whole reason the window has an end: after the lab the
			// ordinary allowance applies to the rest of the day.
			name: "the moment it closes, ordinary again",
			cred: Credential{LowUsageDays: "wed"},
			at:   wednesdayAt(17, 0),
			want: 4e9,
		},

		{
			// An account whose own allowance is already below the low-usage
			// figure keeps the tighter of the two, not the larger.
			name:      "a tighter override wins before the window",
			cred:      Credential{LowUsageDays: "wed", DailyLimit: ptr(500e6)},
			at:        wednesdayAt(7, 0),
			want:      500e6,
			wantState: LowUsageRestrained,
		},
		{
			// Uncapped must not be treated as "the smallest number there is",
			// which a plain min would do.
			name:      "an uncapped account still respects the restraint",
			cred:      Credential{LowUsageDays: "wed", DailyLimit: ptr(0)},
			at:        wednesdayAt(7, 0),
			want:      1e9,
			wantState: LowUsageRestrained,
		},
		{
			// And an uncapped account is still signed out for the lab. This is
			// the case a limit-only design would have got wrong.
			name:      "an uncapped account is still unusable inside the window",
			cred:      Credential{LowUsageDays: "wed", DailyLimit: ptr(0)},
			at:        wednesdayAt(12, 0),
			want:      LimitUnusable,
			wantState: LowUsageBlackout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, state := s.CredentialLimit(tt.cred, tt.at)
			if limit != tt.want {
				t.Errorf("limit = %d, want %d", limit, tt.want)
			}
			if state != tt.wantState {
				t.Errorf("state = %q, want %q", state, tt.wantState)
			}

			// Whatever the numbers say, this is the question the login loop
			// actually asks, and a blackout must always answer no.
			cred := tt.cred
			cred.LimitBytes, cred.LowUsage = limit, state
			if want := state != LowUsageBlackout; cred.Available() != want {
				t.Errorf("Available = %v, want %v", cred.Available(), want)
			}
		})
	}
}

func TestClientLimitResolution(t *testing.T) {
	s := &Store{limits: siteLimits}

	if got := s.ClientLimit(Client{}); got != 15e9 {
		t.Errorf("default = %d, want 15e9", got)
	}
	if got := s.ClientLimit(Client{DailyLimit: ptr(2e9)}); got != 2e9 {
		t.Errorf("override = %d, want 2e9", got)
	}
	// The switch wins over the number, and does so without discarding it: the
	// operator's figure is still there when they turn the cap back on.
	if got := s.ClientLimit(Client{DailyLimit: ptr(2e9), Uncapped: true}); got != 0 {
		t.Errorf("uncapped = %d, want 0", got)
	}
}

func TestCappedMACsFollowsTheDayAndTheOverride(t *testing.T) {
	s, ctx := newTestStore(t)
	s.SetLimits(siteLimits)

	const (
		under   = "aa:bb:cc:dd:ee:01"
		over    = "aa:bb:cc:dd:ee:02"
		lifted  = "aa:bb:cc:dd:ee:03"
		generic = "aa:bb:cc:dd:ee:04"
	)
	now := s.now()

	err := s.AddClientUsage(ctx, []ClientDelta{
		{MAC: under, Rx: 1e9, Tx: 1e9},
		{MAC: over, Rx: 10e9, Tx: 6e9},
		{MAC: lifted, Rx: 10e9, Tx: 6e9},
		{MAC: generic, Rx: 1e9, Tx: 0},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// The device that has spent the site default, and only it.
	if err := s.SetClientLimits(ctx, lifted, nil, true, "test"); err != nil {
		t.Fatal(err)
	}
	macs, err := s.CappedMACs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(macs) != 1 || macs[0] != over {
		t.Fatalf("capped = %v, want just %s", macs, over)
	}

	// Lowering an allowance below what a device has already moved takes it off
	// immediately; raising it puts it back.
	if err := s.SetClientLimits(ctx, generic, ptr(500e6), false, "test"); err != nil {
		t.Fatal(err)
	}
	if macs, _ = s.CappedMACs(ctx); len(macs) != 2 {
		t.Errorf("after lowering an allowance, capped = %v, want two devices", macs)
	}
	if err := s.SetClientLimits(ctx, generic, ptr(0), false, "test"); err != nil {
		t.Fatal(err)
	}
	if macs, _ = s.CappedMACs(ctx); len(macs) != 1 {
		t.Errorf("a zero allowance means uncapped, but capped = %v", macs)
	}

	// Yesterday's traffic is not today's. This is the whole reset mechanism:
	// nothing is scheduled to run at midnight, the day simply stops matching.
	if err := s.AddClientUsage(ctx, []ClientDelta{{MAC: under, Rx: 20e9}},
		now.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	if macs, _ = s.CappedMACs(ctx); len(macs) != 1 || macs[0] != over {
		t.Errorf("yesterday's usage should not cap a device today, got %v", macs)
	}
}

func TestCredentialLimitsRoundTrip(t *testing.T) {
	s, ctx := newTestStore(t)
	s.SetLimits(siteLimits)
	id := addCredential(t, s, ctx, "student", "password-value")

	days, err := ParseDayNames([]string{"mon", "wed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetCredentialLimits(ctx, id, ptr(2e9), days, "test"); err != nil {
		t.Fatal(err)
	}

	cred, err := s.Credential(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cred.DailyLimit == nil || *cred.DailyLimit != 2e9 {
		t.Errorf("daily limit = %v, want 2e9", cred.DailyLimit)
	}
	if cred.LowUsageDays != "mon,wed" {
		t.Errorf("low-usage days = %q", cred.LowUsageDays)
	}

	// Nil is not zero. Clearing an override has to restore the site default,
	// not silently uncap the account.
	if err := s.SetCredentialLimits(ctx, id, nil, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if cred, _ = s.Credential(ctx, id); cred.DailyLimit != nil {
		t.Errorf("daily limit = %v, want nil so the site default applies", cred.DailyLimit)
	}
	if limit, _ := s.CredentialLimit(cred, wednesdayAt(9, 0)); limit != 4e9 {
		t.Errorf("resolved limit = %d, want the site default", limit)
	}
}

// atWednesday returns a store whose clock is pinned to a Wednesday at the
// given hour, so a test of the low-usage window does not pass or fail
// depending on what time the suite happens to run.
func atWednesday(t *testing.T, hour int) (*Store, context.Context) {
	t.Helper()
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	at := wednesdayAt(hour, 0)
	s, err := Open(Options{
		Path: filepath.Join(t.TempDir(), "router.db"),
		Key:  key,
		Now:  func() time.Time { return at },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.SetLimits(siteLimits)
	return s, t.Context()
}

func TestLoginOrderHandlesEachPeriodOfALowUsageDay(t *testing.T) {
	// The account's owner has a lab on Wednesdays. What the router may do with
	// it depends entirely on the hour.
	periods := []struct {
		name   string
		hour   int
		want   []string
		usable bool
	}{
		{"before the window, deferred but usable", 7, []string{"first", "third", "lab"}, true},
		{"inside the window, last and refused", 12, []string{"first", "third", "lab"}, false},
		{"after the window, an ordinary account", 18, []string{"first", "lab", "third"}, true},
	}

	for _, period := range periods {
		t.Run(period.name, func(t *testing.T) {
			s, ctx := atWednesday(t, period.hour)
			addCredential(t, s, ctx, "first", "password-1")
			lab := addCredential(t, s, ctx, "lab", "password-2")
			addCredential(t, s, ctx, "third", "password-3")

			days, err := ParseDayNames([]string{"wed"})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetCredentialLimits(ctx, lab, nil, days, "test"); err != nil {
				t.Fatal(err)
			}

			order, err := s.LoginOrder(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(order))
			for i, candidate := range order {
				got[i] = candidate.Username
			}
			if !slices.Equal(got, period.want) {
				t.Errorf("order = %v, want %v", got, period.want)
			}

			// The order is only a preference. Whether the account may be used
			// at all is the part the lab depends on.
			for _, candidate := range order {
				if candidate.Username != "lab" {
					continue
				}
				if candidate.Available() != period.usable {
					t.Errorf("lab available = %v, want %v", candidate.Available(), period.usable)
				}
				if !period.usable && candidate.LimitBytes != LimitUnusable {
					t.Errorf("lab limit = %d, want it marked unusable", candidate.LimitBytes)
				}
			}
		})
	}
}

func TestLoginOrderFlagsSpentAccountsWithoutDroppingThem(t *testing.T) {
	s, ctx := newTestStore(t)
	s.SetLimits(Limits{Credential: 4e9})

	first := addCredential(t, s, ctx, "first", "password-1")
	addCredential(t, s, ctx, "third", "password-3")

	// Spending the allowance flags the account rather than removing it, so
	// "everything is spent" stays distinguishable from "there are none".
	if _, err := s.RecordSuccess(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_daily(credential_id, day, rx_bytes, tx_bytes) VALUES (?, ?, ?, 0)`,
		first, Day(s.now()), int64(5e9)); err != nil {
		t.Fatal(err)
	}
	order, err := s.LoginOrder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 {
		t.Fatalf("a spent account should stay in the list, got %d entries", len(order))
	}
	for _, candidate := range order {
		if candidate.Username == "first" && !candidate.AllowanceSpent {
			t.Error("the spent account is not flagged")
		}
		if candidate.Username == "third" && candidate.AllowanceSpent {
			t.Error("an untouched account should not be flagged")
		}
	}
}

func TestMigrationThreeUpgradesAnExistingRouter(t *testing.T) {
	// The path that matters is not a fresh database — it is the one already
	// deployed, carrying credentials and a month of usage, meeting the new
	// columns for the first time. Rehearse it by opening at the old schema,
	// writing the kind of rows a live router holds, and then upgrading.
	original := migrations
	migrations = original[:2]
	t.Cleanup(func() { migrations = original })

	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "router.db")

	old, err := Open(Options{Path: path, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	id := addCredential(t, old, ctx, "existing", "password-value")
	if err := old.AddClientUsage(ctx, []ClientDelta{
		{MAC: "aa:bb:cc:dd:ee:01", Rx: 1e9, Tx: 1e9},
	}, old.now()); err != nil {
		t.Fatal(err)
	}
	if version, err := old.SchemaVersion(ctx); err != nil || version != 2 {
		t.Fatalf("set-up schema version = %d (%v), want 2", version, err)
	}
	old.Close()

	migrations = original
	upgraded, err := Open(Options{Path: path, Key: key})
	if err != nil {
		t.Fatalf("upgrading an existing database: %v", err)
	}
	t.Cleanup(func() { upgraded.Close() })
	upgraded.SetLimits(siteLimits)

	if version, err := upgraded.SchemaVersion(ctx); err != nil || version != len(migrations) {
		t.Fatalf("upgraded schema version = %d (%v), want %d", version, err, len(migrations))
	}

	// Rows written before the columns existed must read as "no override", so
	// an upgrade inherits the site default rather than silently uncapping.
	cred, err := upgraded.Credential(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if cred.DailyLimit != nil {
		t.Errorf("an upgraded credential has an override of %v, want none", cred.DailyLimit)
	}
	if cred.LowUsageDays != "" {
		t.Errorf("an upgraded credential has low-usage days %q, want none", cred.LowUsageDays)
	}
	if limit, _ := upgraded.CredentialLimit(cred, time.Now()); limit != siteLimits.Credential {
		t.Errorf("upgraded allowance = %d, want the site default", limit)
	}

	// And the usage that survived the upgrade is what the new cap is measured
	// against, rather than starting the day over.
	clients, err := upgraded.Clients(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 || clients[0].TodayRx+clients[0].TodayTx != 2e9 {
		t.Fatalf("usage did not survive the upgrade: %+v", clients)
	}
	if clients[0].Uncapped {
		t.Error("an upgraded device came back uncapped, which would let it past the new limit")
	}
	if _, err := upgraded.CappedMACs(ctx); err != nil {
		t.Fatalf("reading capped devices after an upgrade: %v", err)
	}
}
