// Package shaper owns the LAN's queues: per-device speed caps, and fair
// sharing of the uplink when the site gives its rate.
//
// Both directions are shaped on the LAN side. Download is the LAN
// interface's egress; upload is its ingress, redirected through an ifb device
// so it can be queued at all. Shaping on the LAN side and not the uplink is
// what makes this work with the tunnel: by the time traffic reaches wlan0 it
// is one encrypted flow, and nothing about which device it belongs to is left.
//
// Per direction:
//
//	1:      htb root, unclassified traffic to 1:fffe
//	├ 1:fffd  the router's own traffic to and from the LAN, never shaped
//	└ 1:1     the total, the uplink's rate or the link's own
//	  ├ 1:fffe  everyone uncapped, cake sharing per host
//	  └ 1:10+   one class per capped device, matched by mac, fq_codel
package shaper

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Device is one capped device. A zero rate leaves that direction uncapped.
type Device struct {
	MAC      string
	Down, Up int64
}

// Plan is what the queues should look like.
type Plan struct {
	// Down and Up are the shaped totals in bits per second; zero leaves that
	// direction at the link's own speed.
	Down, Up int64
	Devices  []Device
}

func (p Plan) active() bool { return p.Down > 0 || p.Up > 0 || len(p.Devices) > 0 }

// Shaper applies plans to one LAN interface.
type Shaper struct {
	LAN    string // "eth0"
	IFB    string // "ifb0"
	Router string // the router's LAN address, exempt from shaping
	Log    *slog.Logger

	mu       sync.Mutex
	settled  bool // queues left by an earlier run have been dealt with
	plan     Plan
	live     [2]int64 // totals actually installed, autorate moves these
	rendered string
}

// Status is what the queues are doing now, for diagnostics.
type Status struct {
	Active  bool  `json:"active"`
	Down    int64 `json:"down_bps"`
	Up      int64 `json:"up_bps"`
	MaxDown int64 `json:"max_down_bps"`
	MaxUp   int64 `json:"max_up_bps"`
	Devices int   `json:"devices"`
}

func (s *Shaper) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{
		Active: s.plan.active(), Down: s.live[0], Up: s.live[1],
		MaxDown: s.plan.Down, MaxUp: s.plan.Up, Devices: len(s.plan.Devices),
	}
}

// Apply installs plan, rebuilding the queues only when something changed.
//
// A rebuild drops whatever is queued at that instant, a few milliseconds of
// traffic, so it is kept to real changes and never done on a timer.
func (s *Shaper) Apply(ctx context.Context, plan Plan) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	plan.Devices = slices.Clone(plan.Devices)
	slices.SortFunc(plan.Devices, func(a, b Device) int { return strings.Compare(a.MAC, b.MAC) })
	live := s.live
	// a new ceiling resets autorate; it gets to look for the link again
	if plan.Down != s.plan.Down || live[0] == 0 {
		live[0] = plan.Down
	}
	if plan.Up != s.plan.Up || live[1] == 0 {
		live[1] = plan.Up
	}

	if !plan.active() {
		if s.rendered == "" && s.settled {
			s.plan, s.live = plan, live
			return nil
		}
		s.clear(ctx)
		s.plan, s.live, s.rendered, s.settled = plan, live, "", true
		return nil
	}

	link := linkRate(s.LAN)
	lines := render(s.LAN, s.IFB, s.Router, plan, live, link)
	rendered := strings.Join(lines, "\n")
	if rendered == s.rendered {
		s.plan, s.live = plan, live
		return nil
	}
	if err := s.install(ctx, lines); err != nil {
		// leave nothing half built: a broken root qdisc can blackhole the lan
		s.clear(context.WithoutCancel(ctx))
		s.rendered = ""
		return err
	}
	s.plan, s.live, s.rendered, s.settled = plan, live, rendered, true
	s.log().Info("shaping installed", "down", plan.Down, "up", plan.Up, "devices", len(plan.Devices))
	return nil
}

// SetTotals moves the shaped totals without a rebuild; nothing queued is lost.
func (s *Shaper) SetTotals(ctx context.Context, down, up int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rendered == "" {
		return nil
	}
	link := linkRate(s.LAN)
	live := [2]int64{down, up}
	var lines []string
	for i, d := range directions(s.LAN, s.IFB) {
		if live[i] == s.live[i] {
			continue
		}
		lines = append(lines, totalClasses(d, s.plan, live[i], link, "change")...)
	}
	if len(lines) == 0 {
		return nil
	}
	if err := tc(ctx, lines); err != nil {
		return err
	}
	s.live = live
	s.rendered = strings.Join(render(s.LAN, s.IFB, s.Router, s.plan, live, link), "\n")
	return nil
}

// Live returns the totals installed now.
func (s *Shaper) Live() (down, up int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live[0], s.live[1]
}

// Clear removes every queue this package installed.
func (s *Shaper) Clear(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rendered = ""
	return s.clear(ctx)
}

func (s *Shaper) install(ctx context.Context, lines []string) error {
	// the ifb is a link, not a qdisc, so tc can't make it
	if err := exec.CommandContext(ctx, "ip", "link", "add", s.IFB, "type", "ifb").Run(); err != nil {
		if _, statErr := os.Stat("/sys/class/net/" + s.IFB); statErr != nil {
			return fmt.Errorf("creating %s: %w", s.IFB, err)
		}
	}
	if out, err := exec.CommandContext(ctx, "ip", "link", "set", s.IFB, "up").CombinedOutput(); err != nil {
		return fmt.Errorf("raising %s: %w: %s", s.IFB, err, bytes.TrimSpace(out))
	}
	// deletes fail when there is nothing to delete, which is the usual case
	tcQuiet(ctx, []string{
		"qdisc del dev " + s.LAN + " ingress",
		"qdisc del dev " + s.LAN + " root",
		"qdisc del dev " + s.IFB + " root",
	})
	return tc(ctx, lines)
}

