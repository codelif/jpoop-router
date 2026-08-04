package smb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	smb2 "github.com/cloudsoda/go-smb2"
)

// Client is a pooled, read-only SMB backend.
//
// The pool is the reason this is worth writing rather than dialling per
// request. An SMB2 session costs a TCP handshake, a protocol negotiation, and
// an NTLM exchange — four round trips before a single byte of a directory is
// read. Over a campus wireless uplink that is most of a second, paid again on
// every click. Holding the session open across requests turns browsing from
// something that feels broken into something that feels local.
type Client struct {
	opts ClientOptions
	log  *slog.Logger

	mu       sync.Mutex
	sessions map[string]*pooled
	closed   bool
}

// ClientOptions tunes dialling and pooling.
type ClientOptions struct {
	// DialTimeout bounds the TCP connect and session setup.
	DialTimeout time.Duration
	// IdleTimeout is how long an unused session is kept before being closed.
	IdleTimeout time.Duration
	// MaxSessions caps concurrently held sessions across all hosts and
	// credentials. Each one is a socket and a chunk of the console's bounded
	// memory, and the process runs under MemoryMax.
	MaxSessions int
	Logger      *slog.Logger
}

func (o ClientOptions) withDefaults() ClientOptions {
	if o.DialTimeout <= 0 {
		o.DialTimeout = 10 * time.Second
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 2 * time.Minute
	}
	if o.MaxSessions <= 0 {
		o.MaxSessions = 16
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// pooled is one live SMB session and the shares mounted on it.
type pooled struct {
	key     string
	account string

	session *smb2.Session

	// mounts guards the share cache. Mounting is a round trip, so it happens
	// without the Client's lock held; two requests racing for the same share
	// would otherwise both mount it and one would leak.
	mounts sync.Mutex
	shares map[string]*smb2.Share

	// refs counts in-flight calls and open files. A session is never closed
	// while one is outstanding, which is what lets a download hold a handle
	// open for as long as the transfer takes.
	refs     int
	lastUsed time.Time
	// broken marks a session whose transport failed. It is evicted rather than
	// reused, because on a link that drops as often as this one does, the
	// alternative is every later request inheriting one dead socket.
	broken bool
}

// NewClient builds a pooled SMB client. Call Close to release it.
func NewClient(opts ClientOptions) *Client {
	opts = opts.withDefaults()
	return &Client{
		opts:     opts,
		log:      opts.Logger,
		sessions: map[string]*pooled{},
	}
}

// Reap closes sessions that have been idle longer than the configured timeout.
//
// Exported and driven by the caller's ticker rather than an internal goroutine
// so that a Client created in a test does not start one.
func (c *Client) Reap(now time.Time) {
	c.mu.Lock()
	var dead []*pooled
	for key, session := range c.sessions {
		if session.refs > 0 {
			continue
		}
		if session.broken || now.Sub(session.lastUsed) >= c.opts.IdleTimeout {
			delete(c.sessions, key)
			dead = append(dead, session)
		}
	}
	c.mu.Unlock()

	for _, session := range dead {
		session.close()
	}
}

// Close releases every session.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	dead := make([]*pooled, 0, len(c.sessions))
	for key, session := range c.sessions {
		delete(c.sessions, key)
		dead = append(dead, session)
	}
	c.mu.Unlock()

	for _, session := range dead {
		session.close()
	}
	return nil
}

// List reads a directory, or the host's shares at the root.
func (c *Client) List(ctx context.Context, host Host, cred Credential, path Path) (Listing, error) {
	// A configured share list is answered without touching the network at all.
	// This is the first thing a visitor loads, so on the common path the file
	// browser paints before it has spoken to the file server.
	if path.Root() && len(host.Shares) > 0 {
		return shareEntries(host.Shares, host, cred.Username), nil
	}
	// The same saving, without the same finality. A featured list is what the
	// root shows until somebody asks for everything, and asking is what clears
	// the field before List is called.
	if path.Root() && len(host.Featured) > 0 {
		listing := shareEntries(host.Featured, host, cred.Username)
		listing.More = true
		return listing, nil
	}

	session, err := c.acquire(ctx, host, cred)
	if err != nil {
		return Listing{}, err
	}
	defer c.release(session)

	if path.Root() {
		names, err := session.session.WithContext(ctx).ListSharenames()
		if err != nil {
			c.noteFailure(session, err)
			return Listing{}, classify(err, host.nameable(cred))
		}
		return shareEntries(names, host, cred.Username), nil
	}

	share, err := c.mount(ctx, host, session, path.Share, cred)
	if err != nil {
		return Listing{}, err
	}

	infos, err := share.WithContext(ctx).ReadDir(path.SMB())
	if err != nil {
		c.noteFailure(session, err)
		return Listing{}, classify(err, host.nameable(cred))
	}
	return listingOf(infos), nil
}

// Open returns a file for reading. The returned File holds the session open
// until it is closed.
func (c *Client) Open(ctx context.Context, host Host, cred Credential, path Path) (File, error) {
	if path.Root() || path.Rest == "" {
		return nil, &Error{Code: CodeNotFound, Message: "That's a folder, not a file."}
	}

	session, err := c.acquire(ctx, host, cred)
	if err != nil {
		return nil, err
	}
	// From here the reference is owned by the returned file, or released on
	// every failure path below.
	released := false
	defer func() {
		if !released {
			c.release(session)
		}
	}()

	share, err := c.mount(ctx, host, session, path.Share, cred)
	if err != nil {
		return nil, err
	}

	handle, err := share.WithContext(ctx).Open(path.SMB())
	if err != nil {
		c.noteFailure(session, err)
		return nil, classify(err, host.nameable(cred))
	}

	info, err := handle.Stat()
	if err != nil {
		handle.Close()
		c.noteFailure(session, err)
		return nil, classify(err, host.nameable(cred))
	}
	if info.IsDir() {
		handle.Close()
		return nil, &Error{Code: CodeNotFound, Message: "That's a folder, not a file."}
	}

	released = true
	return &remoteFile{
		File:    handle,
		client:  c,
		session: session,
		size:    info.Size(),
		mtime:   info.ModTime(),
	}, nil
}

// --- pooling ---------------------------------------------------------------

func (c *Client) acquire(ctx context.Context, host Host, cred Credential) (*pooled, error) {
	if cred.Empty() {
		return nil, &Error{
			Code:    CodeAuthFailed,
			Message: "No credentials are available for that host.",
		}
	}
	key := host.ID + "\x00" + cred.Fingerprint()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, &Error{Code: CodeUnreachable, Message: "The file browser is shutting down."}
	}
	if existing, ok := c.sessions[key]; ok && !existing.broken {
		existing.refs++
		existing.lastUsed = time.Now()
		c.mu.Unlock()
		return existing, nil
	}
	c.mu.Unlock()

	// Dial without the lock: it is seconds of round trips, and holding the
	// pool's mutex across it would serialise every other request in the
	// process behind one slow host.
	session, err := c.dial(ctx, host, cred)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		session.close()
		return nil, &Error{Code: CodeUnreachable, Message: "The file browser is shutting down."}
	}
	// Another request may have dialled the same host while this one was in
	// flight. Keep whichever arrived first and discard the duplicate rather
	// than leaving an unreferenced session in the map.
	if existing, ok := c.sessions[key]; ok && !existing.broken {
		existing.refs++
		existing.lastUsed = time.Now()
		c.mu.Unlock()
		session.close()
		return existing, nil
	}
	c.evictLocked()
	session.refs = 1
	session.lastUsed = time.Now()
	c.sessions[key] = session
	c.mu.Unlock()
	return session, nil
}

