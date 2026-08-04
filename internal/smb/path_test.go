package smb

import "testing"

func TestParsePathRejects(t *testing.T) {
	// Every case here is a path that must never reach the SMB client, because
	// the client normalises separators without resolving anything: whatever
	// survives this function is sent to the server as written.
	cases := []struct {
		name string
		path string
	}{
		{"parent traversal", "Share/../../etc"},
		{"bare parent", "Share/.."},
		{"current directory", "Share/./secrets"},
		{"leading traversal", "../Share"},
		{"backslash separator", `Share\Sub`},
		{"backslash traversal", `Share\..\..\Windows`},
		{"nul byte", "Share/we\x00ird"},
		{"newline", "Share/we\nird"},
		{"delete character", "Share/we\x7fird"},
		{"wildcard star", "Share/*"},
		{"wildcard question", "Share/repor?.doc"},
		{"alternate data stream", "Share/file.txt:hidden"},
		{"angle bracket", "Share/<name>"},
		{"pipe", "Share/a|b"},
		{"quote", `Share/a"b`},
		{"trailing dot", "Share/name."},
		{"trailing space", "Share/name "},
		{"invalid utf8", "Share/\xff\xfe"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := ParsePath(testCase.path)
			if err == nil {
				t.Fatalf("ParsePath(%q) = %+v, want an error", testCase.path, got)
			}
			if Code(err) != CodeInvalidPath {
				t.Fatalf("ParsePath(%q) code = %q, want %q",
					testCase.path, Code(err), CodeInvalidPath)
			}
		})
	}
}

func TestParsePathAccepts(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		share string
		rest  string
	}{
		{"empty is the host root", "", "", ""},
		{"slash is the host root", "/", "", ""},
		{"share only", "Coursework", "Coursework", ""},
		{"leading slash is dropped", "/Coursework", "Coursework", ""},
		{"trailing slash is dropped", "Coursework/", "Coursework", ""},
		{"doubled slashes collapse", "Coursework//Sem-3///Notes", "Coursework", "Sem-3/Notes"},
		{"nested", "Coursework/Sem-3/Assignments", "Coursework", "Sem-3/Assignments"},
		{"spaces are fine", "My Share/Lecture 04", "My Share", "Lecture 04"},
		{"dots inside a name are fine", "Share/report.final.pdf", "Share", "report.final.pdf"},
		{"leading dot is fine", "Share/.config", "Share", ".config"},
		{"non-ascii", "Share/résumé", "Share", "résumé"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := ParsePath(testCase.path)
			if err != nil {
				t.Fatalf("ParsePath(%q) failed: %v", testCase.path, err)
			}
			if got.Share != testCase.share || got.Rest != testCase.rest {
				t.Fatalf("ParsePath(%q) = {%q, %q}, want {%q, %q}",
					testCase.path, got.Share, got.Rest, testCase.share, testCase.rest)
			}
		})
	}
}

func TestParsePathBounds(t *testing.T) {
	long := make([]byte, maxPath+1)
	for i := range long {
		long[i] = 'a'
	}
	if _, err := ParsePath(string(long)); err == nil {
		t.Fatal("an over-long path was accepted")
	}

	component := "Share/"
	for range maxComponent + 1 {
		component += "a"
	}
	if _, err := ParsePath(component); err == nil {
		t.Fatal("an over-long component was accepted")
	}

	deep := "Share"
	for range maxDepth + 1 {
		deep += "/sub"
	}
	if _, err := ParsePath(deep); err == nil {
		t.Fatal("an over-deep path was accepted")
	}
}

func TestPathRendering(t *testing.T) {
	path, err := ParsePath("Coursework/Sem-3/Assignments")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := path.SMB(), `Sem-3\Assignments`; got != want {
		t.Fatalf("SMB() = %q, want %q", got, want)
	}
	if got, want := path.String(), "Coursework/Sem-3/Assignments"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	if path.Root() {
		t.Fatal("a path with a share reported itself as the host root")
	}

	// The share is mounted separately, so it must never appear in the wire
	// path — a listing of `Coursework\Sem-3` inside the Coursework share would
	// look for a folder of that name beneath it.
	shareOnly, _ := ParsePath("Coursework")
	if got := shareOnly.SMB(); got != "" {
		t.Fatalf("SMB() at a share root = %q, want empty", got)
	}

	root, _ := ParsePath("")
	if !root.Root() {
		t.Fatal("the empty path is not the host root")
	}
	if got := root.String(); got != "" {
		t.Fatalf("String() at the host root = %q, want empty", got)
	}
}

func TestPathChild(t *testing.T) {
	root, _ := ParsePath("")
	share := root.Child("Coursework")
	if share.Share != "Coursework" || share.Rest != "" {
		t.Fatalf("Child at the root = %+v", share)
	}
	nested := share.Child("Sem-3").Child("Notes")
	if nested.String() != "Coursework/Sem-3/Notes" {
		t.Fatalf("nested Child = %q", nested.String())
	}
}

func TestSafeName(t *testing.T) {
	// A server's own listing always contains these two, and treating them as
	// content would offer a visitor a link that walks upwards.
	for _, name := range []string{"", ".", "..", `we\ird`, "star*", "nul\x00"} {
		if safeName(name) {
			t.Fatalf("safeName(%q) = true, want false", name)
		}
	}
	for _, name := range []string{"Coursework", "report.pdf", ".config", "My Folder"} {
		if !safeName(name) {
			t.Fatalf("safeName(%q) = false, want true", name)
		}
	}
}
