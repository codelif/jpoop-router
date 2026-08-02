package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Handler executes one method.
type Handler func(ctx context.Context, call *Call) (any, error)

// Call is a request together with the verified identity of its caller.
type Call struct {
	Request *Request
	// Peer carries credentials the kernel supplied, not anything the client
	// asserted. This is the only trustworthy statement about who is calling.
	Peer Peer
}

// Bind decodes the request parameters into target.
func (c *Call) Bind(target any) error {
	if len(c.Request.Params) == 0 {
		return nil
	}
	if err := json.Unmarshal(c.Request.Params, target); err != nil {
		return Errorf(CodeInvalid, "malformed parameters: %v", err)
	}
	return nil
}

// Actor returns the audit label for this call, always qualified by the
// verified peer so a client cannot forge an arbitrary identity in the log.
//
// The previous implementation trusted an authentication header whenever the
// request appeared to come from the router's own address — but every request
// arriving through the remote relay does appear to come from exactly that
// address, so any internet client could write whatever it liked into the
// audit trail. Binding the label to the kernel-verified uid removes the
// possibility entirely.
func (c *Call) Actor() string {
	claimed := c.Request.Actor
	if claimed == "" {
		return c.Peer.Label()
	}
	if len(claimed) > 80 {
		claimed = claimed[:80]
	}
	return c.Peer.Label() + ":" + claimed
}

// Peer is a connected client's verified identity.
type Peer struct {
	UID      uint32
	GID      uint32
	PID      int32
	Username string
}

// Label renders the peer for the audit log.
func (p Peer) Label() string {
	if p.Username != "" {
		return p.Username
	}
	return fmt.Sprintf("uid:%d", p.UID)
}

// Server accepts control connections on a Unix socket.
type Server struct {
	path     string
	handlers map[string]Handler
	log      *slog.Logger

	// allowedUIDs may call read and mutate methods. Privileged methods are
	// restricted to uid 0 regardless of this list.
	allowedUIDs map[uint32]string

	listener net.Listener
	wg       sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// active tracks live connections so shutdown can close them. Without
	// this, Serve waits on connections blocked in a read, and a graceful
	// restart stalls until each idle console hits its read deadline —
	// long enough that systemd gives up and sends SIGKILL.
	active map[net.Conn]struct{}
}

// ServerOptions configures a Server.
type ServerOptions struct {
	// Path is the socket path.
	Path string
	// Group owns the socket; members may connect. Empty means root only.
	GroupID int
	// AllowedUIDs maps a permitted uid to a display name.
	AllowedUIDs map[uint32]string
	Logger      *slog.Logger
}

// NewServer creates and binds the control socket.
func NewServer(opts ServerOptions) (*Server, error) {
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o755); err != nil {
		return nil, fmt.Errorf("ipc: runtime directory: %w", err)
	}
	// A stale socket from an unclean shutdown would make Listen fail.
	if err := os.Remove(opts.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("ipc: clearing stale socket: %w", err)
	}

	// Create the socket with no permissions, then widen it deliberately.
	// Binding first and chmod'ing after leaves a window in which the socket
	// is world-writable, and that window is enough.
	previousUmask := unix.Umask(0o777)
	listener, err := net.Listen("unix", opts.Path)
	unix.Umask(previousUmask)
	if err != nil {
		return nil, fmt.Errorf("ipc: listening on %s: %w", opts.Path, err)
	}

	mode := os.FileMode(0o600)
	if opts.GroupID > 0 {
		// Only the group changes. The owner is already whoever bound the
		// socket — root in production — and passing an explicit uid would
		// require privileges we do not need and may not have.
		if err := os.Chown(opts.Path, -1, opts.GroupID); err != nil {
			listener.Close()
			return nil, fmt.Errorf("ipc: setting socket group: %w", err)
		}
		mode = 0o660
	}
	if err := os.Chmod(opts.Path, mode); err != nil {
		listener.Close()
		return nil, fmt.Errorf("ipc: setting socket mode: %w", err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		path:        opts.Path,
		handlers:    map[string]Handler{},
		allowedUIDs: opts.AllowedUIDs,
		listener:    listener,
		log:         logger,
		active:      map[net.Conn]struct{}{},
	}, nil
}

// track registers a connection for shutdown, refusing it if the server is
// already closing.
func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.active[conn] = struct{}{}
	return true
}

func (s *Server) untrack(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, conn)
}

// Handle registers a handler. It panics if the method is not in the registry,
// so a handler cannot be exposed without an access class being chosen for it.
func (s *Server) Handle(method string, handler Handler) {
	if _, ok := LookupAccess(method); !ok {
		panic("ipc: method " + method + " is not in the registry")
	}
	s.handlers[method] = handler
}