func (c *Client) release(session *pooled) {
	c.mu.Lock()
	session.refs--
	session.lastUsed = time.Now()
	drop := session.broken && session.refs <= 0
	if drop {
		if current, ok := c.sessions[session.key]; ok && current == session {
			delete(c.sessions, session.key)
		}
	}
	c.mu.Unlock()

	if drop {
		session.close()
	}
}

// evictLocked makes room for one more session by dropping the least recently
// used idle one. Called with c.mu held.
func (c *Client) evictLocked() {
	for len(c.sessions) >= c.opts.MaxSessions {
		var oldest *pooled
		for _, session := range c.sessions {
			if session.refs > 0 {
				continue
			}
			if oldest == nil || session.lastUsed.Before(oldest.lastUsed) {
				oldest = session
			}
		}
		if oldest == nil {
			// Everything is in use. Going over the cap briefly is better than
			// refusing a request that a moment's wait would have served.
			return
		}
		delete(c.sessions, oldest.key)
		go oldest.close()
	}
}

func (c *Client) dial(ctx context.Context, host Host, cred Credential) (*pooled, error) {
	dialCtx, cancel := context.WithTimeout(ctx, c.opts.DialTimeout)
	defer cancel()

	dialer := &smb2.Dialer{
		Initiator: &smb2.NTLMInitiator{
			User:     cred.Username,
			Password: cred.Password,
			Domain:   cred.Domain,
		},
	}

	session, err := dialer.Dial(dialCtx, host.Addr())
	if err != nil {
		// A refused or timed-out connection is about the host, not the
		// credentials, and saying so stops a visitor retyping a password that
		// was never the problem.
		var opErr *net.OpError
		if errors.As(err, &opErr) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &Error{
				Code:    CodeUnreachable,
				Message: host.Label + " isn't answering.",
				Err:     err,
			}
		}
		return nil, classify(err, host.nameable(cred))
	}

	return &pooled{
		key:     host.ID + "\x00" + cred.Fingerprint(),
		account: cred.Username,
		session: session,
		shares:  map[string]*smb2.Share{},
	}, nil
}

