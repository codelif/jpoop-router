// Package ipc carries requests from the unprivileged console to the
// privileged daemon over a Unix socket.
//
// This replaces a sudoers rule granting the web user NOPASSWD access to a
// setuid controller. The difference matters: with sudo, any code execution in
// the web process becomes a root command invocation. Here, the web process can
// only place a JSON object on a socket, and the daemon decides — using the
// peer's real credentials from the kernel, not anything the peer claims —
// whether that object names a method it is allowed to call.
package ipc

import (
	"encoding/json"
	"fmt"
	"maps"
)

// MaxMessageSize bounds a single request or response. The console never sends
// anything approaching this; the limit exists so a malformed or hostile peer
// cannot make the daemon allocate without bound.
const MaxMessageSize = 1 << 20 // 1 MiB

// Request is one call from a client.
type Request struct {
	// ID correlates a response with its request.
	ID uint64 `json:"id"`
	// Method names the operation. It must appear in the method registry.
	Method string `json:"method"`
	// Params is the method-specific payload.
	Params json.RawMessage `json:"params,omitempty"`
	// Actor identifies the human responsible, for the audit log.
	//
	// This is a *hint*, not an authorisation input. The daemon decides what a
	// peer may do from its kernel-supplied credentials; this only labels the
	// resulting event. It is recorded verbatim but never trusted.
	Actor string `json:"actor,omitempty"`
}

