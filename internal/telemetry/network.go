package telemetry

import (
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/jsimonetti/rtnetlink/v2"
	"github.com/mdlayher/wifi"
	"golang.org/x/sys/unix"
)

// LinkCounters is an interface's cumulative byte and packet counters.
type LinkCounters struct {
	Name      string `json:"name"`
	Index     int    `json:"index"`
	RxBytes   int64  `json:"rx_bytes"`
	TxBytes   int64  `json:"tx_bytes"`
	RxPackets int64  `json:"rx_packets"`
	TxPackets int64  `json:"tx_packets"`
	RxErrors  int64  `json:"rx_errors"`
	TxErrors  int64  `json:"tx_errors"`
	RxDropped int64  `json:"rx_dropped"`
	TxDropped int64  `json:"tx_dropped"`
	Up        bool   `json:"up"`
	MTU       int    `json:"mtu"`
	Address   string `json:"address,omitempty"`
}

// LinkReader reads interface statistics over rtnetlink.
//
// The connection is held open across reads. Netlink sockets are cheap but not
// free, and this is on a one-second path.
type LinkReader struct {
	mu   sync.Mutex
	conn *rtnetlink.Conn
}

// NewLinkReader dials rtnetlink.
func NewLinkReader() (*LinkReader, error) {
	conn, err := rtnetlink.Dial(nil)
	if err != nil {
		return nil, fmt.Errorf("telemetry: rtnetlink: %w", err)
	}
	return &LinkReader{conn: conn}, nil
}

// Close releases the netlink socket.
func (r *LinkReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn == nil {
		return nil
	}
	err := r.conn.Close()
	r.conn = nil
	return err
}

// ErrNoInterface means the named interface does not exist.
var ErrNoInterface = errors.New("telemetry: interface not found")

// Counters reads one interface's statistics by name.
func (r *LinkReader) Counters(name string) (LinkCounters, error) {
	links, err := r.All()
	if err != nil {
		return LinkCounters{}, err
	}
	if link, ok := links[name]; ok {
		return link, nil
	}
	return LinkCounters{}, fmt.Errorf("%w: %s", ErrNoInterface, name)
}

// All reads every interface's statistics in one netlink round trip.
//
// Fetching them together matters: the daemon wants both the uplink and the
// downstream interface each tick, and a dump costs the same as a single get.
func (r *LinkReader) All() (map[string]LinkCounters, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn == nil {
		return nil, errors.New("telemetry: link reader is closed")
	}

	messages, err := r.conn.Link.List()
	if err != nil {
		return nil, fmt.Errorf("telemetry: listing links: %w", err)
	}

	links := make(map[string]LinkCounters, len(messages))
	for _, message := range messages {
		attributes := message.Attributes
		if attributes == nil || attributes.Name == "" {
			continue
		}
		counters := LinkCounters{
			Name:  attributes.Name,
			Index: int(message.Index),
			MTU:   int(attributes.MTU),
			Up:    attributes.OperationalState == rtnetlink.OperStateUp,
		}
		if attributes.Address != nil {
			counters.Address = attributes.Address.String()
		}
		// Prefer the 64-bit statistics; the 32-bit ones wrap after 4 GiB,
		// which on a router is a matter of hours.
		if stats := attributes.Stats64; stats != nil {
			counters.RxBytes = int64(stats.RXBytes)
			counters.TxBytes = int64(stats.TXBytes)
			counters.RxPackets = int64(stats.RXPackets)
			counters.TxPackets = int64(stats.TXPackets)
			counters.RxErrors = int64(stats.RXErrors)
			counters.TxErrors = int64(stats.TXErrors)
			counters.RxDropped = int64(stats.RXDropped)
			counters.TxDropped = int64(stats.TXDropped)
		} else if stats := attributes.Stats; stats != nil {
			counters.RxBytes = int64(stats.RXBytes)
			counters.TxBytes = int64(stats.TXBytes)
			counters.RxPackets = int64(stats.RXPackets)
			counters.TxPackets = int64(stats.TXPackets)
		}
		links[attributes.Name] = counters
	}
	return links, nil
}

// Addresses returns the IPv4 addresses configured on an interface.
func Addresses(name string) []string {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, addr := range addrs {
		if prefix, ok := addr.(*net.IPNet); ok && prefix.IP.To4() != nil {
			out = append(out, prefix.String())
		}
	}
	return out
}

