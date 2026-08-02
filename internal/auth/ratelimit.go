package auth

import (
	"math"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

// Limiter throttles login attempts.
//
// The obvious design — count failures per source address and refuse further
// attempts past a threshold — is actively harmful for this router. The console
// is reachable through a relay, so every remote request arrives from the same
// source address. A per-address lockout therefore lets anyone on the internet
// lock the operator out of their own router with five wrong guesses, turning a
// brute-force defence into a denial of service.
//
// Instead this imposes *delay* rather than refusal. Attempts are still cheap
// for a legitimate operator who mistypes a password, while an attacker's
// thousandth guess costs seconds. The password itself is protected by argon2id,
// so the delay is defence in depth rather than the only barrier.
type Limiter struct {
	mu sync.Mutex

	perSource map[string]*bucket
	global    bucket

	perSourceBurst  int
	perSourceWindow time.Duration
	globalBurst     int
	globalWindow    time.Duration
	maxDelay        time.Duration

	now func() time.Time
}

type bucket struct {
	failures []time.Time
}

// NewLimiter builds a limiter from configuration.
func NewLimiter(cfg config.RateLimitConfig) *Limiter {
	limiter := &Limiter{
		perSource:       map[string]*bucket{},
		perSourceBurst:  cfg.PerSourceBurst,
		perSourceWindow: cfg.PerSourceWindow.Or(5 * time.Minute),
		globalBurst:     cfg.GlobalBurst,
		globalWindow:    cfg.GlobalWindow.Or(5 * time.Minute),
		maxDelay:        cfg.MaxDelay.Or(10 * time.Second),
		now:             time.Now,
	}
	if limiter.perSourceBurst <= 0 {
		limiter.perSourceBurst = 5
	}
	if limiter.globalBurst <= 0 {
		limiter.globalBurst = 60
	}
	return limiter
}

// Delay reports how long a login attempt from source should be held before it
// is evaluated. Zero means proceed immediately.
func (l *Limiter) Delay(source string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	sourceFailures := l.countLocked(l.bucketFor(source), now, l.perSourceWindow)
	globalFailures := l.countLocked(&l.global, now, l.globalWindow)

	// Take the harsher of the two. The per-source budget catches a single
	// determined client; the global one catches a distributed attempt, and
	// also covers the relay case where every remote client shares an address.
	delay := max(
		backoffFor(sourceFailures, l.perSourceBurst),
		backoffFor(globalFailures, l.globalBurst),
	)
	return min(delay, l.maxDelay)
}

// backoffFor turns a failure count into a delay, doubling past the burst
// allowance so an operator who mistypes twice is never inconvenienced.
func backoffFor(failures, burst int) time.Duration {
	if failures < burst {
		return 0
	}
	excess := failures - burst + 1
	seconds := math.Pow(2, float64(min(excess, 10)))
	return time.Duration(seconds) * 100 * time.Millisecond
}

// RecordFailure notes a failed attempt.
func (l *Limiter) RecordFailure(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	sourceBucket := l.bucketFor(source)
	sourceBucket.failures = append(sourceBucket.failures, now)
	l.global.failures = append(l.global.failures, now)

	// Bound memory: a sustained attack must not turn the failure log into an
	// allocation channel.
	const maxTracked = 4096
	if len(l.global.failures) > maxTracked {
		l.global.failures = l.global.failures[len(l.global.failures)-maxTracked:]
	}
	if len(sourceBucket.failures) > 256 {
		sourceBucket.failures = sourceBucket.failures[len(sourceBucket.failures)-256:]
	}
	if len(l.perSource) > 8192 {
		// Forget the least useful state wholesale rather than growing without
		// limit; the global budget still applies.
		l.perSource = map[string]*bucket{source: sourceBucket}
	}
}

// RecordSuccess clears a source's failure history.
func (l *Limiter) RecordSuccess(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.perSource, source)
	// The global counter is deliberately not cleared: one successful login
	// does not mean the other 900 attempts were legitimate.
}

func (l *Limiter) bucketFor(source string) *bucket {
	existing, ok := l.perSource[source]
	if !ok {
		existing = &bucket{}
		l.perSource[source] = existing
	}
	return existing
}

// countLocked prunes expired failures and returns how many remain.
func (l *Limiter) countLocked(b *bucket, now time.Time, window time.Duration) int {
	cutoff := now.Add(-window)
	keep := b.failures[:0]
	for _, at := range b.failures {
		if at.After(cutoff) {
			keep = append(keep, at)
		}
	}
	b.failures = keep
	return len(keep)
}

// Stats reports current pressure, for the console's security panel.
func (l *Limiter) Stats() (perSourceTracked, globalFailures int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.perSource), l.countLocked(&l.global, l.now(), l.globalWindow)
}
