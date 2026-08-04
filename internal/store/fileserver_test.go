package store

import (
	"errors"
	"strings"
	"testing"
)

func TestNamedLoginReturnsTheDecryptedPassword(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "2401030223", "campus-password")
	addCredential(t, store, ctx, "someone-else", "other-password")

	candidate, err := store.NamedLogin(ctx, "2401030223")
	if err != nil {
		t.Fatalf("NamedLogin: %v", err)
	}
	if candidate.Username != "2401030223" {
		t.Fatalf("username = %q", candidate.Username)
	}
	if candidate.Password != "campus-password" {
		t.Fatalf("password did not round-trip through the sealer")
	}

	if _, err := store.NamedLogin(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown username returned %v, want ErrNotFound", err)
	}
	if _, err := store.NamedLogin(ctx, ""); err == nil {
		t.Fatal("an empty username was accepted")
	}
}

func TestNamedLoginWillNotReturnAnArchivedCredential(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "keeper", "p1")
	retired := addCredential(t, store, ctx, "retired", "p2")

	if err := store.ArchiveCredential(ctx, retired, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NamedLogin(ctx, "retired"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an archived credential was returned: %v", err)
	}
}

func TestPinnedCredentialCannotBeTakenOutOfService(t *testing.T) {
	store, ctx := newTestStore(t)
	pinned := addCredential(t, store, ctx, "2401030223", "campus-password")
	other := addCredential(t, store, ctx, "spare", "spare-password")
	store.PinCredential("2401030223")

	// Each of these would leave the public file browser unable to open
	// anything, and each is a thing an operator does for unrelated reasons in
	// the credentials view.
	if err := store.ArchiveCredential(ctx, pinned, "test"); err == nil {
		t.Fatal("the pinned credential was archived")
	} else if !strings.Contains(err.Error(), "file browser") {
		t.Fatalf("the refusal does not explain itself: %v", err)
	}

	if err := store.SetCredentialEnabled(ctx, pinned, false, "test"); err == nil {
		t.Fatal("the pinned credential was disabled")
	}

	_, err := store.SaveCredential(ctx, SaveCredentialRequest{
		ID: pinned, Username: "2401030223", Enabled: false,
	}, "test")
	if err == nil {
		t.Fatal("the pinned credential was disabled through a save")
	}

	// Everything else must still work, including changing the pinned
	// credential's password — that is how a rotation happens.
	if err := store.SetCredentialEnabled(ctx, other, false, "test"); err != nil {
		t.Fatalf("an unpinned credential could not be disabled: %v", err)
	}
	if _, err := store.SaveCredential(ctx, SaveCredentialRequest{
		ID: pinned, Username: "2401030223", Password: "rotated", Enabled: true,
	}, "test"); err != nil {
		t.Fatalf("the pinned credential's password could not be rotated: %v", err)
	}
	candidate, err := store.NamedLogin(ctx, "2401030223")
	if err != nil || candidate.Password != "rotated" {
		t.Fatalf("rotation did not take: %v / %q", err, candidate.Password)
	}
}

func TestUnpinnedStoreKeepsItsOldBehaviour(t *testing.T) {
	store, ctx := newTestStore(t)
	addCredential(t, store, ctx, "keeper", "p1")
	target := addCredential(t, store, ctx, "target", "p2")

	// No pin set: a site with no router-authenticated host must be unaffected.
	if err := store.ArchiveCredential(ctx, target, "test"); err != nil {
		t.Fatalf("archiving failed with no pin set: %v", err)
	}
}

func TestFileserverUsageAccumulates(t *testing.T) {
	store, ctx := newTestStore(t)
	day := Day(store.Now())

	err := store.AddFileserverUsage(ctx, []FileserverUsage{
		{Day: day, Host: "fileserver2", Relayed: true, Bytes: 1000, Requests: 1},
		{Day: day, Host: "fileserver2", Relayed: false, Bytes: 5000, Requests: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A second flush must add to the first, not replace it.
	err = store.AddFileserverUsage(ctx, []FileserverUsage{
		{Day: day, Host: "fileserver2", Relayed: true, Bytes: 500, Requests: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Only the relayed bytes cost quota; the LAN ones must not inflate the
	// number the budget is measured against.
	relayed, err := store.FileserverRelayedToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if relayed != 1500 {
		t.Fatalf("relayed today = %d, want 1500", relayed)
	}

	usage, err := store.FileserverUsageDays(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 2 {
		t.Fatalf("got %d rows, want one per path", len(usage))
	}
	for _, entry := range usage {
		if entry.Relayed && entry.Bytes != 1500 {
			t.Errorf("relayed row = %d bytes, want 1500", entry.Bytes)
		}
		if !entry.Relayed && entry.Bytes != 5000 {
			t.Errorf("lan row = %d bytes, want 5000", entry.Bytes)
		}
	}
}

func TestFileserverUsageIgnoresEmptyBatches(t *testing.T) {
	store, ctx := newTestStore(t)
	if err := store.AddFileserverUsage(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.AddFileserverUsage(ctx, []FileserverUsage{
		{Host: "fileserver2", Bytes: 0, Requests: 0},
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := store.FileserverUsageDays(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 0 {
		t.Fatalf("a no-op flush wrote %d rows", len(usage))
	}
}

func TestPruneFileserverUsage(t *testing.T) {
	store, ctx := newTestStore(t)
	old := Day(store.Now().AddDate(0, 0, -500))

	err := store.AddFileserverUsage(ctx, []FileserverUsage{
		{Day: old, Host: "fileserver2", Relayed: true, Bytes: 10, Requests: 1},
		{Day: Day(store.Now()), Host: "fileserver2", Relayed: true, Bytes: 20, Requests: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PruneFileserverUsage(ctx, 400); err != nil {
		t.Fatal(err)
	}

	usage, err := store.FileserverUsageDays(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Day == old {
		t.Fatalf("pruning left %+v", usage)
	}
}
