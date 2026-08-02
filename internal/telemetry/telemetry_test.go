package telemetry

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadLeases(t *testing.T) {
	// Real lease lines captured from the deployed router.
	content := `1785672905 ee:30:ae:a8:4c:45 192.168.50.199 OnePlus-Nord-CE4 01:ee:30:ae:a8:4c:45
1785672741 10:5f:ad:7a:fd:46 192.168.50.32 Saatwik 01:10:5f:ad:7a:fd:46
1785672664 3a:60:21:a9:7e:f2 192.168.50.69 * 01:3a:60:21:a9:7e:f2
malformed line
1785673766 b8:f7:75:34:33:0c 192.168.50.179 codelif 01:b8:f7:75:34:33:0c
`
	path := filepath.Join(t.TempDir(), "leases")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	leases, err := ReadLeases(path)
	if err != nil {
		t.Fatal(err)
	}
	// The malformed line is skipped rather than failing the whole parse: one
	// bad line must not blind the console to every connected device.
	if len(leases) != 4 {
		t.Fatalf("got %d leases, want 4", len(leases))
	}
	if leases[0].MAC != "ee:30:ae:a8:4c:45" || leases[0].IP != "192.168.50.199" {
		t.Errorf("lease[0] = %+v", leases[0])
	}
	if leases[0].Hostname != "OnePlus-Nord-CE4" {
		t.Errorf("hostname = %q", leases[0].Hostname)
	}
	// "*" means the client supplied no hostname; it is not a name.
	if leases[2].Hostname != "" {
		t.Errorf("unnamed client hostname = %q, want empty", leases[2].Hostname)
	}
}

func TestReadLeasesMissingFile(t *testing.T) {
	if _, err := ReadLeases(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("expected an error for a missing lease file")
	}
}

