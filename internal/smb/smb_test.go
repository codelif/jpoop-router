package smb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
)

func TestCredentialNeverPrintsItsPassword(t *testing.T) {
	// A visitor is told their password is held in memory and never written
	// anywhere. Formatting verbs are the likeliest way for that to stop being
	// true by accident, so they are covered explicitly.
	cred := Credential{Username: "2401030223", Password: "hunter2-correct-horse", Domain: "CAMPUS"}

	for _, format := range []string{"%v", "%s", "%+v", "%#v", "%q"} {
		rendered := fmt.Sprintf(format, cred)
		if strings.Contains(rendered, cred.Password) {
			t.Fatalf("%s rendered the password: %s", format, rendered)
		}
		if !strings.Contains(rendered, "redacted") {
			t.Fatalf("%s did not mark the redaction: %s", format, rendered)
		}
	}

	// Inside a larger struct too, which is how it will usually be logged.
	wrapper := struct {
		Host string
		Cred Credential
	}{"fileserver", cred}
	if rendered := fmt.Sprintf("%+v", wrapper); strings.Contains(rendered, cred.Password) {
		t.Fatalf("a wrapping struct rendered the password: %s", rendered)
	}
}

func TestCredentialFingerprint(t *testing.T) {
	base := Credential{Username: "user", Password: "secret"}

	if base.Fingerprint() != (Credential{Username: "user", Password: "secret"}).Fingerprint() {
		t.Fatal("the same credential produced two fingerprints")
	}
	if strings.Contains(base.Fingerprint(), "secret") {
		t.Fatal("the fingerprint leaks the password")
	}

	// A corrected password must not inherit the rejected attempt's pooled
	// session or its cached listings.
	changed := Credential{Username: "user", Password: "secret2"}
	if base.Fingerprint() == changed.Fingerprint() {
		t.Fatal("a changed password produced the same fingerprint")
	}
	// The separator matters: without it "ab"+"c" and "a"+"bc" would collide.
	if (Credential{Username: "ab", Password: "c"}).Fingerprint() ==
		(Credential{Username: "a", Password: "bc"}).Fingerprint() {
		t.Fatal("the fingerprint does not separate its fields")
	}
}

func TestHostAddr(t *testing.T) {
	cases := []struct{ address, want string }{
		{"172.16.70.4", "172.16.70.4:445"},
		{"172.16.70.4:4445", "172.16.70.4:4445"},
		{"fileserver2.campus", "fileserver2.campus:445"},
	}
	for _, testCase := range cases {
		host := Host{Address: testCase.address}
		if got := host.Addr(); got != testCase.want {
			t.Fatalf("Addr(%q) = %q, want %q", testCase.address, got, testCase.want)
		}
	}
}

func TestClassifyStatus(t *testing.T) {
	cases := []struct {
		name   string
		status uint32
		want   string
	}{
		{"access denied", statusAccessDenied, CodeDenied},
		{"logon type not granted", statusLogonTypeNotGranted, CodeDenied},
		{"logon failure", statusLogonFailure, CodeAuthFailed},
		{"account locked out", statusAccountLockedOut, CodeAuthFailed},
		{"password expired", statusPasswordExpired, CodeAuthFailed},
		{"account disabled", statusAccountDisabled, CodeAuthFailed},
		{"bad network name", statusBadNetworkName, CodeNoSuchShare},
		{"network name deleted", statusNetworkNameDeleted, CodeNoSuchShare},
		{"object name not found", statusObjectNameNotFound, CodeNotFound},
		{"object path not found", statusObjectPathNotFound, CodeNotFound},
		{"no such file", statusNoSuchFile, CodeNotFound},
		{"sharing violation", statusSharingViolation, CodeBusy},
		{"unrecognised", 0xC0000999, CodeInternal},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := classifyStatus(testCase.status, "2401030223", errors.New("underlying"))
			if err.Code != testCase.want {
				t.Fatalf("status %#x = %q, want %q", testCase.status, err.Code, testCase.want)
			}
			if err.Message == "" {
				t.Fatal("no message to show the visitor")
			}
			if !errors.Is(err, err.Err) {
				t.Fatal("the underlying cause was dropped")
			}
		})
	}
}

