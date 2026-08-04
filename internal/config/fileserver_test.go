package config

import (
	"strings"
	"testing"
	"time"
)

// fileserverBlock is appended to `minimal` to exercise the browser's own
// configuration without repeating the rest of the file.
const fileserverBlock = `
[fileserver]
enabled = true
default = "fileserver2"
account = "2401030223"

[[fileserver.host]]
id = "fileserver2"
address = "172.16.70.4"
auth = "router"

[[fileserver.host]]
id = "fileserver"
label = "fileserver"
address = "172.16.70.3"
auth = "user"
`

func parseFileserver(t *testing.T, extra string) (*Config, error) {
	t.Helper()
	return Parse([]byte(minimal + extra))
}

func TestFileserverDefaults(t *testing.T) {
	cfg, err := parseFileserver(t, fileserverBlock)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	f := cfg.Fileserver
	if f.Driver != FileserverDriverSMB {
		t.Errorf("driver = %q, want %q", f.Driver, FileserverDriverSMB)
	}
	// An unlabelled host still needs something to show in the dropdown.
	host, ok := f.Host("fileserver2")
	if !ok {
		t.Fatal("fileserver2 is missing")
	}
	if host.Label != "fileserver2" {
		t.Errorf("label = %q, want the id", host.Label)
	}
	if !f.NeedsAccount() {
		t.Error("a router-authenticated host did not mark the account as needed")
	}

	limits := f.Limits
	if limits.MaxConcurrent != 8 || limits.PerSourceDownloads != 3 {
		t.Errorf("concurrency defaults = %d/%d", limits.MaxConcurrent, limits.PerSourceDownloads)
	}
	if limits.ChecksumConcurrent != 2 || limits.VersionRecords != 512 {
		t.Errorf("chunk protocol defaults = %d/%d", limits.ChecksumConcurrent, limits.VersionRecords)
	}
	if limits.ListCacheTTL.Duration != 10*time.Second {
		t.Errorf("list cache ttl = %s", limits.ListCacheTTL.Duration)
	}
	if limits.SessionIdle.Duration != 30*time.Minute {
		t.Errorf("session idle = %s", limits.SessionIdle.Duration)
	}
	if !limits.DailyBudget.Unlimited() {
		t.Errorf("daily budget defaulted to %d, want unlimited", limits.DailyBudget.Bytes)
	}
}

func TestFileserverDisabledSkipsValidation(t *testing.T) {
	// A disabled browser with a nonsense host must not stop the router
	// booting: the file browser is the least important thing here.
	_, err := parseFileserver(t, `
[fileserver]
enabled = false

[[fileserver.host]]
id = "NOT VALID"
`)
	if err != nil {
		t.Fatalf("a disabled fileserver failed validation: %v", err)
	}
}

