// Command routerctl administers the router from the shell.
//
// It is the recovery path. Everything the console can do is available here,
// plus the operations the console deliberately cannot reach — convergence,
// firmware replacement, and database restore — which require root on the
// router itself rather than an authenticated web session.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/ipc"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

const usage = `routerctl — administer the router

Usage:
  routerctl [--config PATH] <command> [options]

Status and inspection
  status              Show a summary of the router's current state
  snapshot            Print the full state as JSON
  events [-n N]       Show recent events
  clients             List downstream devices
  scan                List visible access points

Control
  egress <mode>       Set egress mode: tunnelled | direct
  health              Run a health check now
  login               Re-authenticate the captive portal
  restart-tunnel      Restart the tunnel process

Configuration
  converge            Apply the site configuration to the system
  converge --dry-run  Show what convergence would change
  check               Validate the configuration and exit

Maintenance
  backup              Write a database backup
  migrate PATH        Import the previous implementation's database
  passwd              Set the administrator password

Firmware
  firmware status     Show managed firmware state
  firmware apply      Install replacement firmware and arm the rollback
  firmware confirm    Accept a pending firmware change
  firmware revert     Restore the distribution's firmware
  firmware check      Post-boot verdict: confirm, or revert and reboot

Options:
  --config PATH       Site configuration (default /etc/pi-router/router.toml)
  --secrets PATH      Secrets file, for checking a configuration before it ships
  --json              Machine-readable output where supported
  --version           Print the version and exit
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "routerctl:", err)
		os.Exit(1)
	}
}

type options struct {
	configPath string
	// secretsPath overrides paths.secrets, so a configuration can be checked
	// on the workstation that composed it — before it is shipped — rather
	// than only on the router where both files already live.
	secretsPath string
	jsonOut     bool
	args        []string
}

func run(argv []string) error {
	opts := options{configPath: "/etc/pi-router/router.toml"}

	// Hand-rolled rather than the flag package, so that flags may appear
	// before or after the subcommand — the way every other administrative
	// tool on the system behaves.
	var positional []string
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case "--config", "-c":
			if i+1 >= len(argv) {
				return errors.New("--config needs a path")
			}
			i++
			opts.configPath = argv[i]
		case "--secrets":
			if i+1 >= len(argv) {
				return errors.New("--secrets needs a path")
			}
			i++
			opts.secretsPath = argv[i]
		case "--json":
			opts.jsonOut = true
		case "--version", "-V":
			fmt.Printf("routerctl %s (%s, built %s)\n", version, commit, buildDate)
			return nil
		case "--help", "-h", "help":
			fmt.Print(usage)
			return nil
		default:
			positional = append(positional, argv[i])
		}
	}

	if len(positional) == 0 {
		fmt.Print(usage)
		return nil
	}
	opts.args = positional[1:]

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch positional[0] {
	case "status":
		return cmdStatus(ctx, opts)
	case "snapshot":
		return cmdSnapshot(ctx, opts)
	case "events":
		return cmdEvents(ctx, opts)
	case "clients":
		return cmdClients(ctx, opts)
	case "scan":
		return cmdScan(ctx, opts)
	case "diag":
		return cmdDiag(ctx, opts)
	case "egress":
		return cmdEgress(ctx, opts)
	case "health":
		return cmdSimple(ctx, opts, ipc.MethodRunHealth, "health check queued")
	case "login":
		return cmdSimple(ctx, opts, ipc.MethodCaptiveLogin, "captive login queued")
	case "restart-tunnel":
		return cmdSimple(ctx, opts, ipc.MethodRestartTunnel, "tunnel restarted")
	case "converge":
		return cmdConverge(ctx, opts)
	case "check":
		return cmdCheck(ctx, opts)
	case "backup":
		return cmdBackup(ctx, opts)
	case "migrate":
		return cmdMigrate(ctx, opts)
	case "passwd":
		return cmdPasswd(ctx, opts)
	case "firmware":
		return cmdFirmware(ctx, opts)
	default:
		return fmt.Errorf("unknown command %q; run `routerctl --help`", positional[0])
	}
}

// client connects to the daemon's control socket.
func client(opts options) (*ipc.Client, *config.Config, error) {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return nil, nil, err
	}
	who := "root"
	if name := os.Getenv("SUDO_USER"); name != "" {
		who = name
	}
	return ipc.NewClient(cfg.Paths.Socket).WithActor(who), cfg, nil
}

func cmdStatus(ctx context.Context, opts options) error {
	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var snapshot map[string]any
	if err := connection.Call(ctx, ipc.MethodSnapshot, nil, &snapshot); err != nil {
		return daemonError(err)
	}

	if opts.jsonOut {
		return printJSON(snapshot)
	}

	health, _ := snapshot["health"].(map[string]any)
	uplink, _ := snapshot["uplink"].(map[string]any)
	system, _ := snapshot["system"].(map[string]any)
	router, _ := snapshot["router"].(map[string]any)

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "router\t%v (%v)\n", str(router, "hostname"), str(router, "version"))
	fmt.Fprintf(w, "captive\t%s\n", onOff(boolean(health, "captive_online"), "online", "offline"))
	fmt.Fprintf(w, "egress\t%v requested, %v effective\n",
		str(health, "requested_mode"), str(health, "effective_mode"))

	if egressIP := str(health, "tunnel_egress"); egressIP != "" {
		fmt.Fprintf(w, "egress ip\t%s\n", egressIP)
	}
	fmt.Fprintf(w, "throughput\t%.0f kbps down / %.0f kbps up\n",
		number(health, "rx_bps")/1000, number(health, "tx_bps")/1000)

	if str(uplink, "ssid") != "" {
		fmt.Fprintf(w, "uplink\t%v ch %.0f, %.0f dBm\n",
			str(uplink, "ssid"), number(uplink, "channel"), number(uplink, "signal_dbm"))
	} else {
		fmt.Fprintf(w, "uplink\tnot associated\n")
	}

	fmt.Fprintf(w, "uptime\t%s\n", formatDuration(int64(number(system, "uptime"))))
	fmt.Fprintf(w, "temperature\t%.1f C\n", number(system, "temperature_mc")/1000)

	if clients, ok := snapshot["clients"].([]any); ok {
		online := 0
		for _, item := range clients {
			if entry, ok := item.(map[string]any); ok && boolean(entry, "online") {
				online++
			}
		}
		fmt.Fprintf(w, "clients\t%d online, %d seen\n", online, len(clients))
	}

	if services, ok := snapshot["services"].(map[string]any); ok {
		var failed []string
		for name, item := range services {
			if entry, ok := item.(map[string]any); ok && !boolean(entry, "active") {
				failed = append(failed, name)
			}
		}
		if len(failed) > 0 {
			fmt.Fprintf(w, "services\t%s not active\n", strings.Join(failed, ", "))
		} else {
			fmt.Fprintf(w, "services\tall active\n")
		}
	}
	return w.Flush()
}

func cmdSnapshot(ctx context.Context, opts options) error {
	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var snapshot json.RawMessage
	if err := connection.Call(ctx, ipc.MethodSnapshot, nil, &snapshot); err != nil {
		return daemonError(err)
	}
	var pretty any
	json.Unmarshal(snapshot, &pretty)
	return printJSON(pretty)
}

func cmdEvents(ctx context.Context, opts options) error {
	limit := 40
	for i, arg := range opts.args {
		if (arg == "-n" || arg == "--limit") && i+1 < len(opts.args) {
			fmt.Sscanf(opts.args[i+1], "%d", &limit)
		}
	}

	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var events []struct {
		CreatedAt int64  `json:"created_at"`
		Level     string `json:"level"`
		Component string `json:"component"`
		Message   string `json:"message"`
		Actor     string `json:"actor"`
	}
	err = connection.Call(ctx, ipc.MethodEvents, map[string]int{"limit": limit}, &events)
	if err != nil {
		return daemonError(err)
	}

	if opts.jsonOut {
		return printJSON(events)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	// Oldest first reads like a log, which is how this output is used.
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s",
			time.Unix(event.CreatedAt, 0).Format("Jan 02 15:04:05"),
			strings.ToUpper(event.Level), event.Component, event.Message)
		if event.Actor != "" {
			fmt.Fprintf(w, "\t(%s)", event.Actor)
		}
		fmt.Fprintln(w)
	}
	return w.Flush()
}

func cmdClients(ctx context.Context, opts options) error {
	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var clients []struct {
		MAC      string `json:"mac"`
		Hostname string `json:"hostname"`
		Label    string `json:"label"`
		IP       string `json:"ip"`
		RxBps    int64  `json:"rx_bps"`
		TxBps    int64  `json:"tx_bps"`
		TodayRx  int64  `json:"today_rx"`
		TodayTx  int64  `json:"today_tx"`
		Online   bool   `json:"online"`
	}
	if err := connection.Call(ctx, ipc.MethodClients, nil, &clients); err != nil {
		return daemonError(err)
	}

	if opts.jsonOut {
		return printJSON(clients)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "DEVICE\tADDRESS\tMAC\tDOWN\tUP\tTODAY")
	for _, c := range clients {
		name := c.Label
		if name == "" {
			name = c.Hostname
		}
		if name == "" {
			name = "unknown"
		}
		if !c.Online {
			name += " (offline)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			name, c.IP, c.MAC,
			formatBits(c.RxBps), formatBits(c.TxBps),
			formatBytes(c.TodayRx+c.TodayTx))
	}
	return w.Flush()
}

func cmdScan(ctx context.Context, opts options) error {
	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	var results []struct {
		SSID       string `json:"ssid"`
		BSSID      string `json:"bssid"`
		Channel    int    `json:"channel"`
		Band       string `json:"band"`
		SignalDBm  int    `json:"signal_dbm"`
		Associated bool   `json:"associated"`
		RSN        bool   `json:"rsn"`
	}
	if err := connection.Call(ctx, ipc.MethodScan, nil, &results); err != nil {
		return daemonError(err)
	}

	if opts.jsonOut {
		return printJSON(results)
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SSID\tBSSID\tCH\tBAND\tSIGNAL\tSECURITY")
	for _, ap := range results {
		name := ap.SSID
		if name == "" {
			name = "(hidden)"
		}
		if ap.Associated {
			name += " *"
		}
		security := "none or WEP"
		if ap.RSN {
			security = "WPA2/3"
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%d dBm\t%s\n",
			name, ap.BSSID, ap.Channel, ap.Band, ap.SignalDBm, security)
	}
	return w.Flush()
}

func cmdEgress(ctx context.Context, opts options) error {
	if len(opts.args) == 0 {
		return errors.New("egress needs a mode: tunnelled or direct")
	}

	// Accept the user-facing words and the configuration's own values, since
	// both appear in documentation and in the console.
	var mode string
	switch opts.args[0] {
	case "tunnelled", "tunneled", "xray", "auto":
		mode = "xray"
	case "direct", "native":
		mode = "native"
	default:
		return fmt.Errorf("unknown mode %q; use tunnelled or direct", opts.args[0])
	}

	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	err = connection.Call(ctx, ipc.MethodSetEgressMode, map[string]string{"mode": mode}, nil)
	if err != nil {
		return daemonError(err)
	}
	fmt.Printf("egress mode set to %s\n", opts.args[0])
	return nil
}

func cmdSimple(ctx context.Context, opts options, method, message string) error {
	connection, _, err := client(opts)
	if err != nil {
		return err
	}
	defer connection.Close()

	if err := connection.Call(ctx, method, nil, nil); err != nil {
		return daemonError(err)
	}
	fmt.Println(message)
	return nil
}

func cmdCheck(ctx context.Context, opts options) error {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}
	fmt.Printf("configuration %s is valid\n", opts.configPath)

	secretsPath := cfg.Paths.Secrets
	if opts.secretsPath != "" {
		secretsPath = opts.secretsPath
	}
	secrets, err := config.LoadSecrets(secretsPath)
	if err != nil {
		fmt.Printf("warning: secrets are unavailable: %v\n", err)
		return nil
	}
	if missing := cfg.Missing(secrets); len(missing) > 0 {
		return fmt.Errorf("these secrets are referenced but not defined: %s",
			strings.Join(missing, ", "))
	}
	fmt.Println("every referenced secret is defined")
	return nil
}

// daemonError renders a control-socket failure with a next step.
func daemonError(err error) error {
	var coded *ipc.Error
	if errors.As(err, &coded) {
		return errors.New(coded.Message)
	}
	return fmt.Errorf("%w\n\nIs routerd running? Try: systemctl status routerd", err)
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	value, _ := m[key].(string)
	return value
}

func number(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	value, _ := m[key].(float64)
	return value
}

func boolean(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	value, _ := m[key].(bool)
	return value
}

func onOff(value bool, yes, no string) string {
	if value {
		return yes
	}
	return no
}

func formatDuration(seconds int64) string {
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	minutes := (seconds % 3600) / 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

func formatBytes(value int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB"}
	amount := float64(value)
	index := 0
	for amount >= 1000 && index < len(units)-1 {
		amount /= 1000
		index++
	}
	if index == 0 {
		return fmt.Sprintf("%d B", value)
	}
	return fmt.Sprintf("%.1f %s", amount, units[index])
}

func formatBits(value int64) string {
	if value < 1000 {
		return "—"
	}
	units := []string{"bps", "kbps", "Mbps", "Gbps"}
	amount := float64(value)
	index := 0
	for amount >= 1000 && index < len(units)-1 {
		amount /= 1000
		index++
	}
	return fmt.Sprintf("%.1f %s", amount, units[index])
}
