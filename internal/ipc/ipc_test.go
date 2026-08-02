package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*Server, *Client) {
	t.Helper()

	// Sockets live under a short path: the sun_path field is 108 bytes and
	// t.TempDir() plus a long test name can exceed it.
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	path := filepath.Join(dir, "control.sock")
	server, err := NewServer(ServerOptions{
		Path: path,
		// Tests run as an ordinary user, standing in for the console's
		// dedicated account. Anything not listed here is refused.
		AllowedUIDs: map[uint32]string{uint32(os.Getuid()): "pi-router-web"},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { server.Serve(ctx) })
	t.Cleanup(func() {
		cancel()
		server.Close()
		wg.Wait()
	})

	client := NewClient(path)
	t.Cleanup(func() { client.Close() })
	return server, client
}

func TestSocketIsNotWorldAccessible(t *testing.T) {
	server, _ := newTestServer(t)

	info, err := os.Stat(server.path)
	if err != nil {
		t.Fatal(err)
	}
	// Without a group the socket must be root-only. A world-writable control
	// socket would make every guarantee in this package meaningless.
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("socket mode = %#o, want 0600", mode)
	}
}

func TestUnlistedUIDIsRefused(t *testing.T) {
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")

	// No AllowedUIDs and a non-root caller: the kernel-supplied uid does not
	// match anything permitted, so the connection is dropped without ever
	// reaching a handler. This is the property that replaces the sudoers rule.
	server, err := NewServer(ServerOptions{
		Path:   path,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { server.Serve(ctx) })
	defer func() {
		cancel()
		server.Close()
		wg.Wait()
	}()

	server.Handle(MethodStatus, func(context.Context, *Call) (any, error) {
		t.Error("the handler must not run for an unauthorised peer")
		return nil, nil
	})

	client := NewClient(path)
	defer client.Close()
	if err := client.Call(t.Context(), MethodStatus, nil, nil); err == nil {
		t.Fatal("an unlisted uid should not be able to call methods")
	}
}

func TestDispatchDeniesPrivilegedMethodsToNonRoot(t *testing.T) {
	server, _ := newTestServer(t)
	server.Handle(MethodFirmware, func(context.Context, *Call) (any, error) {
		t.Error("a privileged handler must not run for a non-root peer")
		return nil, nil
	})

	// Even a fully authorised console account must not reach firmware
	// replacement: a compromised web session would otherwise be able to
	// brick the radio.
	response := server.dispatch(t.Context(),
		Peer{UID: 1000, Username: "pi-router-web"},
		&Request{ID: 1, Method: MethodFirmware})

	if response.OK {
		t.Fatal("a privileged method was allowed to a non-root peer")
	}
	if response.Error == nil || response.Error.Code != CodeDenied {
		t.Errorf("error = %+v, want a denied error", response.Error)
	}

	// Root, by contrast, is exactly who may call it.
	server.Handle(MethodConverge, func(context.Context, *Call) (any, error) {
		return map[string]bool{"converged": true}, nil
	})
	rootResponse := server.dispatch(t.Context(),
		Peer{UID: 0, Username: "root"},
		&Request{ID: 2, Method: MethodConverge})
	if !rootResponse.OK {
		t.Errorf("root should be permitted: %+v", rootResponse.Error)
	}
}

func TestCallRoundTrip(t *testing.T) {
	server, client := newTestServer(t)

	server.Handle(MethodStatus, func(_ context.Context, call *Call) (any, error) {
		return map[string]any{"mode": "tunnelled", "actor": call.Actor()}, nil
	})

	var result struct {
		Mode  string `json:"mode"`
		Actor string `json:"actor"`
	}
	if err := client.Call(t.Context(), MethodStatus, nil, &result); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if result.Mode != "tunnelled" {
		t.Errorf("mode = %q", result.Mode)
	}
}

func TestUnregisteredMethodIsDenied(t *testing.T) {
	_, client := newTestServer(t)

	err := client.Call(t.Context(), "definitely.not.a.method", nil, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeDenied {
		t.Fatalf("error = %v, want a denied error", err)
	}
}

func TestRegisteredMethodWithoutHandlerIsIndistinguishable(t *testing.T) {
	_, client := newTestServer(t)

	// Probing the socket must not reveal which methods exist: a registered
	// method with no handler and an entirely unknown name answer identically.
	var unknownErr, unhandledErr *Error
	errors.As(client.Call(t.Context(), "no.such.method", nil, nil), &unknownErr)
	errors.As(client.Call(t.Context(), MethodBackup, nil, nil), &unhandledErr)

	if unknownErr == nil || unhandledErr == nil {
		t.Fatal("both calls should fail")
	}
	if unknownErr.Code != unhandledErr.Code || unknownErr.Message != unhandledErr.Message {
		t.Errorf("responses differ and leak method existence: %+v vs %+v",
			unknownErr, unhandledErr)
	}
}

func TestHandleRejectsUnregisteredMethod(t *testing.T) {
	server, _ := newTestServer(t)

	// Registering a handler without choosing an access class must fail
	// loudly, so a new method cannot be exposed by accident.
	defer func() {
		if recover() == nil {
			t.Error("expected a panic for an unregistered method")
		}
	}()
	server.Handle("invented.method", func(context.Context, *Call) (any, error) {
		return nil, nil
	})
}

func TestPrivilegedMethodsAreRootOnly(t *testing.T) {
	// Firmware replacement, convergence, and database restore must be
	// unreachable from the console however authenticated its user is.
	for _, method := range []string{MethodFirmware, MethodConverge, MethodBackup} {
		access, ok := LookupAccess(method)
		if !ok {
			t.Errorf("%s is not registered", method)
			continue
		}
		if access != AccessPrivileged {
			t.Errorf("%s access = %v, want AccessPrivileged", method, access)
		}
	}

	// Everything the console legitimately calls must not be privileged, or
	// the console would be broken.
	for _, method := range []string{
		MethodStatus, MethodSnapshot, MethodSaveCredential,
		MethodSetEgressMode, MethodRunHealth, MethodAuthVerify,
		MethodSessionRevoke,
	} {
		access, ok := LookupAccess(method)
		if !ok {
			t.Errorf("%s is not registered", method)
			continue
		}
		if access == AccessPrivileged {
			t.Errorf("%s is privileged but the console needs it", method)
		}
	}
}

func TestReportingMethodsDoNotWidenPrivilegedOnes(t *testing.T) {
	// The console can ask what firmware is installed and what backups exist.
	// It must not gain the ability to apply firmware, converge, or take and
	// restore a backup by the same route, so the reporting methods are
	// separate registrations rather than a relaxation of the privileged ones.
	for _, method := range []string{MethodFirmwareStatus, MethodBackupList} {
		access, ok := LookupAccess(method)
		if !ok {
			t.Errorf("%s is not registered", method)
			continue
		}
		if access != AccessRead {
			t.Errorf("%s access = %v, want AccessRead", method, access)
		}
	}

	// And the privileged ones stay where they were.
	for _, method := range []string{MethodFirmware, MethodConverge, MethodBackup} {
		if access, _ := LookupAccess(method); access != AccessPrivileged {
			t.Errorf("%s access = %v, want AccessPrivileged", method, access)
		}
	}
}

func TestActorIsAlwaysQualifiedByVerifiedPeer(t *testing.T) {
	_, client := newTestServer(t)

	// A client that claims to be someone else must still be recorded under
	// its kernel-verified identity. The old implementation trusted an
	// authentication header whenever the request appeared to come from the
	// router's own address — which every relayed remote request does.
	call := &Call{
		Request: &Request{Actor: "administrator@example.com"},
		Peer:    Peer{UID: 1000, Username: "pi-router-web"},
	}
	actor := call.Actor()
	if actor == "administrator@example.com" {
		t.Fatal("a claimed actor was recorded verbatim")
	}
	if actor != "pi-router-web:administrator@example.com" {
		t.Errorf("actor = %q, want it prefixed by the verified peer", actor)
	}

	// An oversized claim must not be able to flood the audit log.
	long := &Call{
		Request: &Request{Actor: string(make([]byte, 5000))},
		Peer:    Peer{UID: 0, Username: "root"},
	}
	if len(long.Actor()) > 200 {
		t.Errorf("actor length = %d, want it bounded", len(long.Actor()))
	}

	_ = client
}

func TestActorFallsBackToPeer(t *testing.T) {
	call := &Call{Request: &Request{}, Peer: Peer{UID: 0, Username: "root"}}
	if got := call.Actor(); got != "root" {
		t.Errorf("actor = %q, want root", got)
	}
	unnamed := &Call{Request: &Request{}, Peer: Peer{UID: 1000}}
	if got := unnamed.Actor(); got != "uid:1000" {
		t.Errorf("actor = %q, want uid:1000", got)
	}
}

func TestCodedErrorsSurviveTheWire(t *testing.T) {
	server, client := newTestServer(t)

	server.Handle(MethodSaveCredential, func(context.Context, *Call) (any, error) {
		return nil, Errorf(CodeInvalid, "at least one credential must remain enabled")
	})

	err := client.Call(t.Context(), MethodSaveCredential, nil, nil)
	var coded *Error
	if !errors.As(err, &coded) {
		t.Fatalf("error = %v, want a coded error", err)
	}
	if coded.Code != CodeInvalid {
		t.Errorf("code = %q, want %q", coded.Code, CodeInvalid)
	}
	// The operator needs the actual reason, not a generic failure.
	if coded.Message != "at least one credential must remain enabled" {
		t.Errorf("message = %q", coded.Message)
	}
}

func TestUnexpectedErrorsAreNotLeaked(t *testing.T) {
	server, client := newTestServer(t)

	server.Handle(MethodRunHealth, func(context.Context, *Call) (any, error) {
		return nil, errors.New("open /etc/pi-router/secrets.toml: permission denied")
	})

	err := client.Call(t.Context(), MethodRunHealth, nil, nil)
	var coded *Error
	if !errors.As(err, &coded) {
		t.Fatalf("error = %v", err)
	}
	// Internal error text has a habit of carrying paths and configuration
	// detail; it belongs in the log, not in an HTTP response.
	if coded.Code != CodeInternal {
		t.Errorf("code = %q, want %q", coded.Code, CodeInternal)
	}
	if coded.Message != "the operation failed" {
		t.Errorf("message leaked internals: %q", coded.Message)
	}
}

func TestPanicInHandlerDoesNotKillTheDaemon(t *testing.T) {
	server, client := newTestServer(t)

	server.Handle(MethodEvents, func(context.Context, *Call) (any, error) {
		panic("something went badly wrong")
	})
	server.Handle(MethodStatus, func(context.Context, *Call) (any, error) {
		return map[string]string{"state": "alive"}, nil
	})

	if err := client.Call(t.Context(), MethodEvents, nil, nil); err == nil {
		t.Error("a panicking handler should return an error")
	}

	// The control plane must survive: a crash here takes the router's
	// management interface down while it is still routing traffic.
	var result map[string]string
	if err := client.Call(t.Context(), MethodStatus, nil, &result); err != nil {
		t.Fatalf("the server did not survive a handler panic: %v", err)
	}
	if result["state"] != "alive" {
		t.Errorf("result = %v", result)
	}
}

func TestParameterBinding(t *testing.T) {
	server, client := newTestServer(t)

	type params struct {
		ID      int64  `json:"id"`
		Enabled bool   `json:"enabled"`
		Name    string `json:"name"`
	}
	var received params
	server.Handle(MethodToggleCredential, func(_ context.Context, call *Call) (any, error) {
		if err := call.Bind(&received); err != nil {
			return nil, err
		}
		return nil, nil
	})

	sent := params{ID: 42, Enabled: true, Name: "2401030232"}
	if err := client.Call(t.Context(), MethodToggleCredential, sent, nil); err != nil {
		t.Fatal(err)
	}
	if received != sent {
		t.Errorf("received = %+v, want %+v", received, sent)
	}
}

func TestMalformedParametersAreRejected(t *testing.T) {
	server, client := newTestServer(t)

	server.Handle(MethodMoveCredential, func(_ context.Context, call *Call) (any, error) {
		var target struct {
			ID int64 `json:"id"`
		}
		return nil, call.Bind(&target)
	})

	// A string where a number belongs.
	err := client.Call(t.Context(), MethodMoveCredential,
		json.RawMessage(`{"id":"not-a-number"}`), nil)
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeInvalid {
		t.Fatalf("error = %v, want an invalid-parameter error", err)
	}
}

func TestConnectionIsReusedAcrossCalls(t *testing.T) {
	server, client := newTestServer(t)

	var calls int
	server.Handle(MethodStatus, func(context.Context, *Call) (any, error) {
		calls++
		return map[string]int{"n": calls}, nil
	})

	for i := 1; i <= 5; i++ {
		var result map[string]int
		if err := client.Call(t.Context(), MethodStatus, nil, &result); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if result["n"] != i {
			t.Errorf("call %d returned n=%d", i, result["n"])
		}
	}
}

func TestClientReconnectsAfterDaemonRestart(t *testing.T) {
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")

	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func() (*Server, context.CancelFunc, *sync.WaitGroup) {
		server, err := NewServer(ServerOptions{
			Path:        path,
			AllowedUIDs: map[uint32]string{uint32(os.Getuid()): "pi-router-web"},
			Logger:      discard,
		})
		if err != nil {
			t.Fatal(err)
		}
		server.Handle(MethodStatus, func(context.Context, *Call) (any, error) {
			return map[string]string{"state": "ok"}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { server.Serve(ctx) })
		return server, cancel, &wg
	}

	server, cancel, wg := start()
	client := NewClient(path)
	defer client.Close()

	var result map[string]string
	if err := client.Call(t.Context(), MethodStatus, nil, &result); err != nil {
		t.Fatal(err)
	}

	// A daemon restart is routine — an upgrade or a config reload — and the
	// console should not surface it as an error when reconnecting works.
	cancel()
	server.Close()
	wg.Wait()

	server2, cancel2, wg2 := start()
	defer func() {
		cancel2()
		server2.Close()
		wg2.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		err := client.Call(t.Context(), MethodStatus, nil, &result)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("client never recovered after a daemon restart: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if result["state"] != "ok" {
		t.Errorf("result = %v", result)
	}
}

func TestShutdownIsPromptWithIdleConnections(t *testing.T) {
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")

	server, err := NewServer(ServerOptions{
		Path:        path,
		AllowedUIDs: map[uint32]string{uint32(os.Getuid()): "pi-router-web"},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Handle(MethodStatus, func(context.Context, *Call) (any, error) {
		return map[string]string{"state": "ok"}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan struct{})
	go func() {
		server.Serve(ctx)
		close(served)
	}()

	// An idle console holds its connection open indefinitely. If shutdown
	// waited for that connection's read deadline, every graceful restart
	// would stall long enough for systemd to resort to SIGKILL.
	client := NewClient(path)
	defer client.Close()
	if err := client.Call(t.Context(), MethodStatus, nil, nil); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	server.Close()
	select {
	case <-served:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("shutdown took %v with an idle connection open", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return; shutdown waits on idle connections")
	}
}

func TestStaleSocketIsReplaced(t *testing.T) {
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")

	// An unclean shutdown leaves the socket file behind; binding must not
	// fail on the next start, or the daemon cannot recover from a crash.
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerOptions{
		Path:   path,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer with a stale socket: %v", err)
	}
	server.Close()
}

func TestEveryRegisteredMethodHasAnAccessClass(t *testing.T) {
	methods := Methods()
	if len(methods) == 0 {
		t.Fatal("the registry is empty")
	}
	for name, access := range methods {
		if name == "" {
			t.Error("a method has an empty name")
		}
		switch access {
		case AccessRead, AccessMutate, AccessPrivileged:
		default:
			t.Errorf("%s has an unknown access class %v", name, access)
		}
	}
}