// Wireless describes the uplink radio's current association.
type Wireless struct {
	Interface string `json:"interface"`
	Connected bool   `json:"connected"`
	SSID      string `json:"ssid,omitempty"`
	BSSID     string `json:"bssid,omitempty"`
	// FrequencyMHz identifies the channel in use. On this deployment it is
	// the difference between a usable uplink and a crawling one, so it is
	// surfaced rather than buried.
	FrequencyMHz  int    `json:"frequency_mhz,omitempty"`
	Channel       int    `json:"channel,omitempty"`
	Band          string `json:"band,omitempty"`
	SignalDBm     int    `json:"signal_dbm,omitempty"`
	SignalAvgDBm  int    `json:"signal_avg_dbm,omitempty"`
	RxBitrateBps  int    `json:"rx_bitrate_bps,omitempty"`
	TxBitrateBps  int    `json:"tx_bitrate_bps,omitempty"`
	ConnectedFor  int64  `json:"connected_for,omitempty"`
	TransmitRetry int    `json:"transmit_retries,omitempty"`
	BeaconLoss    int    `json:"beacon_loss,omitempty"`
	Address       string `json:"address,omitempty"`
}

// WirelessReader reads radio state over nl80211.
//
// This replaces parsing the output of `iw dev <if> link`. Beyond the cost of
// the fork, that path depended on `iw` resolving on PATH — it lives in
// /usr/sbin, so it worked under systemd and failed from an ordinary shell.
type WirelessReader struct {
	mu     sync.Mutex
	client *wifi.Client
}

// NewWirelessReader opens an nl80211 connection.
func NewWirelessReader() (*WirelessReader, error) {
	client, err := wifi.New()
	if err != nil {
		return nil, fmt.Errorf("telemetry: nl80211: %w", err)
	}
	return &WirelessReader{client: client}, nil
}

// Close releases the nl80211 connection.
func (r *WirelessReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return nil
	}
	err := r.client.Close()
	r.client = nil
	return err
}

// Read reports the named interface's association state.
func (r *WirelessReader) Read(name string) (Wireless, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return Wireless{}, errors.New("telemetry: wireless reader is closed")
	}

	state := Wireless{Interface: name}

	interfaces, err := r.client.Interfaces()
	if err != nil {
		return state, fmt.Errorf("telemetry: listing wireless interfaces: %w", err)
	}
	var target *wifi.Interface
	for _, candidate := range interfaces {
		if candidate.Name == name {
			target = candidate
			break
		}
	}
	if target == nil {
		return state, fmt.Errorf("%w: %s", ErrNoInterface, name)
	}

	state.FrequencyMHz = target.Frequency
	state.Channel = ChannelForFrequency(target.Frequency)
	state.Band = BandForFrequency(target.Frequency)

	// A BSS lookup fails when the radio is not associated, which is a normal
	// state during a roam, not an error worth propagating.
	if bss, err := r.client.BSS(target); err == nil && bss != nil {
		state.SSID = bss.SSID
		if bss.BSSID != nil {
			state.BSSID = bss.BSSID.String()
		}
		state.Connected = bss.Status == wifi.BSSStatusAssociated ||
			bss.Status == wifi.BSSStatusAuthenticated
		if bss.Frequency > 0 {
			state.FrequencyMHz = bss.Frequency
			state.Channel = ChannelForFrequency(bss.Frequency)
			state.Band = BandForFrequency(bss.Frequency)
		}
	}

	// Station info is the association with the access point: in client mode
	// there is exactly one, and it carries the signal and rate figures.
	if stations, err := r.client.StationInfo(target); err == nil && len(stations) > 0 {
		station := stations[0]
		state.SignalDBm = station.Signal
		state.SignalAvgDBm = station.SignalAverage
		state.RxBitrateBps = station.ReceiveBitrate
		state.TxBitrateBps = station.TransmitBitrate
		state.ConnectedFor = int64(station.Connected.Seconds())
		state.TransmitRetry = station.TransmitRetries
		state.BeaconLoss = station.BeaconLoss
		state.Connected = true
	}

	if addresses := Addresses(name); len(addresses) > 0 {
		state.Address = addresses[0]
	}
	return state, nil
}

// ScanResult is one access point seen during a site survey.
type ScanResult struct {
	SSID         string `json:"ssid"`
	BSSID        string `json:"bssid"`
	FrequencyMHz int    `json:"frequency_mhz"`
	Channel      int    `json:"channel"`
	Band         string `json:"band"`
	SignalDBm    int    `json:"signal_dbm"`
	Associated   bool   `json:"associated"`
	// RSN reports whether the network advertises WPA2/WPA3. It is not a
	// general "is this secured" flag: WEP and open networks both lack an RSN
	// element and are indistinguishable here, so a WEP access point reports
	// false. The console labels this "WPA2/3" rather than "secured".
	RSN bool `json:"rsn"`
}

