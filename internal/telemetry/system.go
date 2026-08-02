// Package telemetry reads the router's live state directly from the kernel.
//
// Everything here replaces a subprocess the previous implementation forked on
// every health cycle. At a thirty-second cadence that was roughly three
// thousand process spawns a day for information the kernel will hand over
// through netlink or a sysfs read in microseconds.
package telemetry

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// System is a snapshot of host health.
type System struct {
	Uptime        time.Duration `json:"-"`
	UptimeSeconds int64         `json:"uptime"`
	// TemperatureMC is millidegrees Celsius. Integers avoid float noise in
	// the JSON API and the sparkline history.
	TemperatureMC int64      `json:"temperature_mc"`
	Load          [3]float64 `json:"load"`
	MemoryTotal   int64      `json:"memory_total"`
	MemoryUsed    int64      `json:"memory_used"`
	DiskTotal     int64      `json:"disk_total"`
	DiskUsed      int64      `json:"disk_used"`
	BootID        string     `json:"boot_id"`
	Hostname      string     `json:"hostname"`
	KernelVersion string     `json:"kernel_version"`
	Model         string     `json:"model"`
}

// thermalCandidates are searched in order for a CPU temperature. Boards differ
// in which thermal zone is the SoC, so probe rather than hardcode zone 0.
var thermalCandidates = []string{
	"/sys/class/thermal/thermal_zone0/temp",
	"/sys/class/hwmon/hwmon0/temp1_input",
}

// ReadSystem collects host telemetry.
//
// Individual readings are best-effort: a board without a thermal zone should
// still report uptime and load rather than failing the whole snapshot.
func ReadSystem(root string) System {
	var system System

	if uptime, err := readUptime(root); err == nil {
		system.Uptime = uptime
		system.UptimeSeconds = int64(uptime.Seconds())
	}
	system.TemperatureMC = readTemperature(root)
	system.Load = readLoad(root)
	system.MemoryTotal, system.MemoryUsed = readMemory(root)
	system.DiskTotal, system.DiskUsed = readDisk("/")
	system.BootID, _ = ReadBootID(root)
	system.Hostname, _ = os.Hostname()
	system.KernelVersion = strings.TrimSpace(readFile(root + "/proc/sys/kernel/osrelease"))
	system.Model = readModel(root)

	return system
}

// ReadBootID returns an identifier unique to the running kernel.
//
// Interface byte counters restart at zero across a reboot, so a delta computed
// against a reading from a previous boot is meaningless. Recording which boot
// a counter reading came from is what makes that detectable.
func ReadBootID(root string) (string, error) {
	value := strings.TrimSpace(readFile(root + "/proc/sys/kernel/random/boot_id"))
	if value == "" {
		return "", errors.New("telemetry: boot id is unavailable")
	}
	return value, nil
}

func readUptime(root string) (time.Duration, error) {
	fields := strings.Fields(readFile(root + "/proc/uptime"))
	if len(fields) == 0 {
		return 0, errors.New("telemetry: /proc/uptime is empty")
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func readTemperature(root string) int64 {
	for _, candidate := range thermalCandidates {
		raw := strings.TrimSpace(readFile(root + candidate))
		if raw == "" {
			continue
		}
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			continue
		}
		// Some drivers report degrees, others millidegrees. Anything under
		// 200 cannot be millidegrees for a running board.
		if value < 200 {
			value *= 1000
		}
		return value
	}
	return 0
}

func readLoad(root string) [3]float64 {
	var load [3]float64
	fields := strings.Fields(readFile(root + "/proc/loadavg"))
	for i := range min(len(fields), 3) {
		load[i], _ = strconv.ParseFloat(fields[i], 64)
	}
	return load
}

// readMemory reports total and used bytes.
//
// "Used" is derived from MemAvailable rather than MemFree: on a router most of
// free memory is reclaimable page cache, and reporting MemFree would show a
// 1.8 GiB board as permanently near capacity.
func readMemory(root string) (total, used int64) {
	file, err := os.Open(root + "/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer file.Close()

	var available int64
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		value *= 1024 // /proc/meminfo reports kibibytes
		switch fields[0] {
		case "MemTotal:":
			total = value
		case "MemAvailable:":
			available = value
		}
		if total > 0 && available > 0 {
			break
		}
	}
	return total, max(total-available, 0)
}

func readDisk(path string) (total, used int64) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0
	}
	blockSize := int64(stat.Bsize)
	total = int64(stat.Blocks) * blockSize
	// Available, not Free: the difference is the root-reserved portion, which
	// is not usable capacity from an operator's point of view.
	used = total - int64(stat.Bavail)*blockSize
	return total, used
}

func readModel(root string) string {
	// The device tree names the board on ARM; x86 has no equivalent here and
	// simply reports nothing.
	model := readFile(root + "/proc/device-tree/model")
	// Device tree strings are NUL-terminated.
	model = strings.TrimRight(model, "\x00")
	return strings.TrimSpace(model)
}

func readFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// FormatTemperature renders millidegrees for display.
func FormatTemperature(milliCelsius int64) string {
	if milliCelsius == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.1f°C", float64(milliCelsius)/1000)
}