func TestDeniedMessageNamesTheAccount(t *testing.T) {
	// When there is an account it may name — see Host.nameable, which is what
	// decides that and passes "" when there is not.
	err := classifyStatus(statusAccessDenied, "2401030223", nil)
	if !strings.Contains(err.Message, "2401030223") {
		t.Fatalf("the denial message does not name the account: %q", err.Message)
	}

	anonymous := classifyStatus(statusAccessDenied, "", nil)
	if strings.Contains(anonymous.Message, "  ") || anonymous.Message == "" {
		t.Fatalf("the accountless denial message is malformed: %q", anonymous.Message)
	}
}

func TestClassifyPassesCodedErrorsThrough(t *testing.T) {
	original := &Error{Code: CodeInvalidPath, Message: "no"}
	if got := classify(original, "user"); got != error(original) {
		t.Fatalf("classify rewrapped an already-coded error: %#v", got)
	}
}

func TestClassifyContext(t *testing.T) {
	if got := Code(classify(context.DeadlineExceeded, "user")); got != CodeUnreachable {
		t.Fatalf("a timeout classified as %q, want %q", got, CodeUnreachable)
	}
	if got := Code(classify(context.Canceled, "user")); got != CodeBusy {
		t.Fatalf("a cancellation classified as %q, want %q", got, CodeBusy)
	}
}

func TestDeniedAndAuthFailedPredicates(t *testing.T) {
	denied := classifyStatus(statusAccessDenied, "user", nil)
	if !Denied(denied) || AuthFailed(denied) {
		t.Fatal("a denial was not recognised as one")
	}
	rejected := classifyStatus(statusLogonFailure, "user", nil)
	if !AuthFailed(rejected) || Denied(rejected) {
		t.Fatal("a rejection was not recognised as one")
	}
	// Wrapped, which is how these travel out of the handlers.
	wrapped := fmt.Errorf("listing failed: %w", denied)
	if !Denied(wrapped) {
		t.Fatal("Denied does not see through a wrap")
	}
}

func TestShareEntriesDropAdministrativeShares(t *testing.T) {
	// On a browser open to the internet, C$ is not content.
	listing := shareEntries(
		[]string{"Coursework", "C$", "ADMIN$", "IPC$", "Software", `we\ird`},
		Host{}, "")

	var names []string
	for _, entry := range listing.Entries {
		names = append(names, entry.Name)
		if !entry.Dir {
			t.Fatalf("share %q was not marked as a directory", entry.Name)
		}
	}
	want := []string{"Coursework", "Software"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("shares = %v, want %v", names, want)
	}
}

func TestListingSortsAndTruncates(t *testing.T) {
	infos := []fakeInfo{
		{name: "zebra.txt", size: 10},
		{name: "Alpha", dir: true},
		{name: "beta.txt", size: 20},
		{name: "..", dir: true},
		{name: ".", dir: true},
		{name: "Charlie", dir: true, size: 4096},
	}
	listing := listingOf(toFileInfos(infos))

	var names []string
	for _, entry := range listing.Entries {
		names = append(names, entry.Name)
	}
	// Folders first, then case-insensitive by name; "." and ".." dropped.
	if got, want := strings.Join(names, ","), "Alpha,Charlie,beta.txt,zebra.txt"; got != want {
		t.Fatalf("entries = %s, want %s", got, want)
	}
	// A directory reports no size: computing one means walking it, which on a
	// campus link is minutes of round trips.
	for _, entry := range listing.Entries {
		if entry.Dir && entry.Size != 0 {
			t.Fatalf("directory %q reported size %d", entry.Name, entry.Size)
		}
	}
	if listing.Truncated {
		t.Fatal("a short listing reported itself truncated")
	}

	large := make([]fakeInfo, maxEntries+50)
	for i := range large {
		large[i] = fakeInfo{name: fmt.Sprintf("file-%05d.bin", i), size: int64(i)}
	}
	capped := listingOf(toFileInfos(large))
	if len(capped.Entries) != maxEntries {
		t.Fatalf("listing held %d entries, want %d", len(capped.Entries), maxEntries)
	}
	if !capped.Truncated {
		t.Fatal("an over-long listing did not report itself truncated")
	}
}