func TestFileserverValidationFailures(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{
			name: "no hosts",
			extra: `
[fileserver]
enabled = true
`,
			want: "no fileserver.host is configured",
		},
		{
			name: "default names nothing",
			extra: fileserverBlock + `
`,
			want: "",
		},
		{
			name: "unknown driver",
			extra: `
[fileserver]
enabled = true
driver = "kernel-mount"
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
`,
			want: "fileserver.driver",
		},
		{
			name: "duplicate host id",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"

[[fileserver.host]]
id = "a"
address = "1.2.3.5"
`,
			want: "is duplicated",
		},
		{
			name: "address is required for the smb driver",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
`,
			want: "address is required",
		},
		{
			name: "a share path is not a share name",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
shares = ["Public/Sub"]
`,
			want: "which is not a share name",
		},
		{
			name: "unknown auth mode",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
auth = "kerberos"
`,
			want: "auth",
		},
		{
			name: "default does not name a host",
			extra: `
[fileserver]
enabled = true
default = "elsewhere"
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
`,
			want: "does not name a configured host",
		},
		{
			name: "router auth with no account",
			extra: `
[fileserver]
enabled = true

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
auth = "router"
`,
			want: "fileserver.account is required",
		},
		{
			name: "per-source cap can never bind",
			extra: fileserverBlock + `
[fileserver.limits]
max_concurrent = 2
per_source_downloads = 8
`,
			want: "can never bind",
		},
		{
			name: "idle exceeds the hard ceiling",
			extra: fileserverBlock + `
[fileserver.limits]
session_idle = "9h"
session_max = "8h"
`,
			want: "can never fire",
		},
		{
			// One is a boundary and the other a default, and the boundary wins
			// outright — so the expander would expand to the list it started
			// from. Better to refuse than to leave a key that reads as working.
			name: "a hard list and a featured list together",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
auth = "router"
shares = ["Public"]
featured_shares = ["Public"]
`,
			want: "could never reveal anything",
		},
		{
			name: "a featured share that is a path",
			extra: `
[fileserver]
enabled = true
account = "u"

[[fileserver.host]]
id = "a"
address = "1.2.3.4"
auth = "router"
featured_shares = ["Study Material/Physics"]
`,
			want: "featured_shares contains",
		},
		{
			// A featured list is safe where personal_shares is not: it never
			// makes anything unreachable, so it needs no signed-in visitor and
			// works on a host everyone browses as one account.
			name: "featured shares on a router-authenticated host",
			extra: fileserverBlock + `
[[fileserver.host]]
id = "c"
address = "1.2.3.4"
auth = "router"
featured_shares = ["Study Material", "OBE"]
`,
			want: "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := parseFileserver(t, testCase.extra)
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("unexpected failure: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want a failure mentioning %q, got none", testCase.want)
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error %q does not mention %q", err, testCase.want)
			}
		})
	}
}

func TestFileserverMemoryDriverNeedsNoAddress(t *testing.T) {
	// `make dev` runs with no file server on the network at all.
	cfg, err := parseFileserver(t, `
[fileserver]
enabled = true
driver = "memory"
account = "dev"

[[fileserver.host]]
id = "fileserver2"
auth = "router"
`)
	if err != nil {
		t.Fatalf("the memory driver was rejected: %v", err)
	}
	if cfg.Fileserver.Default != "fileserver2" {
		t.Errorf("default = %q, want the only host", cfg.Fileserver.Default)
	}
}

func TestSizeParsing(t *testing.T) {
	cases := []struct {
		text string
		want int64
	}{
		{"0", 0},
		{"", 0},
		{"1024", 1024},
		{"500B", 500},
		{"20GB", 20_000_000_000},
		{"20GiB", 21_474_836_480},
		{"1.5GB", 1_500_000_000},
		{"500 MB", 500_000_000},
		{"500mb", 500_000_000},
		{"2TiB", 2 << 40},
	}
	for _, testCase := range cases {
		var size Size
		if err := size.UnmarshalText([]byte(testCase.text)); err != nil {
			t.Fatalf("UnmarshalText(%q): %v", testCase.text, err)
		}
		if size.Bytes != testCase.want {
			t.Errorf("%q = %d bytes, want %d", testCase.text, size.Bytes, testCase.want)
		}
	}

	// The decimal and binary readings differ, and quoting a quota in the wrong
	// one is a 7% error on the number that decides when the browser stops
	// serving.
	var decimal, binary Size
	decimal.UnmarshalText([]byte("20GB"))
	binary.UnmarshalText([]byte("20GiB"))
	if decimal.Bytes == binary.Bytes {
		t.Error("GB and GiB were read as the same quantity")
	}

	for _, bad := range []string{"lots", "20 quatloos", "-5GB", "GB"} {
		var size Size
		if err := size.UnmarshalText([]byte(bad)); err == nil {
			t.Errorf("UnmarshalText(%q) was accepted as %d", bad, size.Bytes)
		}
	}
}

func TestSizeInConfig(t *testing.T) {
	cfg, err := parseFileserver(t, fileserverBlock+`
[fileserver.limits]
daily_budget = "20GB"
`)
	if err != nil {
		t.Fatal(err)
	}
	budget := cfg.Fileserver.Limits.DailyBudget
	if budget.Unlimited() || budget.Bytes != 20_000_000_000 {
		t.Fatalf("daily budget = %+v", budget)
	}
}
