#!/usr/bin/env bash
#
# Measure how much latency the uplink gains when it is busy.
#
# This exists because the obvious diagnosis is usually wrong here. Reading the
# qdisc on this router shows `backlog 0b 0p` and no AQM drops at all, which
# looks like proof that there is no bufferbloat — but the queues that matter
# are not the ones `tc` can see. Going out, packets sit in the wireless chip's
# own firmware, below the qdisc. Coming in, they sit in the campus access
# point, which belongs to somebody else. Neither shows up in a counter on this
# machine, so the only way to find them is to load the link and watch what
# happens to a latency probe.
#
# The probe is a TCP connect rather than a ping: this network drops ICMP to the
# internet outright, so `ping` measures nothing at all from here.
#
# Read the result as the difference, not the absolute numbers. A link whose
# idle p95 is 40 ms and whose loaded p95 is 60 ms has nothing worth shaping. A
# link that goes from 40 ms to 400 ms is spending a third of a second of
# somebody's interactive latency on somebody else's download, and shaping is
# the only thing that gets it back.
set -euo pipefail

HOST="${1:-pi}"
SAMPLES="${SAMPLES:-40}"

# Everything runs on the router in one session, because the router is the
# machine whose uplink is in question. Measuring from a LAN client would fold
# in the wireless hop between that client and its own access point, which is a
# different link with different problems; and splitting the work across
# several ssh invocations would put a handshake in the middle of a latency
# measurement.
ssh -o BatchMode=yes -o ConnectTimeout=10 "$HOST" \
	bash -s -- "$SAMPLES" <<'REMOTE'
set -uo pipefail

samples="$1"

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }

# The relay host doubles as the latency target: the router already holds a
# connection to it, its own round trip is small compared to anything worth
# finding, and it is reachable in both the tunnelled and native states this
# might be run in.
target=$(sudo sed -n 's/^[[:space:]]*host[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' \
	/etc/pi-router/router.toml | head -1)
if [ -z "$target" ]; then
	echo "could not read remote.relay.host from /etc/pi-router/router.toml" >&2
	exit 1
fi

# Failures are counted, not discarded.
#
# The first version of this only echoed successful connects, so a probe that
# gave up after three seconds vanished from the sample — which censors exactly
# the tail the whole exercise is looking for, and flatters a badly queued link
# by removing its worst moments from the average.
#
# A connect that never completes is the most severe result this can produce,
# not a missing one: under saturation the queue tail-drops the SYN, and the
# kernel then waits a full second before trying again.
probe() {
	local i start end
	for ((i = 0; i < samples; i++)); do
		start=$(date +%s%N)
		if timeout 3 bash -c "exec 3<>/dev/tcp/$target/22" 2>/dev/null; then
			end=$(date +%s%N)
			echo $(( (end - start) / 1000000 ))
		else
			# In band, not through a file on the side. The first attempt at
			# this wrote a counter for the reader to pick up, and the reader
			# is the other half of a pipeline — it read the file before the
			# writer had finished, and reported no failures for a run where a
			# fifth of the probes never completed.
			echo TIMEOUT
		fi
		sleep 0.25
	done
}

# Percentiles by nearest rank, which needs no interpolation and is honest
# about a small sample.
# A timeout sorts after every number, so it lands at the end of the sample and
# counts toward the percentiles as the worst result rather than disappearing
# from them.
report() {
	# Substituted before the sort, not after: `sort -n` reads a non-numeric
	# line as zero and files it at the *front*, which would put the worst
	# results where the best ones belong and quietly invert every percentile.
	awk '{ if ($0 == "TIMEOUT") print 3000, 1; else print $1 + 0, 0 }' \
		| sort -n \
		| awk -v label="$1" '
		{ v[++n] = $1; timeouts += $2 }
		END {
			if (n == 0) { printf "  %-8s no samples at all\n", label; exit }
			p50 = v[int((n + 1) * 0.50 + 0.5)]
			p95 = v[int((n + 1) * 0.95 + 0.5)]
			if (p50 == "") p50 = v[n]
			if (p95 == "") p95 = v[n]
			# Over half a second on a path whose idle round trip is tens of
			# milliseconds is a queue, not a round trip. Counting how often
			# that happens says more than a percentile does at this sample
			# size, where results come out either near-idle or near a second
			# with very little in between.
			for (i = 1; i <= n; i++) if (v[i] > 500) stalls++
			printf "  %-8s n=%-3d  p50=%4dms  p95=%4dms  max=%4dms  over-500ms=%2d/%d  timed-out=%d\n",
				label, n, p50, p95, v[n], stalls + 0, n, timeouts + 0
			print p50, stalls + 0, n > "/tmp/.bufferbloat-" label
		}'
}

say "Probing $target — idle"
probe | report idle