func TestMemoryBackend(t *testing.T) {
	backend := NewMemory()
	defer backend.Close()

	ctx := context.Background()
	host := Host{ID: "fileserver2", Label: "fileserver2", Auth: AuthRouter}
	cred := Credential{Username: "2401030223", Password: "anything"}

	root, err := backend.List(ctx, host, cred, Path{})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Entries) == 0 {
		t.Fatal("the development tree has no shares")
	}

	nested, _ := ParsePath("Coursework/Semester-3")
	listing, err := backend.List(ctx, host, cred, nested)
	if err != nil {
		t.Fatal(err)
	}
	var sawFileWithSizeAndDate bool
	for _, entry := range listing.Entries {
		if entry.Name == "syllabus.pdf" {
			sawFileWithSizeAndDate = entry.Size > 0 && entry.MTime > 0
		}
	}
	if !sawFileWithSizeAndDate {
		t.Fatal("the development tree has no file carrying both a size and a date")
	}

	// The fixture exists so the denial treatment can be seen without arranging
	// a real permission failure.
	denied, _ := ParsePath("Coursework/Faculty-only")
	if _, err := backend.List(ctx, host, cred, denied); !Denied(err) {
		t.Fatalf("the denied fixture returned %v, want a denial", err)
	}
}

func TestMemoryBackendChecksUserCredentials(t *testing.T) {
	backend := NewMemory()
	ctx := context.Background()
	host := Host{ID: "fileserver", Label: "fileserver", Auth: AuthUser}

	_, err := backend.List(ctx, host, Credential{Username: "someone", Password: "wrong"}, Path{})
	if !AuthFailed(err) {
		t.Fatalf("a wrong password returned %v, want a rejection", err)
	}

	if _, err := backend.List(ctx, host,
		Credential{Username: "someone", Password: backend.Password}, Path{}); err != nil {
		t.Fatalf("the right password was rejected: %v", err)
	}

	if _, err := backend.List(ctx, host, Credential{}, Path{}); !AuthFailed(err) {
		t.Fatal("an empty credential was accepted")
	}
}