// Response is one reply.
type Response struct {
	ID     uint64          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error is a structured failure.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// Error codes. The console maps these to HTTP status codes, so the
// distinction between "you asked for something impossible" and "something
// broke" survives the trip to the browser.
const (
	// CodeInvalid means the request was malformed or violated an invariant.
	CodeInvalid = "invalid"
	// CodeNotFound means the addressed object does not exist.
	CodeNotFound = "not_found"
	// CodeDenied means the peer may not call this method.
	CodeDenied = "denied"
	// CodeUnavailable means a dependency failed.
	CodeUnavailable = "unavailable"
	// CodeInternal means an unexpected failure.
	CodeInternal = "internal"
)

// Errorf builds a coded error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Access describes what a method does, which determines who may call it.
type Access int

const (
	// AccessRead returns state and changes nothing.
	AccessRead Access = iota
	// AccessMutate changes router state or configuration.
	AccessMutate
	// AccessPrivileged is reserved for operations the console must never
	// perform, however authenticated its user is — firmware replacement,
	// convergence, database restore. These are reachable only from a root
	// CLI on the router itself, so a compromised web session cannot reach
	// them at all.
	AccessPrivileged
)

// Methods the daemon exposes. Keeping them as constants means the console and
// the daemon cannot disagree about a name, and the registry below is the
// single place that decides what is callable.
const (
	MethodStatus   = "status"
	MethodSnapshot = "snapshot"
	MethodEvents   = "events"
	MethodUsage    = "usage"
	MethodSamples  = "samples"
	MethodClients  = "clients"
	MethodSessions = "sessions"
	MethodScan     = "uplink.scan"
	MethodDiag     = "diag"

	MethodSaveCredential      = "credential.save"
	MethodToggleCredential    = "credential.toggle"
	MethodArchiveCredential   = "credential.archive"
	MethodMoveCredential      = "credential.move"
	MethodReorderCredentials  = "credential.reorder"
	MethodPreferCredential    = "credential.prefer"
	MethodArchivedCredentials = "credential.archived"
	MethodRestoreCredential   = "credential.restore"
	MethodCredentialLimits    = "credential.limits"

	MethodSetEgressMode = "egress.mode"
	MethodRestartTunnel = "egress.restart"
	MethodRunHealth     = "health.run"
	MethodCaptiveLogin  = "captive.login"
	MethodSelectUplink  = "uplink.select"

	MethodLabelClient  = "client.label"
	MethodBlockClient  = "client.block"
	MethodClientLimits = "client.limits"
	MethodClientRates  = "client.rates"

	MethodAuthVerify    = "auth.verify"
	MethodAuthSetPass   = "auth.password"
	MethodSessionNew    = "auth.session.new"
	MethodSessionCheck  = "auth.session.check"
	MethodSessionEnd    = "auth.session.end"
	MethodSessionEndAll = "auth.session.end_all"
	MethodSessionRevoke = "auth.session.revoke"
	MethodTOTPBegin     = "auth.totp.begin"
	MethodTOTPConfirm   = "auth.totp.confirm"
	MethodTOTPDisable   = "auth.totp.disable"

	MethodBackup   = "admin.backup"
	MethodConverge = "admin.converge"
	MethodFirmware = "admin.firmware"

	// Reporting counterparts to the three above. These only describe state:
	// what firmware is installed and whether a change is waiting to be
	// confirmed, and what backups exist. Applying, confirming, reverting,
	// converging and restoring stay privileged and CLI-only, because those are
	// the operations a compromised console must not be able to reach.
	MethodFirmwareStatus = "firmware.status"
	MethodBackupList     = "backup.list"

	// MethodFileserverAccount hands the console the one credential the public
	// file browser reads with.
	//
	// This is the single secret that crosses this socket outward, and it is
	// worth being explicit about why. The console cannot stream a file it
	// cannot open, and proxying every read through the daemon would put a
	// gigabyte of someone else's download through a JSON control channel
	// designed for small objects. So the console gets one password: not the
	// database key, not the administrator's verifier, and not any credential
	// it names itself — the daemon supplies the username from its own
	// configuration and refuses to look up any other.
	MethodFileserverAccount = "fileserver.account"
	// MethodFileserverUsage folds the browser's served bytes into the daily
	// totals, so the operator can see what the public page is costing.
	MethodFileserverUsage = "fileserver.usage"
	// MethodFileserverStatus reports what the browser has served, for the
	// operator's dashboard. Read-only and carries no credential.
	MethodFileserverStatus = "fileserver.status"
)

// registry is the authoritative list of callable methods and their access
// class. A method absent from this map cannot be invoked at all, so adding a
// handler without deciding its access class fails closed.
var registry = map[string]Access{
	MethodStatus:   AccessRead,
	MethodSnapshot: AccessRead,
	MethodEvents:   AccessRead,
	MethodUsage:    AccessRead,
	MethodSamples:  AccessRead,
	MethodClients:  AccessRead,
	MethodSessions: AccessRead,
	MethodScan:     AccessRead,
	MethodDiag:     AccessRead,

	MethodArchivedCredentials: AccessRead,

	MethodSaveCredential:     AccessMutate,
	MethodToggleCredential:   AccessMutate,
	MethodArchiveCredential:  AccessMutate,
	MethodMoveCredential:     AccessMutate,
	MethodReorderCredentials: AccessMutate,
	MethodPreferCredential:   AccessMutate,
	MethodRestoreCredential:  AccessMutate,
	MethodCredentialLimits:   AccessMutate,
	MethodClientLimits:       AccessMutate,
	MethodClientRates:        AccessMutate,
	MethodSetEgressMode:      AccessMutate,
	MethodRestartTunnel:      AccessMutate,
	MethodRunHealth:          AccessMutate,
	MethodCaptiveLogin:       AccessMutate,
	MethodSelectUplink:       AccessMutate,
	MethodLabelClient:        AccessMutate,
	MethodBlockClient:        AccessMutate,

	// Authentication methods are mutating because they issue and revoke
	// sessions and rewrite the stored password.
	MethodAuthVerify:    AccessMutate,
	MethodAuthSetPass:   AccessMutate,
	MethodSessionNew:    AccessMutate,
	MethodSessionCheck:  AccessMutate,
	MethodSessionEnd:    AccessMutate,
	MethodSessionEndAll: AccessMutate,
	MethodSessionRevoke: AccessMutate,
	MethodTOTPBegin:     AccessMutate,
	MethodTOTPConfirm:   AccessMutate,
	MethodTOTPDisable:   AccessMutate,

	MethodBackup:   AccessPrivileged,
	MethodConverge: AccessPrivileged,
	MethodFirmware: AccessPrivileged,

	MethodFirmwareStatus: AccessRead,
	MethodBackupList:     AccessRead,

	// Reading: it returns configured state and changes nothing. The daemon
	// still writes an audit event when it is called, because a request for a
	// credential is worth a line in the log even when it is the expected one.
	MethodFileserverAccount: AccessRead,
	// Mutating: it writes accounting rows.
	MethodFileserverUsage:  AccessMutate,
	MethodFileserverStatus: AccessRead,
}

// LookupAccess returns a method's access class.
func LookupAccess(method string) (Access, bool) {
	access, ok := registry[method]
	return access, ok
}

// Methods returns every registered method name. Used by tests to assert that
// the console's route table and the daemon's handlers stay in agreement.
func Methods() map[string]Access {
	return maps.Clone(registry)
}