// mount returns a share on the session, mounting it on first use.
func (c *Client) mount(ctx context.Context, host Host, session *pooled, name string, cred Credential) (*smb2.Share, error) {
	session.mounts.Lock()
	defer session.mounts.Unlock()

	if share, ok := session.shares[name]; ok {
		return share, nil
	}
	share, err := session.session.WithContext(ctx).Mount(name)
	if err != nil {
		c.noteFailure(session, err)
		return nil, classify(err, host.nameable(cred))
	}
	session.shares[name] = share
	return share, nil
}

// noteFailure marks a session dead when the failure was the transport rather
// than the request.
//
// The distinction matters: STATUS_ACCESS_DENIED on one folder says nothing
// about the session and reusing it is correct, while a closed socket makes
// every later request on it fail in a way that looks like the file server is
// down.
func (c *Client) noteFailure(session *pooled, err error) {
	if err == nil {
		return
	}
	var response *smb2.ResponseError
	if errors.As(err, &response) {
		// The server answered, so the transport is fine.
		return
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// The caller went away or ran out of time; the session is still good.
		return
	}
	var transport *smb2.TransportError
	if errors.As(err, &transport) || errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) {
		c.mu.Lock()
		session.broken = true
		c.mu.Unlock()
		return
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		c.mu.Lock()
		session.broken = true
		c.mu.Unlock()
	}
}

func (p *pooled) close() {
	p.mounts.Lock()
	for name, share := range p.shares {
		share.Umount()
		delete(p.shares, name)
	}
	p.mounts.Unlock()
	p.session.Logoff()
}

// --- helpers ---------------------------------------------------------------

// remoteFile ties an open handle to the session that produced it, so the pool
// cannot close a session out from under a download in progress.
type remoteFile struct {
	*smb2.File
	client  *Client
	session *pooled
	size    int64
	mtime   time.Time
	once    sync.Once
}

func (f *remoteFile) Size() int64        { return f.size }
func (f *remoteFile) ModTime() time.Time { return f.mtime }

func (f *remoteFile) Close() error {
	err := f.File.Close()
	f.once.Do(func() { f.client.release(f.session) })
	return err
}

// shareEntries renders share names as directory rows.
//
// Three things are dropped. The administrative shares every Windows host
// publishes — C$, ADMIN$ — because they are not content and on a browser open
// to everyone they are an invitation. Names a path could not be built from.
// And other people's personal shares, when the host is configured to know
// which those are.
func shareEntries(names []string, host Host, username string) Listing {
	entries := make([]Entry, 0, min(len(names), maxEntries))
	truncated := false

	for _, name := range names {
		if strings.HasSuffix(name, "$") || !safeName(name) {
			continue
		}
		if host.hidden(name, username) {
			continue
		}
		// The same ceiling the directory listing has. A campus file server
		// answers this with thousands of shares, and even filtered it is not
		// somewhere an unbounded response should be possible.
		if len(entries) >= maxEntries {
			truncated = true
			break
		}
		entries = append(entries, Entry{Name: name, Dir: true})
	}
	sortEntries(entries)
	return Listing{Entries: entries, Truncated: truncated}
}

func listingOf(infos []os.FileInfo) Listing {
	entries := make([]Entry, 0, min(len(infos), maxEntries))
	truncated := false

	for _, info := range infos {
		name := info.Name()
		if !safeName(name) {
			continue
		}
		if len(entries) >= maxEntries {
			truncated = true
			break
		}
		entry := Entry{Name: name, Dir: info.IsDir()}
		if !entry.Dir {
			entry.Size = info.Size()
		}
		if mtime := info.ModTime(); !mtime.IsZero() {
			entry.MTime = mtime.Unix()
		}
		entries = append(entries, entry)
	}

	sortEntries(entries)
	return Listing{Entries: entries, Truncated: truncated}
}

// sortEntries puts folders first and orders each group case-insensitively,
// which is the order the file server's own clients show and therefore the one
// people are looking for.
func sortEntries(entries []Entry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		left, right := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if left != right {
			return left < right
		}
		return entries[i].Name < entries[j].Name
	})
}
