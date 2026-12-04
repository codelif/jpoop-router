package egress

// The ping relay's share of the routing: a mark the ruleset sets on client
// echo requests, and the table and rule that send marked packets to its
// device. Kept clear of the tproxy mark, which is matched exactly.
const (
	PingRelayMark     = 0x8
	PingRelayTable    = 102
	PingRelayPriority = 101
	PingRelayIface    = "pirelay0"
	// link-local and only ever on this device; masquerade needs some address
	// to rewrite to, and conntrack maps the replies back to the client
	PingRelayAddress = "169.254.77.1"
)