func (s *Shaper) clear(ctx context.Context) error {
	tcQuiet(ctx, []string{
		"qdisc del dev " + s.LAN + " ingress",
		"qdisc del dev " + s.LAN + " root",
	})
	exec.CommandContext(ctx, "ip", "link", "del", s.IFB).Run()
	return nil
}

func (s *Shaper) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

type direction struct {
	dev     string
	macKey  string // which end of the frame is the device
	selfKey string // which end of the packet is the router
	host    string // cake's per-host fairness, keyed on the lan side
	pick    func(Device) int64
	total   func(Plan) int64
}

func directions(lan, ifb string) [2]direction {
	return [2]direction{
		{lan, "dst_mac", "src_ip", "dual-dsthost",
			func(d Device) int64 { return d.Down }, func(p Plan) int64 { return p.Down }},
		{ifb, "src_mac", "dst_ip", "dual-srchost",
			func(d Device) int64 { return d.Up }, func(p Plan) int64 { return p.Up }},
	}
}

// render is the whole configuration as tc batch lines, in install order.
func render(lan, ifb, router string, plan Plan, live [2]int64, link int64) []string {
	var lines []string
	for i, d := range directions(lan, ifb) {
		lines = append(lines,
			"qdisc add dev "+d.dev+" root handle 1: htb default fffe",
			"class add dev "+d.dev+" parent 1: classid 1:fffd htb rate "+bit(link)+" quantum 1514",
			"qdisc add dev "+d.dev+" parent 1:fffd handle fffd: fq_codel",
		)
		lines = append(lines, totalClasses(d, plan, live[i], link, "add")...)
		lines = append(lines,
			"qdisc add dev "+d.dev+" parent 1:fffe handle fffe: cake unlimited besteffort "+d.host,
		)
		if router != "" {
			lines = append(lines, "filter add dev "+d.dev+" parent 1: protocol ip prio 1 flower "+
				d.selfKey+" "+router+" classid 1:fffd")
		}
		for n, dev := range plan.Devices {
			if d.pick(dev) <= 0 {
				continue
			}
			minor := classMinor(n)
			lines = append(lines,
				"qdisc add dev "+d.dev+" parent 1:"+minor+" handle "+minor+": fq_codel",
				"filter add dev "+d.dev+" parent 1: protocol all prio 10 handle 0x"+minor+
					" flower "+d.macKey+" "+dev.MAC+" classid 1:"+minor,
			)
		}
	}
	lines = append(lines,
		"qdisc add dev "+lan+" handle ffff: ingress",
		"filter add dev "+lan+" parent ffff: protocol all prio 1 matchall action mirred egress redirect dev "+ifb,
	)
	return lines
}

// totalClasses is 1:1, the uncapped class and each device's class, all of
// which hang off the total and so move with it.
//
// Every class gets the same quantum, which makes htb's sharing of spare
// bandwidth even per class: a capped device competes as one host among the
// uncapped ones, and cake inside 1:fffe evens those out again.
func totalClasses(d direction, plan Plan, total, link int64, verb string) []string {
	if total <= 0 {
		total = link
	}
	total = min(total, link)
	capped := 0
	for _, dev := range plan.Devices {
		if d.pick(dev) > 0 {
			capped++
		}
	}
	share := max(total/int64(capped+1), 8000)
	var lines []string
	lines = append(lines,
		"class "+verb+" dev "+d.dev+" parent 1: classid 1:1 htb rate "+bit(total)+" ceil "+bit(total)+" quantum 1514",
		"class "+verb+" dev "+d.dev+" parent 1:1 classid 1:fffe htb rate "+bit(share)+" ceil "+bit(total)+" quantum 1514",
	)
	for n, dev := range plan.Devices {
		limit := d.pick(dev)
		if limit <= 0 {
			continue
		}
		ceil := min(limit, total)
		lines = append(lines, "class "+verb+" dev "+d.dev+" parent 1:1 classid 1:"+classMinor(n)+
			" htb rate "+bit(min(ceil, share))+" ceil "+bit(ceil)+" quantum 1514")
	}
	return lines
}

func classMinor(n int) string { return strconv.FormatInt(int64(0x10+n), 16) }

func bit(v int64) string { return strconv.FormatInt(v, 10) + "bit" }

// linkRate is the interface's negotiated speed, or a gigabit when it won't
// say.
func linkRate(dev string) int64 {
	raw, err := os.ReadFile("/sys/class/net/" + dev + "/speed")
	if err == nil {
		if mbit, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && mbit > 0 {
			return mbit * 1_000_000
		}
	}
	return 1_000_000_000
}

func tcBinary() string {
	if path, err := exec.LookPath("tc"); err == nil {
		return path
	}
	return "/usr/sbin/tc"
}

func tc(ctx context.Context, lines []string) error {
	cmd := exec.CommandContext(ctx, tcBinary(), "-batch", "-")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tc: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

func tcQuiet(ctx context.Context, lines []string) {
	cmd := exec.CommandContext(ctx, tcBinary(), "-force", "-batch", "-")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	cmd.Run()
}