# A single stream, deliberately. The question is what one ordinary download
# does to everybody else's latency, not how the link behaves under a synthetic
# worst case nobody will ever produce.
#
# Requested in 50 MB chunks and repeated, because this endpoint quietly
# returns a single byte for requests much larger than that — which produced a
# beautifully clean "no bufferbloat" result the first time this was run, from
# a link that had been completely idle throughout.
uplink=$(sudo sed -n '/^\[uplink\]/,/^\[/p' /etc/pi-router/router.toml \
	| sed -n 's/^[[:space:]]*interface[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
[ -n "$uplink" ] || uplink=$(ip route show default | awk '{ print $5; exit }')

# Both directions, because they queue in different places and only one of them
# is anywhere this router can reach.
#
# Downloads queue in the campus access point, which belongs to somebody else;
# the only lever here is to drop arriving packets early enough that the far
# end slows down, which is indirect. Uploads queue in this machine's own
# wireless chip, below the qdisc — `tc` reports an empty backlog while the
# firmware holds a queue it cannot see. Testing only one direction and
# concluding "no bufferbloat" would miss whichever half is actually bad.
#
# Counted at the interface rather than from curl's own summary: the loader is
# killed mid-request, so curl never prints a summary at all, which reported
# zero bytes moved for a run whose latency had visibly doubled.
measure_loaded() {
	local label="$1" counter="$2" loader_cmd="$3"
	local before after moved

	before=$(cat "$counter" 2>/dev/null || echo 0)
	( while :; do eval "$loader_cmd" || break; done ) >/dev/null 2>&1 &
	local loader=$!
	sleep 2
	probe | report "$label"
	kill "$loader" 2>/dev/null
	wait "$loader" 2>/dev/null
	after=$(cat "$counter" 2>/dev/null || echo 0)

	moved=$(( after - before ))
	# A null result from a load that never happened looks exactly like a null
	# result from a link with no queue, and only one of those is worth acting
	# on.
	if [ "$moved" -lt 5000000 ]; then
		echo "  !! only $moved bytes moved — that run describes an idle link" >&2
		echo 0 > "/tmp/.bufferbloat-$label"
		return 1
	fi
	say "  moved $(( moved / 1000000 )) MB over $uplink"
}

# A single stream, deliberately. The question is what one ordinary transfer
# does to everybody else's latency, not how the link behaves under a synthetic
# worst case nobody will ever produce.
#
# Requested in 50 MB chunks and repeated, because this endpoint quietly
# returns a single byte for requests much larger than that — which produced a
# beautifully clean "no bufferbloat" result the first time this was run, from
# a link that had been completely idle throughout.
say "Probing $target — downloading"
measure_loaded down "/sys/class/net/$uplink/statistics/rx_bytes" \
	'curl -so /dev/null --max-time 40 "https://speed.cloudflare.com/__down?bytes=50000000"' || true

say "Probing $target — uploading"
measure_loaded up "/sys/class/net/$uplink/statistics/tx_bytes" \
	'head -c 50000000 /dev/zero | curl -so /dev/null --max-time 40 -T - "https://speed.cloudflare.com/__up"' || true

read -r idle_p50 _ _ < /tmp/.bufferbloat-idle 2>/dev/null || idle_p50=0
rm -f /tmp/.bufferbloat-idle

echo

# Judged on two numbers, not one.
#
# p95 alone is the wrong instrument here: at this sample size the loaded
# results come out either near idle or near a full second, with almost nothing
# between, so which side of a threshold p95 lands on depends on whether the
# fortieth sample happened to stall. Successive runs of this script called the
# same link "under control" and "SHAPE THIS" within ten minutes of each other.
#
# The typical case is the p50 shift — what everybody feels, all the time. The
# tail is the stall rate — how often somebody's new connection loses its SYN
# to a full queue and waits out a one-second retransmission. Shaping is
# justified by either being bad, and they are worth reading separately.
verdict() {
	local label="$1" file="$2" p50 stalls total shift
	if ! read -r p50 stalls total < "$file" 2>/dev/null; then
		printf '  %-12s no result\n' "$label"
		return
	fi
	rm -f "$file"
	shift=$(( p50 - idle_p50 ))

	printf '  %-12s typical %+4dms   stalled over 500ms on %d of %d probes\n' \
		"$label" "$shift" "$stalls" "$total"

	if [ "$stalls" -gt $(( total / 10 )) ] || [ "$shift" -gt 300 ]; then
		printf '  %-12s → shape it\n' ""
	elif [ "$stalls" -gt 0 ] || [ "$shift" -gt 50 ]; then
		printf '  %-12s → borderline; re-run a few times before deciding\n' ""
	else
		printf '  %-12s → under control, do not shape\n' ""
	fi
}
verdict downloading /tmp/.bufferbloat-down
verdict uploading /tmp/.bufferbloat-up

cat <<'GUIDE'

  A stall of roughly a second, or two, is the shape of a lost SYN rather than
  a long queue: the kernel's first retransmission waits one second and the
  next waits two. Under saturation that is the queue tail-dropping a new
  connection while a bulk transfer keeps its place — which is exactly what an
  AQM prevents, by signalling the bulk flow early instead.

  This link's condition varies a great deal between sessions. Run this several
  times across different times of day before committing to a shaper; a single
  run is not evidence either way.

  If it is warranted: `cake` on the uplink's egress for the upload direction,
  and through an IFB device for the download direction, both at about 85-90%
  of the rate this link actually achieves. Egress is the more reliable win —
  that queue is inside this machine's own wireless chip, where the kernel can
  displace it. The download queue is in the campus access point, and can only
  be influenced indirectly by dropping arrivals early.
GUIDE
REMOTE
