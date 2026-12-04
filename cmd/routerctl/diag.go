package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/ipc"
)

func cmdDiag(ctx context.Context, opts options) error {
	hours := 24
	for i, arg := range opts.args {
		if (arg == "--hours" || arg == "-H") && i+1 < len(opts.args) {
			hours, _ = strconv.Atoi(opts.args[i+1])
		}
	}

	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var report health.DiagReport
	if err := connection.Call(ctx, ipc.MethodDiag, map[string]int{"hours": hours}, &report); err != nil {
		return daemonError(err)
	}
	if opts.jsonOut {
		return printJSON(report)
	}

	state := report.State
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	uplink := "not ready"
	if state.UplinkReady {
		uplink = "ready, " + state.Uplink.Address + " via " + state.Uplink.Gateway
	}
	fmt.Fprintf(w, "uplink\t%s\n", uplink)
	if radio := report.Wireless; radio != nil && radio.Connected {
		fmt.Fprintf(w, "radio\t%s %s ch %d, %d dBm, rx %s tx %s, up %s\n",
			radio.SSID, radio.BSSID, radio.Channel, radio.SignalDBm,
			rate(int64(radio.RxBitrateBps)), rate(int64(radio.TxBitrateBps)),
			time.Duration(radio.ConnectedFor)*time.Second)
	}
	captiveState := "offline"
	if state.CaptiveOnline {
		captiveState = "online"
	}
	fmt.Fprintf(w, "captive\t%s, last check %s\n", captiveState, state.CaptiveVerdict)
	steering := "new flows go direct"
	if state.Intercepting {
		steering = "new flows go through the tunnel"
	}
	fmt.Fprintf(w, "egress\t%s requested, %s effective, %s\n", state.RequestedMode, state.EffectiveMode, steering)
	if p := report.PingRelay; p != nil {
		fmt.Fprintf(w, "ping relay\t%d sent, %d answered, %d timed out, %d refused, %d dropped since start\n",
			p.Sent, p.Answered, p.TimedOut, p.Refused, p.Dropped)
	}
	if s := report.Shaping; s != nil && s.Active {
		line := fmt.Sprintf("down %s of %s, up %s of %s, %d capped devices",
			mbit(s.Down), mbit(s.MaxDown), mbit(s.Up), mbit(s.MaxUp), s.Devices)
		if a := report.Autorate; a != nil {
			line += fmt.Sprintf("; autorate rtt %s over a %s floor, %d cuts, %d failed probes",
				micros(a.LastUs), micros(a.BaselineUs), a.Cuts, a.Failures)
		}
		fmt.Fprintf(w, "shaping\t%s\n", line)
	}
	w.Flush()

	s := report.Summary
	fmt.Printf("\nlast %dh\n", report.Hours)
	if s.GatewaySent > 0 {
		fmt.Fprintf(w, "gateway\t%d pings, %.2f%% lost, rtt avg %s, max %s\n",
			s.GatewaySent, 100*float64(s.GatewayLost)/float64(s.GatewaySent),
			micros(s.GatewayRTTAvg), micros(s.GatewayRTTMax))
	}
	if s.SignalAvg != 0 {
		fmt.Fprintf(w, "signal\tavg %d dBm, worst minute %d dBm\n", s.SignalAvg, s.SignalMin)
	}
	fmt.Fprintf(w, "radio\t%d tx retries, %d beacons lost\n", s.TxRetries, s.BeaconLoss)
	fmt.Fprintf(w, "no route\t%s in total\n", time.Duration(s.NotReadyS)*time.Second)
	w.Flush()

	fmt.Println()
	fmt.Fprintln(w, "outages\tcount\ttotal\tlongest")
	for _, kind := range []string{"uplink", "captive", "tunnel"} {
		fmt.Fprintf(w, "  %s\t%d\t%s\t%s\n", kind, s.OutageCount[kind],
			millis(s.OutageMs[kind]), millis(s.LongestOutages[kind]))
	}
	w.Flush()

	fmt.Println()
	fmt.Fprintln(w, "checks\tcount\tclean\tp50\tp95\tmax\tother verdicts")
	kinds := make([]string, 0, len(report.Probes))
	for kind := range report.Probes {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		stat := report.Probes[kind]
		clean := 0
		var other []string
		for verdict, count := range stat.Verdicts {
			switch verdict {
			case "online", "healthy", "accepted", "ack", "off":
				clean += count
			default:
				other = append(other, fmt.Sprintf("%s %d", verdict, count))
			}
		}
		sort.Strings(other)
		fmt.Fprintf(w, "  %s\t%d\t%.1f%%\t%s\t%s\t%s\t%s\n", kind, stat.Count,
			100*float64(clean)/float64(max(stat.Count, 1)),
			micros(stat.P50Us), micros(stat.P95Us), micros(stat.MaxUs), strings.Join(other, ", "))
	}
	w.Flush()

	if len(report.Outages) > 0 {
		fmt.Println("\noutages")
		for _, outage := range tail(report.Outages, 20) {
			length := "ongoing"
			if outage.EndedAt != 0 {
				length = millis(outage.EndedAt - outage.StartedAt)
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", stamp(outage.StartedAt), outage.Kind, length, outage.Cause)
		}
		w.Flush()
	}
	if len(report.Events) > 0 {
		fmt.Println("\nlink events")
		for _, event := range tail(report.Events, 25) {
			fmt.Fprintf(w, "  %s\t%s\t%s\n", stamp(event.At), event.Kind, event.Detail)
		}
		w.Flush()
	}
	if len(report.Failures) > 0 {
		fmt.Println("\nchecks that did not come back clean")
		for _, probe := range tail(report.Failures, 15) {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", stamp(probe.At), probe.Kind, probe.Verdict,
				micros(probe.LatencyUs), truncateText(probe.Detail, 70))
		}
		w.Flush()
	}

	if lines := radioJournal(ctx, report.Hours); len(lines) > 0 {
		fmt.Println("\nwifi disconnects in the journal")
		for _, line := range lines {
			fmt.Println("  " + line)
		}
	}
	return nil
}

