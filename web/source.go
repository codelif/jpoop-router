package web

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/codelif/pi-router/internal/config"
)

// sourceClassifier decides whether a request came directly from the LAN or
// through the remote relay. It deliberately uses only the socket peer.
type sourceClassifier struct {
	lan  netip.Prefix
	self netip.Addr
}

func newSourceClassifier(cfg *config.Config) sourceClassifier {
	return sourceClassifier{
		lan:  cfg.Downstream.Prefix(),
		self: cfg.Downstream.Address(),
	}
}

func (c sourceClassifier) relayed(r *http.Request) bool {
	addr, err := netip.ParseAddr(c.address(r))
	if err != nil || !c.lan.IsValid() {
		// Unparseable means it did not come from the LAN in any form this router
		// understands, so fail towards the metered path.
		return true
	}
	// The reverse SSH forward connects back to the console from the router's
	// own LAN address. No genuine downstream client can hold that address.
	if c.self.IsValid() && addr == c.self {
		return true
	}
	return !c.lan.Contains(addr)
}

func (c sourceClassifier) address(r *http.Request) string {
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		if index := strings.LastIndex(r.RemoteAddr, ":"); index > 0 {
			return r.RemoteAddr[:index]
		}
		return r.RemoteAddr
	}
	return addrPort.Addr().Unmap().String()
}