func TestLeaseWatcherEmitsInitialAndUpdates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dnsmasq-eth0.leases")
	if err := os.WriteFile(path,
		[]byte("1785672905 ee:30:ae:a8:4c:45 192.168.50.199 first 01:x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	watcher, err := NewLeaseWatcher(path)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()

	// The caller should not have to wait for a change to learn who is
	// currently connected.
	select {
	case leases := <-watcher.Changes:
		if len(leases) != 1 || leases[0].Hostname != "first" {
			t.Fatalf("initial emit = %+v", leases)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no initial lease emission")
	}

	// dnsmasq rewrites leases by writing a temp file and renaming over the
	// original, which destroys an inode-based watch. Simulate exactly that.
	temp := filepath.Join(dir, "dnsmasq-eth0.leases.tmp")
	if err := os.WriteFile(temp,
		[]byte("1785672905 ee:30:ae:a8:4c:45 192.168.50.199 first 01:x\n"+
			"1785673766 b8:f7:75:34:33:0c 192.168.50.179 second 01:y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temp, path); err != nil {
		t.Fatal(err)
	}

	select {
	case leases := <-watcher.Changes:
		if len(leases) != 2 {
			t.Fatalf("after rename got %d leases, want 2", len(leases))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher did not survive a rename-over-file update")
	}
}

func TestParseCounterSets(t *testing.T) {
	// Shape of `nft -j list table ip pi_router`, copied from a live router
	// rather than written from the documentation — the wrapping around a set
	// element carrying a counter is not what it reads like it should be, and
	// a fixture invented from first principles is how this went unnoticed the
	// first time.
	output := []byte(`{"nftables":[
		{"metainfo":{"version":"1.1.3"}},
		{"set":{"family":"ip","name":"client_download","table":"pi_router","type":"ipv4_addr","flags":["dynamic"],"elem":[
			{"elem":{"val":"192.168.50.179","counter":{"packets":120,"bytes":150000}}},
			{"elem":{"val":"192.168.50.69","counter":{"packets":10,"bytes":2048}}}
		],"stmt":[{"counter":null}]}},
		{"set":{"family":"ip","name":"client_upload","table":"pi_router","type":"ipv4_addr","flags":["dynamic"],"elem":[
			{"elem":{"val":"192.168.50.179","counter":{"packets":80,"bytes":9000}}}
		],"stmt":[{"counter":null}]}}
	]}`)

	counters, err := parseCounterSets(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(counters) != 2 {
		t.Fatalf("got %d devices, want 2", len(counters))
	}
	busy := counters[netip.MustParseAddr("192.168.50.179")]
	if busy.RxBytes != 150000 || busy.TxBytes != 9000 {
		t.Errorf("counters = %+v, want rx 150000 tx 9000", busy)
	}
	// A device seen only in the download map still counts, with zero upload.
	quiet := counters[netip.MustParseAddr("192.168.50.69")]
	if quiet.RxBytes != 2048 || quiet.TxBytes != 0 {
		t.Errorf("one-sided counters = %+v", quiet)
	}
}

func TestParseCounterSetsIgnoresGarbage(t *testing.T) {
	if _, err := parseCounterSets([]byte("not json")); err == nil {
		t.Error("expected an error for non-JSON output")
	}
	// Unrecognised elements should be skipped rather than aborting the parse.
	counters, err := parseCounterSets([]byte(`{"nftables":[
		{"set":{"name":"client_upload","elem":[
			{"elem":{"val":"not-an-ip","counter":{"bytes":1}}},
			{"elem":{"val":"10.0.0.1","nonsense":true}},
			["10.0.0.3",{"counter":{"bytes":7}}],
			{"elem":{"val":"10.0.0.2","counter":{"packets":1,"bytes":42}}}
		]}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(counters) != 1 {
		t.Fatalf("got %d usable entries, want 1", len(counters))
	}
}

// stubRunner returns canned nft output.
type stubRunner struct{ output string }

func (s *stubRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return []byte(s.output), nil
}

func counterJSON(download, upload int64) string {
	return `{"nftables":[
		{"set":{"name":"client_download","elem":[{"elem":{"val":"192.168.50.179","counter":{"packets":1,"bytes":` +
		itoa(download) + `}}}]}},
		{"set":{"name":"client_upload","elem":[{"elem":{"val":"192.168.50.179","counter":{"packets":1,"bytes":` +
		itoa(upload) + `}}}]}}
	]}`
}

func itoa(value int64) string {
	if value == 0 {
		return "0"
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func TestClientMeterBaselineAndDeltas(t *testing.T) {
	runner := &stubRunner{output: counterJSON(1000, 500)}
	meter := NewClientMeter("pi_router", runner)

	// The first sample only establishes a baseline; reporting the counter
	// total as one interval's traffic would show an enormous phantom spike.
	rates, err := meter.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rates) != 0 {
		t.Fatalf("baseline sample reported %d rates, want 0", len(rates))
	}

	time.Sleep(20 * time.Millisecond)
	runner.output = counterJSON(5000, 1500)
	rates, err = meter.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rates) != 1 {
		t.Fatalf("got %d rates, want 1", len(rates))
	}
	if rates[0].Rx != 4000 || rates[0].Tx != 1000 {
		t.Errorf("delta = rx %d tx %d, want 4000/1000", rates[0].Rx, rates[0].Tx)
	}
	if rates[0].RxBps <= 0 {
		t.Error("a positive delta should yield a positive rate")
	}
}

func TestClientMeterIgnoresCounterResets(t *testing.T) {
	runner := &stubRunner{output: counterJSON(1_000_000, 500_000)}
	meter := NewClientMeter("pi_router", runner)
	meter.Sample(t.Context())

	// nftables counters reset whenever the ruleset is reloaded, which happens
	// on every egress mode change. A decrease means exactly that, not traffic.
	time.Sleep(10 * time.Millisecond)
	runner.output = counterJSON(100, 50)
	rates, err := meter.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rates) != 0 {
		t.Errorf("a counter reset produced %d rates, want 0: %+v", len(rates), rates)
	}
}

func TestClientMeterResetDiscardsBaseline(t *testing.T) {
	runner := &stubRunner{output: counterJSON(1000, 500)}
	meter := NewClientMeter("pi_router", runner)
	meter.Sample(t.Context())
	meter.Reset()

	time.Sleep(10 * time.Millisecond)
	runner.output = counterJSON(9000, 4000)
	rates, _ := meter.Sample(t.Context())
	if len(rates) != 0 {
		t.Error("after Reset the next sample should re-baseline, not report a jump")
	}
}

func TestChannelForFrequency(t *testing.T) {
	tests := map[int]int{
		2412: 1,
		2437: 6,  // the 2.4 GHz fallback BSSID
		2484: 14, // breaks the arithmetic pattern
		5180: 36,
		5745: 149,
		5825: 165, // the channel the firmware change unlocked
		1000: 0,
	}
	for mhz, want := range tests {
		if got := ChannelForFrequency(mhz); got != want {
			t.Errorf("ChannelForFrequency(%d) = %d, want %d", mhz, got, want)
		}
	}
}

func TestBandForFrequency(t *testing.T) {
	tests := map[int]string{
		2437: "2.4 GHz",
		5825: "5 GHz",
		6135: "6 GHz",
		900:  "",
	}
	for mhz, want := range tests {
		if got := BandForFrequency(mhz); got != want {
			t.Errorf("BandForFrequency(%d) = %q, want %q", mhz, got, want)
		}
	}
}

func TestReadSystemFromFakeProc(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("proc/uptime", "8181.42 30000.00\n")
	write("proc/loadavg", "0.92 0.47 0.37 1/234 5678\n")
	write("proc/sys/kernel/random/boot_id", "10fc1533-1805-4364-a55f-119b8d622641\n")
	write("proc/sys/kernel/osrelease", "6.18.39+rpt-rpi-v8\n")
	write("proc/device-tree/model", "Raspberry Pi 4 Model B Rev 1.5\x00")
	write("sys/class/thermal/thermal_zone0/temp", "45764\n")
	write("proc/meminfo", "MemTotal:        1848320 kB\nMemFree:          200000 kB\nMemAvailable:    1500000 kB\n")

	system := ReadSystem(root)

	if system.UptimeSeconds != 8181 {
		t.Errorf("uptime = %d, want 8181", system.UptimeSeconds)
	}
	if system.TemperatureMC != 45764 {
		t.Errorf("temperature = %d, want 45764", system.TemperatureMC)
	}
	if system.Load[0] != 0.92 {
		t.Errorf("load = %v", system.Load)
	}
	if system.Model != "Raspberry Pi 4 Model B Rev 1.5" {
		t.Errorf("model = %q", system.Model)
	}
	if system.BootID != "10fc1533-1805-4364-a55f-119b8d622641" {
		t.Errorf("boot id = %q", system.BootID)
	}
	// Used is derived from MemAvailable, not MemFree: on a router most free
	// memory is reclaimable page cache, and MemFree would show a healthy
	// board as permanently near capacity.
	wantUsed := int64(1848320-1500000) * 1024
	if system.MemoryUsed != wantUsed {
		t.Errorf("memory used = %d, want %d", system.MemoryUsed, wantUsed)
	}
}

func TestReadSystemToleratesMissingSources(t *testing.T) {
	// A board with no thermal zone should still report everything else
	// rather than failing the whole snapshot.
	system := ReadSystem(t.TempDir())
	if system.TemperatureMC != 0 {
		t.Errorf("temperature = %d, want 0 when unavailable", system.TemperatureMC)
	}
	if system.Hostname == "" {
		t.Error("hostname should still be populated")
	}
}

func TestTemperatureUnitNormalisation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sys/class/thermal/thermal_zone0/temp")
	os.MkdirAll(filepath.Dir(path), 0o755)

	// Some drivers report millidegrees, others plain degrees.
	os.WriteFile(path, []byte("45\n"), 0o644)
	if got := readTemperature(root); got != 45000 {
		t.Errorf("degrees reading = %d, want 45000", got)
	}
	os.WriteFile(path, []byte("45764\n"), 0o644)
	if got := readTemperature(root); got != 45764 {
		t.Errorf("millidegrees reading = %d, want 45764", got)
	}
}
