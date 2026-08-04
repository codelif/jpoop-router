package smb

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"time"
)

// Memory is a Backend backed by a fixed tree, for running the console with no
// file server on the network.
//
// It exists for `make dev`, in the same spirit as captive.driver = "none": the
// interesting parts of this feature — a folder that denies, a host that wants
// credentials, a file large enough to interrupt and resume — are all awkward
// to produce on demand against a real campus share, and impossible to produce
// off-campus. Here they are just entries in a map.
type Memory struct {
	mu    sync.Mutex
	nodes map[string]*memNode
	// Password is what the user-authenticated host accepts. Anything else is
	// rejected, so the credential-prompt path can be exercised in both
	// directions.
	Password string
}

type memNode struct {
	dir bool
	// denied makes every read of this node fail the way a folder outside the
	// account's rights does.
	denied bool
	size   int64
	mtime  time.Time
	// fill is the byte written repeatedly to synthesise a file's contents, so
	// a 300 MB fixture costs nothing to hold.
	fill byte
}

// NewMemory builds the development tree.
func NewMemory() *Memory {
	base := time.Date(2026, 7, 28, 9, 11, 0, 0, time.UTC)
	day := 24 * time.Hour

	m := &Memory{nodes: map[string]*memNode{}, Password: "devpassword"}

	dir := func(path string, age time.Duration) {
		m.nodes[path] = &memNode{dir: true, mtime: base.Add(-age)}
	}
	file := func(path string, size int64, age time.Duration, fill byte) {
		m.nodes[path] = &memNode{size: size, mtime: base.Add(-age), fill: fill}
	}

	dir("Coursework", 2*day)
	dir("Coursework/Semester-3", 2*day)
	dir("Coursework/Semester-3/Assignments", 2*day)
	file("Coursework/Semester-3/syllabus.pdf", 1_247_002, 6*time.Hour, 'S')
	file("Coursework/Semester-3/lecture-04.mp4", 356_745_216, 3*day, 'V')
	file("Coursework/Semester-3/Assignments/brief.docx", 38_912, 30*time.Hour, 'B')
	dir("Coursework/Semester-2", 40*day)
	file("Coursework/Semester-2/archive.zip", 92_341_760, 40*day, 'Z')

	// The one that matters: a folder the browsing account cannot open. Without
	// it there is no way to see the denial treatment without arranging a real
	// permission failure on a real server.
	m.nodes["Coursework/Faculty-only"] = &memNode{dir: true, denied: true, mtime: base.Add(-9 * day)}

	// And a file the account can see but not read. A listing says what is in a
	// directory, never what can be opened, so a refused download is a real case
	// and it takes a different path through the client than a refused folder.
	m.nodes["Coursework/Marks-2026.xlsx"] = &memNode{
		size: 27_648, denied: true, mtime: base.Add(-5 * day), fill: 'M',
	}

	dir("Software", 9*day)
	file("Software/notes.txt", 2_048, 9*day, 'N')
	file("Software/installer.iso", 1_073_741_824, 21*day, 'I')

	dir("Scratch", time.Hour)

	// Personal shares, so the filtering rule has something to filter. Named
	// like the campus ones: mostly a bare enrolment number, a few carrying a
	// fixed prefix instead.
	for _, owner := range []string{"2401030223", "2401030999", "992501030486"} {
		m.nodes[owner] = &memNode{dir: true, mtime: base.Add(-3 * day)}
		m.nodes[owner+"/notes.txt"] = &memNode{size: 512, mtime: base.Add(-3 * day), fill: 'P'}
	}

	// Staff shares, every one of them closed. This is what a featured list is
	// for: on the campus server 213 of 218 shares refuse the browsing account,
	// so without something equivalent here the "show every share" control has
	// nothing to reveal and its cost cannot be felt.
	for _, staff := range []string{
		"anitamarwaha", "bijiphilip", "deeptimehrotra", "kavitachauhan",
		"nehaarora", "rajeshkumar", "sunilmishra", "vipinkhanna",
	} {
		m.nodes[staff] = &memNode{dir: true, denied: true, mtime: base.Add(-11 * day)}
	}

	return m
}

func (m *Memory) Close() error { return nil }

// shareNames returns the top-level nodes, which stand in for the host's shares.
func (m *Memory) shareNames() []string {
	var names []string
	for name := range m.nodes {
		if !strings.Contains(name, "/") {
			names = append(names, name)
		}
	}
	return names
}