// Scan returns the access points currently visible to the interface.
//
// This reads the kernel's existing scan cache rather than triggering a fresh
// survey: an active scan takes the radio off-channel for a second or more,
// which on the uplink interface means dropping every packet in flight.
func (r *WirelessReader) Scan(name string) ([]ScanResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return nil, errors.New("telemetry: wireless reader is closed")
	}

	interfaces, err := r.client.Interfaces()
	if err != nil {
		return nil, err
	}
	var target *wifi.Interface
	for _, candidate := range interfaces {
		if candidate.Name == name {
			target = candidate
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoInterface, name)
	}

	points, err := r.client.AccessPoints(target)
	if err != nil {
		return nil, fmt.Errorf("telemetry: scan: %w", err)
	}

	results := make([]ScanResult, 0, len(points))
	for _, point := range points {
		result := ScanResult{
			SSID:         point.SSID,
			FrequencyMHz: point.Frequency,
			Channel:      ChannelForFrequency(point.Frequency),
			Band:         BandForFrequency(point.Frequency),
			// nl80211 reports scan signal in mBm.
			SignalDBm:  int(point.Signal / 100),
			Associated: point.Status == wifi.BSSStatusAssociated,
			RSN:        point.RSN.IsInitialized(),
		}
		if point.BSSID != nil {
			result.BSSID = point.BSSID.String()
		}
		results = append(results, result)
	}
	return results, nil
}

// ChannelForFrequency converts a centre frequency in MHz to a channel number.
func ChannelForFrequency(mhz int) int {
	switch {
	case mhz == 2484:
		return 14 // channel 14 breaks the 2.4 GHz pattern
	case mhz >= 2412 && mhz <= 2472:
		return (mhz - 2407) / 5
	case mhz >= 5160 && mhz <= 5885:
		return (mhz - 5000) / 5
	case mhz >= 5955 && mhz <= 7115:
		return (mhz - 5950) / 5 // 6 GHz
	default:
		return 0
	}
}

// BandForFrequency names the band a frequency falls in.
func BandForFrequency(mhz int) string {
	switch {
	case mhz >= 2400 && mhz < 2500:
		return "2.4 GHz"
	case mhz >= 5000 && mhz < 5900:
		return "5 GHz"
	case mhz >= 5900 && mhz < 7200:
		return "6 GHz"
	default:
		return ""
	}
}

// Readiness is whether an interface can actually carry traffic: carrier alone
// is not enough, since a link that has just associated has no address yet and
// every dial out of it fails with "network is unreachable".
type Readiness struct {
	Up      bool   `json:"up"`
	Address string `json:"address,omitempty"`
	Gateway string `json:"gateway,omitempty"`
}

// Ready reports whether the interface has carrier, an address and a default
// route.
func (r Readiness) Ready() bool { return r.Up && r.Address != "" && r.Gateway != "" }

// Readiness reads the named interface's state in three dumps over the shared
// connection.
func (r *LinkReader) Readiness(name string) (Readiness, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn == nil {
		return Readiness{}, errors.New("telemetry: link reader is closed")
	}

	links, err := r.conn.Link.List()
	if err != nil {
		return Readiness{}, fmt.Errorf("telemetry: listing links: %w", err)
	}
	var (
		index uint32
		state Readiness
	)
	for _, link := range links {
		if link.Attributes != nil && link.Attributes.Name == name {
			index = link.Index
			state.Up = link.Attributes.OperationalState == rtnetlink.OperStateUp
			break
		}
	}
	if index == 0 {
		return Readiness{}, fmt.Errorf("%w: %s", ErrNoInterface, name)
	}

	addresses, err := r.conn.Address.List()
	if err != nil {
		return state, fmt.Errorf("telemetry: listing addresses: %w", err)
	}
	for _, address := range addresses {
		if address.Index == index && address.Family == unix.AF_INET &&
			address.Attributes != nil && address.Attributes.Address != nil {
			state.Address = address.Attributes.Address.String()
			break
		}
	}

	routes, err := r.conn.Route.List()
	if err != nil {
		return state, fmt.Errorf("telemetry: listing routes: %w", err)
	}
	for _, route := range routes {
		if route.Family == unix.AF_INET && route.DstLength == 0 &&
			route.Table == unix.RT_TABLE_MAIN &&
			route.Attributes.OutIface == index && route.Attributes.Gateway != nil {
			state.Gateway = route.Attributes.Gateway.String()
			break
		}
	}
	return state, nil
}