// radioJournal pulls the supplicant's disconnect lines, which carry the
// 802.11 reason code nothing else surfaces.
func radioJournal(ctx context.Context, hours int) []string {
	output, err := exec.CommandContext(ctx, "journalctl", "--no-pager", "-o", "short-iso",
		"-u", "wpa_supplicant", "-u", "NetworkManager",
		"--since", fmt.Sprintf("-%dh", hours)).Output()
	if err != nil {
		return nil
	}
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "CTRL-EVENT-DISCONNECTED") ||
			strings.Contains(line, "CTRL-EVENT-BEACON-LOSS") ||
			strings.Contains(line, "deauthenticat") ||
			strings.Contains(line, "disassociat") {
			lines = append(lines, truncateText(line, 160))
		}
	}
	return tail(lines, 20)
}

func tail[T any](items []T, n int) []T {
	if len(items) > n {
		return items[len(items)-n:]
	}
	return items
}

func stamp(ms int64) string { return time.UnixMilli(ms).Format("Jan 02 15:04:05") }

func millis(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return (time.Duration(ms) * time.Millisecond).Round(100 * time.Millisecond).String()
}

func micros(us int64) string {
	if us == 0 {
		return "-"
	}
	return (time.Duration(us) * time.Microsecond).Round(100 * time.Microsecond).String()
}

func rate(bps int64) string {
	if bps <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d Mbps", bps/1_000_000)
}

func truncateText(value string, limit int) string {
	if len(value) > limit {
		return value[:limit] + "…"
	}
	return value
}

func mbit(bps int64) string {
	if bps <= 0 {
		return "link speed"
	}
	return fmt.Sprintf("%.1f Mbit/s", float64(bps)/1e6)
}