// List walks the fixed tree.
func (m *Memory) List(ctx context.Context, host Host, cred Credential, path Path) (Listing, error) {
	if err := ctx.Err(); err != nil {
		return Listing{}, classify(err, host.nameable(cred))
	}
	if err := m.authenticate(host, cred); err != nil {
		return Listing{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if path.Root() {
		if len(host.Shares) > 0 {
			return shareEntries(host.Shares, host, cred.Username), nil
		}
		if len(host.Featured) > 0 {
			listing := shareEntries(host.Featured, host, cred.Username)
			listing.More = true
			return listing, nil
		}
		return shareEntries(m.shareNames(), host, cred.Username), nil
	}

	prefix := path.String()
	node, ok := m.nodes[prefix]
	if !ok {
		return Listing{}, &Error{Code: CodeNotFound, Message: "That's no longer there."}
	}
	if node.denied {
		return Listing{}, deniedError(host.nameable(cred), nil)
	}
	if !node.dir {
		return Listing{}, &Error{Code: CodeNotFound, Message: "That's a file, not a folder."}
	}

	var entries []Entry
	for candidate, child := range m.nodes {
		rest, ok := strings.CutPrefix(candidate, prefix+"/")
		if !ok || strings.Contains(rest, "/") {
			continue
		}
		entry := Entry{Name: rest, Dir: child.dir, MTime: child.mtime.Unix()}
		if !child.dir {
			entry.Size = child.size
		}
		entries = append(entries, entry)
	}
	sortEntries(entries)
	return Listing{Entries: entries}, nil
}

// Open returns a synthesised file of the recorded size.
func (m *Memory) Open(ctx context.Context, host Host, cred Credential, path Path) (File, error) {
	// The real client cannot open anything on a dead context: opening is a
	// round trip, and a round trip on a cancelled context fails.
	if err := ctx.Err(); err != nil {
		return nil, classify(err, host.nameable(cred))
	}
	if err := m.authenticate(host, cred); err != nil {
		return nil, err
	}

	m.mu.Lock()
	node, ok := m.nodes[path.String()]
	m.mu.Unlock()

	if !ok {
		return nil, &Error{Code: CodeNotFound, Message: "That's no longer there."}
	}
	if node.denied {
		return nil, deniedError(host.nameable(cred), nil)
	}
	if node.dir {
		return nil, &Error{Code: CodeNotFound, Message: "That's a folder, not a file."}
	}
	// The handle carries the context it was opened with, exactly as the real
	// client's does: go-smb2 ties a File to the Share it came from, and that
	// Share holds a context. A caller that cancels the context after Open
	// returns — which looks like bounding the open — gets a handle whose every
	// read fails. Reproducing that here is the only way a test catches it.
	return &memFile{
		Reader: bytes.NewReader(bytes.Repeat([]byte{node.fill}, int(min(node.size, 1<<20)))),
		size:   node.size,
		mtime:  node.mtime,
		ctx:    ctx,
	}, nil
}

// authenticate mirrors the real backend's split: a router-authenticated host
// takes whatever account it is given, while a user-authenticated one checks the
// password so the rejection path is reachable.
func (m *Memory) authenticate(host Host, cred Credential) error {
	if cred.Empty() {
		return &Error{
			Code:    CodeAuthFailed,
			Message: "No credentials are available for that host.",
		}
	}
	if host.Auth == AuthUser && cred.Password != m.Password {
		return &Error{
			Code:    CodeAuthFailed,
			Message: "Those credentials were rejected by the file server.",
		}
	}
	return nil
}

// memFile reports the node's full size while holding at most a megabyte, so a
// gigabyte fixture is free. Reads past the held buffer return zeroes, which is
// enough to exercise ranges, resumes, and progress without allocating.
type memFile struct {
	*bytes.Reader
	size   int64
	mtime  time.Time
	offset int64
	ctx    context.Context
}

// alive reports the context's cancellation the way a real SMB read would.
func (f *memFile) alive() error {
	if f.ctx == nil {
		return nil
	}
	return f.ctx.Err()
}

func (f *memFile) Size() int64        { return f.size }
func (f *memFile) ModTime() time.Time { return f.mtime }
func (f *memFile) Close() error       { return nil }

func (f *memFile) Seek(offset int64, whence int) (int64, error) {
	if err := f.alive(); err != nil {
		return 0, err
	}
	switch whence {
	case io.SeekStart:
		f.offset = offset
	case io.SeekCurrent:
		f.offset += offset
	case io.SeekEnd:
		f.offset = f.size + offset
	}
	if f.offset < 0 {
		f.offset = 0
	}
	if f.offset < int64(f.Reader.Size()) {
		f.Reader.Seek(f.offset, io.SeekStart)
	}
	return f.offset, nil
}

func (f *memFile) Read(p []byte) (int, error) {
	if err := f.alive(); err != nil {
		return 0, err
	}
	if f.offset >= f.size {
		return 0, io.EOF
	}
	remaining := f.size - f.offset
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	if f.offset < int64(f.Reader.Size()) {
		n, err := f.Reader.Read(p)
		f.offset += int64(n)
		if err == io.EOF && f.offset < f.size {
			err = nil
		}
		return n, err
	}
	clear(p)
	f.offset += int64(len(p))
	return len(p), nil
}
