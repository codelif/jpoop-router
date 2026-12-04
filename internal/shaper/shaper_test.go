package shaper

import (
	"strings"
	"testing"
)

func TestRenderCapsEachDirectionOnItsOwnEnd(t *testing.T) {
	plan := Plan{Down: 40e6, Up: 30e6, Devices: []Device{
		{MAC: "aa:bb:cc:dd:ee:01", Down: 5e6, Up: 2e6},
		{MAC: "aa:bb:cc:dd:ee:02", Down: 10e6},
	}}
	got := strings.Join(render("eth0", "ifb0", "192.168.50.1", plan, [2]int64{40e6, 30e6}, 100e6), "\n")

	for _, want := range []string{
		"class add dev eth0 parent 1: classid 1:1 htb rate 40000000bit ceil 40000000bit",
		"class add dev ifb0 parent 1: classid 1:1 htb rate 30000000bit ceil 30000000bit",
		"flower dst_mac aa:bb:cc:dd:ee:01 classid 1:10",
		"flower src_mac aa:bb:cc:dd:ee:01 classid 1:10",
		"flower dst_mac aa:bb:cc:dd:ee:02 classid 1:11",
		"classid 1:10 htb rate 5000000bit ceil 5000000bit",
		"classid 1:10 htb rate 2000000bit ceil 2000000bit",
		"flower src_ip 192.168.50.1 classid 1:fffd",
		"flower dst_ip 192.168.50.1 classid 1:fffd",
		"cake unlimited besteffort dual-dsthost",
		"cake unlimited besteffort dual-srchost",
		"matchall action mirred egress redirect dev ifb0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	// the second device has no upload cap, so it must not get an upload class
	if strings.Contains(got, "src_mac aa:bb:cc:dd:ee:02") {
		t.Errorf("uncapped direction got a filter:\n%s", got)
	}
}

func TestRenderFallsBackToTheLinkAndNeverExceedsIt(t *testing.T) {
	plan := Plan{Devices: []Device{{MAC: "aa:bb:cc:dd:ee:01", Down: 500e6}}}
	got := strings.Join(render("eth0", "ifb0", "", plan, [2]int64{}, 100e6), "\n")
	if !strings.Contains(got, "dev eth0 parent 1: classid 1:1 htb rate 100000000bit ceil 100000000bit") {
		t.Errorf("total did not fall back to the link:\n%s", got)
	}
	if !strings.Contains(got, "classid 1:10 htb rate 50000000bit ceil 100000000bit") {
		t.Errorf("a cap above the link was not clamped:\n%s", got)
	}
	if strings.Contains(got, "fffd htb rate 100000000bit quantum 1514\nfilter") {
		t.Errorf("router exemption rendered without an address")
	}
}

func TestTotalsChangeTouchesOnlyClasses(t *testing.T) {
	plan := Plan{Down: 40e6, Devices: []Device{{MAC: "aa:bb:cc:dd:ee:01", Down: 50e6}}}
	d := directions("eth0", "ifb0")[0]
	lines := totalClasses(d, plan, 20e6, 100e6, "change")
	for _, line := range lines {
		if !strings.HasPrefix(line, "class change dev eth0 ") {
			t.Errorf("unexpected %q", line)
		}
	}
	// a cap above the moving total follows the total down
	if got := lines[len(lines)-1]; !strings.Contains(got, "ceil 20000000bit") {
		t.Errorf("device ceiling did not follow the total: %q", got)
	}
}
