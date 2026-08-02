package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Client calls methods on the privileged daemon.
//
// One connection is held open and reused. Requests are serialised: the
// protocol is a simple request/response exchange, and the call volume — a
// handful per page load — does not justify the complexity of pipelining.
type Client struct {
	path string

	mu      sync.Mutex
	conn    net.Conn
	reader  *bufio.Reader
	encoder *json.Encoder

	nextID atomic.Uint64
	actor  string
}

// NewClient builds a client for the socket at path.
func NewClient(path string) *Client {
	return &Client{path: path}
}

// WithActor returns a client that labels its calls with the given actor.
//
// The daemon records this alongside the connection's verified identity; it is
// a description of *which* operator acted, not a claim of privilege.
func (c *Client) WithActor(actor string) *Client {
	return &Client{path: c.path, actor: actor}
}

// Close releases the connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLocked()
}

func (c *Client) closeLocked() error {
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn, c.reader, c.encoder = nil, nil, nil
	return err
}

func (c *Client) connectLocked(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return fmt.Errorf("ipc: connecting to the router daemon: %w", err)
	}
	c.conn = conn
	c.reader = bufio.NewReaderSize(conn, 64*1024)
	c.encoder = json.NewEncoder(conn)
	return nil
}

// Call invokes a method, decoding the result into out when non-nil.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// One retry, because the daemon restarting is routine — an upgrade, a
	// config reload — and the console should not surface that as an error
	// when simply reconnecting works.
	var lastErr error
	for attempt := range 2 {
		if err := c.connectLocked(ctx); err != nil {
			return err
		}
		err := c.callLocked(ctx, method, params, out)
		if err == nil {
			return nil
		}
		// A coded error is the daemon's considered answer, not a transport
		// failure; retrying would repeat a rejected operation.
		var coded *Error
		if errors.As(err, &coded) {
			return err
		}
		c.closeLocked()
		lastErr = err
		if attempt == 0 {
			continue
		}
	}
	return lastErr
}

func (c *Client) callLocked(ctx context.Context, method string, params, out any) error {
	request := Request{
		ID:     c.nextID.Add(1),
		Method: method,
		Actor:  c.actor,
	}
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("ipc: encoding parameters: %w", err)
		}
		if len(encoded) > MaxMessageSize {
			return fmt.Errorf("ipc: request is too large")
		}
		request.Params = encoded
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(60 * time.Second)
	}
	c.conn.SetWriteDeadline(deadline)
	if err := c.encoder.Encode(&request); err != nil {
		return fmt.Errorf("ipc: sending request: %w", err)
	}

	c.conn.SetReadDeadline(deadline)
	var response Response
	decoder := json.NewDecoder(io.LimitReader(c.reader, MaxMessageSize))
	if err := decoder.Decode(&response); err != nil {
		return fmt.Errorf("ipc: reading response: %w", err)
	}
	if response.ID != request.ID {
		// The stream is out of step; the connection cannot be trusted.
		return fmt.Errorf("ipc: response id %d does not match request %d",
			response.ID, request.ID)
	}
	if !response.OK {
		if response.Error != nil {
			return response.Error
		}
		return errors.New("ipc: the operation failed")
	}
	if out != nil && len(response.Result) > 0 {
		if err := json.Unmarshal(response.Result, out); err != nil {
			return fmt.Errorf("ipc: decoding result: %w", err)
		}
	}
	return nil
}

// Ping checks that the daemon is reachable and responding.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.Call(ctx, MethodStatus, nil, nil)
}