// Serve accepts connections until the context is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		s.Close()
	}()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			return fmt.Errorf("ipc: accept: %w", err)
		}

		s.wg.Go(func() { s.serveConn(ctx, conn) })
	}
}

// Close stops the server and removes the socket.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	// Closing a connection unblocks whichever read or write its goroutine is
	// parked in, so Serve's wait returns promptly instead of after the read
	// deadline.
	for conn := range s.active {
		conn.Close()
	}
	clear(s.active)
	s.mu.Unlock()

	err := s.listener.Close()
	os.Remove(s.path)
	return err
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	if !s.track(conn) {
		conn.Close()
		return
	}
	defer func() {
		s.untrack(conn)
		conn.Close()
	}()

	peer, err := peerCredentials(conn)
	if err != nil {
		s.log.Warn("rejecting a connection with unreadable credentials", "error", err)
		return
	}
	if name, ok := s.allowedUIDs[peer.UID]; ok {
		peer.Username = name
	} else if peer.UID != 0 {
		s.log.Warn("rejecting a connection from an unauthorised user",
			"uid", peer.UID, "pid", peer.PID)
		return
	} else {
		peer.Username = "root"
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	writer := bufio.NewWriter(conn)
	decoder := json.NewDecoder(io.LimitReader(reader, MaxMessageSize))

	for {
		// An idle console holds its connection open; a peer that stops
		// talking entirely should not hold a goroutine forever.
		conn.SetReadDeadline(time.Now().Add(10 * time.Minute))

		var request Request
		if err := decoder.Decode(&request); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) {
				s.log.Debug("control connection ended", "peer", peer.Label(), "error", err)
			}
			return
		}

		response := s.dispatch(ctx, peer, &request)

		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if err := json.NewEncoder(writer).Encode(response); err != nil {
			return
		}
		if err := writer.Flush(); err != nil {
			return
		}
	}
}

// dispatch authorises and runs one request.
func (s *Server) dispatch(ctx context.Context, peer Peer, request *Request) Response {
	response := Response{ID: request.ID}

	access, known := LookupAccess(request.Method)
	if !known {
		// Deliberately identical to the unregistered-handler case: probing
		// the socket should not enumerate which methods exist.
		response.Error = Errorf(CodeDenied, "method is not available")
		return response
	}

	// Privileged methods replace firmware, rewrite the network configuration,
	// and restore databases. The console must never reach them, however
	// authenticated its user is, so a compromised web process cannot either.
	if access == AccessPrivileged && peer.UID != 0 {
		s.log.Warn("denying a privileged method to a non-root peer",
			"method", request.Method, "uid", peer.UID)
		response.Error = Errorf(CodeDenied, "method is not available")
		return response
	}

	handler, ok := s.handlers[request.Method]
	if !ok {
		response.Error = Errorf(CodeDenied, "method is not available")
		return response
	}

	// Bound every handler so one wedged operation cannot stall the console.
	callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	result, err := s.invoke(callCtx, handler, &Call{Request: request, Peer: peer})
	if err != nil {
		var coded *Error
		if errors.As(err, &coded) {
			response.Error = coded
		} else {
			// Unexpected failures are logged in full but reported vaguely:
			// internal error text has a habit of containing paths and
			// configuration details.
			s.log.Error("method failed",
				"method", request.Method, "peer", peer.Label(), "error", err)
			response.Error = Errorf(CodeInternal, "the operation failed")
		}
		return response
	}

	if result != nil {
		encoded, err := json.Marshal(result)
		if err != nil {
			s.log.Error("encoding a result failed", "method", request.Method, "error", err)
			response.Error = Errorf(CodeInternal, "the operation failed")
			return response
		}
		response.Result = encoded
	}
	response.OK = true
	return response
}

// invoke runs a handler, converting a panic into an error so one bad request
// cannot take the router's control plane down.
func (s *Server) invoke(ctx context.Context, handler Handler, call *Call) (result any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.log.Error("handler panicked",
				"method", call.Request.Method, "panic", recovered)
			err = Errorf(CodeInternal, "the operation failed")
		}
	}()
	return handler(ctx, call)
}

// peerCredentials reads the connecting process's identity from the kernel.
//
// SO_PEERCRED is the whole basis of authorisation here: the uid comes from the
// kernel's record of the process on the other end and cannot be spoofed by
// anything the client sends.
func peerCredentials(conn net.Conn) (Peer, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return Peer{}, errors.New("ipc: not a unix connection")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return Peer{}, err
	}

	var (
		credentials *unix.Ucred
		credErr     error
	)
	err = raw.Control(func(fd uintptr) {
		credentials, credErr = unix.GetsockoptUcred(
			int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil {
		return Peer{}, err
	}
	if credErr != nil {
		return Peer{}, credErr
	}
	return Peer{
		UID: credentials.Uid,
		GID: credentials.Gid,
		PID: credentials.Pid,
	}, nil
}