func TestMemoryFileSeeksAndReads(t *testing.T) {
	// http.ServeContent seeks to the end to size the body and then back, which
	// is what makes Range work — so the fixture has to behave under that.
	backend := NewMemory()
	ctx := context.Background()
	host := Host{ID: "fileserver2", Auth: AuthRouter}
	cred := Credential{Username: "2401030223", Password: "x"}

	path, _ := ParsePath("Coursework/Semester-3/lecture-04.mp4")
	file, err := backend.Open(ctx, host, cred, path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatal(err)
	}
	if end != file.Size() {
		t.Fatalf("seek to end = %d, want %d", end, file.Size())
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 32)
	if _, err := io.ReadFull(file, buffer); err != nil {
		t.Fatal(err)
	}

	// Reading from a resume point well past the held buffer must still work,
	// because that is exactly what an interrupted download does.
	if _, err := file.Seek(file.Size()-16, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 16 {
		t.Fatalf("read %d bytes from the tail, want 16", len(tail))
	}
}

func TestMemoryOpenRejectsDirectories(t *testing.T) {
	backend := NewMemory()
	host := Host{ID: "fileserver2", Auth: AuthRouter}
	cred := Credential{Username: "u", Password: "p"}

	path, _ := ParsePath("Coursework")
	if _, err := backend.Open(context.Background(), host, cred, path); err == nil {
		t.Fatal("a directory was opened as a file")
	}
}

func TestPersonalSharesAreHiddenFromEveryoneElse(t *testing.T) {
	// A campus file server publishes one share per account, so without this the
	// share list is ten thousand strangers' folders with the two dozen things
	// anyone came for buried among them.
	host := Host{
		Personal:         regexp.MustCompile(`^[0-9]+$`),
		PersonalPrefixes: []string{"99"},
	}
	names := []string{
		"Publication", "IQAC", "Utilities for all Users",
		"2401030223", "2401030999", "992501030486", "18101001",
	}

	shown := func(username string) []string {
		var out []string
		for _, entry := range shareEntries(names, host, username).Entries {
			out = append(out, entry.Name)
		}
		return out
	}

	// The visitor sees the real shares and their own folder, and nobody else's.
	got := strings.Join(shown("2401030223"), ",")
	want := "2401030223,IQAC,Publication,Utilities for all Users"
	if got != want {
		t.Fatalf("shares = %s, want %s", got, want)
	}

	// The prefixed form is the same person, and the two never coexist.
	got = strings.Join(shown("2501030486"), ",")
	want = "992501030486,IQAC,Publication,Utilities for all Users"
	if got != want {
		t.Fatalf("prefixed owner sees %s, want %s", got, want)
	}

	// Somebody with no personal share still gets the real ones.
	got = strings.Join(shown("9999999999"), ",")
	want = "IQAC,Publication,Utilities for all Users"
	if got != want {
		t.Fatalf("a visitor with no folder sees %s, want %s", got, want)
	}

	// Signed in as nobody hides every personal share rather than showing them
	// all: failing towards less exposure.
	if got := strings.Join(shown(""), ","); got != want {
		t.Fatalf("an anonymous visitor sees %s, want %s", got, want)
	}
}

func TestPersonalMatchIsWholeName(t *testing.T) {
	// A rule that merely resembles a username would show a stranger's folder,
	// which is exactly what the filter exists to stop.
	host := Host{Personal: regexp.MustCompile(`^[0-9]+$`), PersonalPrefixes: []string{"99"}}

	// Numeric, so personal, but not this visitor's — every one of these is a
	// near miss that a prefix or substring rule would have let through.
	for _, name := range []string{"18101001", "12401030223", "240103022", "24010302230"} {
		if !host.hidden(name, "2401030223") {
			t.Errorf("share %q was shown to 2401030223", name)
		}
	}
	// Not numeric, so not personal at all — it is one of the real shares and
	// belongs to everyone.
	if host.hidden("2401030223x", "2401030223") {
		t.Error("a non-personal share was hidden")
	}
	if host.hidden("2401030223", "2401030223") {
		t.Error("the visitor's own share was hidden")
	}
	if host.hidden("Publication", "2401030223") {
		t.Error("a non-personal share was hidden")
	}
}

func TestNoPersonalPatternHidesNothing(t *testing.T) {
	// A host that configures neither rule gets the server's list verbatim.
	host := Host{}
	listing := shareEntries([]string{"2401030223", "Publication"}, host, "")
	if len(listing.Entries) != 2 {
		t.Fatalf("an unconfigured host filtered its shares: %+v", listing.Entries)
	}
}

func TestFeaturedSharesAnswerTheRootWithoutTheNetwork(t *testing.T) {
	// The whole point of featuring: the first screen a visitor loads costs no
	// share enumeration. The memory backend would happily list its own tree, so
	// getting exactly the featured names back proves the short-circuit ran.
	backend := NewMemory()
	host := Host{ID: "fileserver2", Featured: []string{"Coursework", "Software"}}
	root, _ := ParsePath("")

	listing, err := backend.List(context.Background(), host, Credential{Username: "someone"}, root)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got := len(listing.Entries); got != 2 {
		t.Fatalf("got %d entries, want the 2 featured: %+v", got, listing.Entries)
	}
	// Without this the page cannot know there is anything else to ask for, and
	// a short list would look like the whole server.
	if !listing.More {
		t.Error("a featured root did not say the server has more")
	}
}

func TestClearingFeaturedRevealsEverything(t *testing.T) {
	// How "show every share" is implemented: the request drops the field and
	// the ordinary enumeration path runs. Nothing is unreachable.
	backend := NewMemory()
	host := Host{ID: "fileserver2", Featured: []string{"Coursework"}}
	root, _ := ParsePath("")
	cred := Credential{Username: "someone"}

	featured, err := backend.List(context.Background(), host, cred, root)
	if err != nil {
		t.Fatalf("featured list: %v", err)
	}

	host.Featured = nil
	full, err := backend.List(context.Background(), host, cred, root)
	if err != nil {
		t.Fatalf("full list: %v", err)
	}

	if len(full.Entries) <= len(featured.Entries) {
		t.Fatalf("full list has %d entries, featured had %d", len(full.Entries), len(featured.Entries))
	}
	// The full list is the server's own, so there is nothing beyond it.
	if full.More {
		t.Error("an unfeatured root claimed there was more")
	}
}

func TestFeaturedSharesStillDropAdministrativeAndPersonalOnes(t *testing.T) {
	// Featuring is a default for what to show, not a way around the two rules
	// that decide what may be shown at all.
	host := Host{
		Featured:         []string{"Public", "C$", "2401030999"},
		Personal:         regexp.MustCompile(`^[0-9]+$`),
		PersonalPrefixes: []string{"99"},
	}
	listing := shareEntries(host.Featured, host, "2401030223")
	var shown []string
	for _, entry := range listing.Entries {
		shown = append(shown, entry.Name)
	}
	if got := strings.Join(shown, ","); got != "Public" {
		t.Fatalf("featured root showed %s, want Public", got)
	}
}

func TestShareListingIsBounded(t *testing.T) {
	// The real host answers with over nine thousand shares.
	names := make([]string, maxEntries+500)
	for i := range names {
		names[i] = fmt.Sprintf("share-%05d", i)
	}
	listing := shareEntries(names, Host{}, "")
	if len(listing.Entries) != maxEntries || !listing.Truncated {
		t.Fatalf("got %d entries, truncated %v", len(listing.Entries), listing.Truncated)
	}
}

func TestTheRoutersAccountIsNeverNamedToAVisitor(t *testing.T) {
	// The front page has no login and answers to the internet, and the account
	// it browses with is a real person's campus enrolment number. Naming it in
	// a refusal published that number to anyone who clicked a locked folder —
	// which on fileserver2 is 213 of 218 shares, so it was not a rare path.
	const account = "2401030223"
	router := Host{ID: "fileserver2", Auth: AuthRouter}
	cred := Credential{Username: account, Password: "campus"}

	if got := router.nameable(cred); got != "" {
		t.Fatalf("a router-authenticated host offered %q to a message", got)
	}

	// Every route a refusal can take, not just the obvious one.
	backend := NewMemory()
	ctx := context.Background()
	denied, _ := ParsePath("Coursework/Faculty-only")
	file, _ := ParsePath("Coursework/Marks-2026.xlsx")

	_, listErr := backend.List(ctx, router, cred, denied)
	_, openErr := backend.Open(ctx, router, cred, file)

	for _, err := range []error{
		listErr,
		openErr,
		deniedError(router.nameable(cred), nil),
		classifyStatus(statusAccessDenied, router.nameable(cred), nil),
		classifyStatus(statusLogonTypeNotGranted, router.nameable(cred), nil),
	} {
		if err == nil {
			t.Fatal("a locked folder was not refused")
		}
		if Code(err) != CodeDenied {
			t.Fatalf("got code %q, want %q", Code(err), CodeDenied)
		}
		if strings.Contains(Message(err), account) {
			t.Errorf("a visitor was told the router's account: %q", Message(err))
		}
	}
}

func TestAVisitorsOwnAccountIsStillNamed(t *testing.T) {
	// The other half. On a host where the visitor typed the credentials a
	// moment ago, naming them answers "denied to whom?" with something they
	// already know — and withholding it would just be unhelpful.
	user := Host{ID: "fileserver", Auth: AuthUser}
	cred := Credential{Username: "2401030223", Password: "devpassword"}

	if got := user.nameable(cred); got != cred.Username {
		t.Fatalf("nameable = %q, want the visitor's own username", got)
	}

	backend := NewMemory()
	path, _ := ParsePath("Coursework/Faculty-only")
	_, err := backend.List(context.Background(), user, cred, path)
	if !Denied(err) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if !strings.Contains(Message(err), cred.Username) {
		t.Errorf("the visitor was not told which account was refused: %q", Message(err))
	}
}
