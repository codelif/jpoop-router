package telemetry

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Lease is one DHCP lease.
type Lease struct {
	ExpiresAt int64
	MAC       string
	IP        string
	Hostname  string
	ClientID  string
}

// ReadLeases parses a dnsmasq lease file.
//
// The format is one lease per line:
//
//	<expiry unix> <mac> <ip> <hostname> <client-id>
//
// A hostname of "*" means the client did not supply one.
func ReadLeases(path string) ([]Lease, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var leases []Lease
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		expiry, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		lease := Lease{
			ExpiresAt: expiry,
			MAC:       strings.ToLower(fields[1]),
			IP:        fields[2],
			Hostname:  fields[3],
		}
		if lease.Hostname == "*" {
			lease.Hostname = ""
		}
		if len(fields) >= 5 {
			lease.ClientID = fields[4]
		}
		leases = append(leases, lease)
	}
	return leases, scanner.Err()
}

// LeaseWatcher reports lease-file changes as they happen.
//
// Polling the file on the health cycle would mean a device appears in the
// console up to thirty seconds after it joins. Watching costs one file
// descriptor and reports the change immediately.
type LeaseWatcher struct {
	path    string
	watcher *fsnotify.Watcher
	Changes chan []Lease
	done    chan struct{}
}

// NewLeaseWatcher starts watching a lease file.
//
// The watch is placed on the containing directory, not the file: dnsmasq
// rewrites leases by writing a temporary file and renaming it over the
// original, which destroys any inode-based watch on the first update.
func NewLeaseWatcher(path string) (*LeaseWatcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	directory := path[:strings.LastIndex(path, "/")+1]
	if directory == "" {
		directory = "."
	}
	if err := watcher.Add(directory); err != nil {
		watcher.Close()
		return nil, err
	}

	lw := &LeaseWatcher{
		path:    path,
		watcher: watcher,
		Changes: make(chan []Lease, 1),
		done:    make(chan struct{}),
	}
	go lw.run()
	return lw, nil
}

func (w *LeaseWatcher) run() {
	defer close(w.Changes)

	// Rewrites arrive as a burst of create/rename/write events. Debouncing
	// collapses them into one parse of the finished file.
	var timer *time.Timer
	var timerC <-chan time.Time

	emit := func() {
		leases, err := ReadLeases(w.path)
		if err != nil {
			return
		}
		select {
		case w.Changes <- leases:
		default:
			// A reader that has not kept up will pick up the next update;
			// leases are a snapshot, so dropping a stale one loses nothing.
		}
	}

	// Emit the current contents immediately so a caller does not have to wait
	// for the first change to learn who is connected.
	emit()

	for {
		select {
		case <-w.done:
			if timer != nil {
				timer.Stop()
			}
			return

		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			if !strings.HasSuffix(event.Name, w.path[strings.LastIndex(w.path, "/")+1:]) {
				continue
			}
			if timer == nil {
				timer = time.NewTimer(150 * time.Millisecond)
			} else {
				timer.Reset(150 * time.Millisecond)
			}
			timerC = timer.C

		case <-timerC:
			timerC = nil
			emit()

		case _, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

// Close stops the watcher.
func (w *LeaseWatcher) Close() error {
	select {
	case <-w.done:
	default:
		close(w.done)
	}
	return w.watcher.Close()
}
