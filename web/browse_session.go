package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/smb"
)

// browseCookie names the cookie that identifies a visitor's credential
// session. It is separate from the console's session cookie because the two
// grant nothing in common: this one proves a visitor typed a file-server
// password, and confers no access to the router at all.
const browseCookie = "pi_router_browse"

// browseSessions holds visitors' own file-server credentials, in memory, for
// as long as they are browsing.
//
// The promise made on the sign-in dialog is that these are never written down
// anywhere, and this type is where that promise is kept. There is no database
// table, no file, no IPC method, and no log line: a credential enters through
// one HTTPS request body and leaves when it expires or the process restarts.
//
// The token in the cookie is not what is stored. Its SHA-256 is the map key,
// so a memory disclosure that leaks the keys of this map does not yield
// cookies that could be replayed — the same reasoning the console's own
// session table already uses.
type browseSessions struct {
	mu       sync.Mutex
	sessions map[string]*browseSession

	idle time.Duration
	max  time.Duration
	// limit bounds how many can be held at once, so an attacker cannot grow
	// this map without bound in a process running under MemoryMax.
	limit int
	now   func() time.Time
}

type browseSession struct {
	// host is the host the credentials were proved against. A credential
	// accepted by one file server is not thereby valid for another, and
	// carrying it across would send a password to a machine its owner never
	// chose to send it to.
	host    string
	cred    smb.Credential
	created time.Time
	seen    time.Time
}

func newBrowseSessions(idle, max time.Duration, limit int) *browseSessions {
	if idle <= 0 {
		idle = 30 * time.Minute
	}
	if max <= 0 {
		max = 8 * time.Hour
	}
	if limit <= 0 {
		limit = 256
	}
	return &browseSessions{
		sessions: map[string]*browseSession{},
		idle:     idle,
		max:      max,
		limit:    limit,
		now:      time.Now,
	}
}

// hashToken is the same construction the console's session store uses.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Create records a proved credential and returns the cookie token.
func (s *browseSessions) Create(host string, cred smb.Credential) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()

	// At the cap, drop the least recently used rather than refusing: a visitor
	// who cannot sign in has no way to understand why, while one whose old
	// session was reclaimed simply signs in again.
	for len(s.sessions) >= s.limit {
		var oldestKey string
		var oldest time.Time
		for key, session := range s.sessions {
			if oldestKey == "" || session.seen.Before(oldest) {
				oldestKey, oldest = key, session.seen
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.sessions, oldestKey)
	}

	now := s.now()
	s.sessions[hashToken(token)] = &browseSession{
		host:    host,
		cred:    cred,
		created: now,
		seen:    now,
	}
	return token, nil
}

// Lookup returns the credential held for a token and host, refreshing its idle
// deadline.
//
// The host must match the one the credential was proved against. Without that
// check, a visitor who signed in to one file server would silently have their
// password offered to every other configured host the moment they switched in
// the dropdown.
func (s *browseSessions) Lookup(token, host string) (smb.Credential, bool) {
	if token == "" {
		return smb.Credential{}, false
	}
	key := hashToken(token)

	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[key]
	if !ok {
		return smb.Credential{}, false
	}
	now := s.now()
	if s.expiredLocked(session, now) {
		delete(s.sessions, key)
		return smb.Credential{}, false
	}
	if session.host != host {
		return smb.Credential{}, false
	}
	session.seen = now
	return session.cred, true
}

// Forget drops a session immediately, which is what the "forget my
// credentials" control does.
func (s *browseSessions) Forget(token string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, hashToken(token))
}

// Sweep drops expired sessions. Driven by the caller's ticker.
func (s *browseSessions) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
}

func (s *browseSessions) sweepLocked() {
	now := s.now()
	for key, session := range s.sessions {
		if s.expiredLocked(session, now) {
			delete(s.sessions, key)
		}
	}
}

func (s *browseSessions) expiredLocked(session *browseSession, now time.Time) bool {
	return now.Sub(session.seen) >= s.idle || now.Sub(session.created) >= s.max
}

// Count returns how many sessions are held, for the operator's dashboard.
func (s *browseSessions) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}
