package smb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"

	smb2 "github.com/cloudsoda/go-smb2"
)

// Error codes. These reach the browser and decide what it says, so they
// distinguish the cases a visitor can do something about — supply different
// credentials, go back, wait — from the ones they cannot.
const (
	// CodeDenied means the account authenticated but may not read this.
	//
	// This is the common case on a shared file server and the one worth
	// getting right: a folder the router's account cannot open must say so,
	// rather than appearing empty or broken.
	CodeDenied = "denied"
	// CodeAuthFailed means the credentials themselves were rejected.
	CodeAuthFailed = "auth_failed"
	// CodeNoSuchShare means the host has no share by that name.
	CodeNoSuchShare = "no_such_share"
	// CodeNotFound means the file or folder is gone.
	CodeNotFound = "not_found"
	// CodeUnreachable means the host did not answer.
	CodeUnreachable = "unreachable"
	// CodeInvalidPath means the request named something that cannot be a path.
	CodeInvalidPath = "invalid_path"
	// CodeUnknownHost means the request named a host that is not configured.
	CodeUnknownHost = "unknown_host"
	// CodeBusy means a limit was reached rather than anything being wrong.
	CodeBusy = "busy"
	// CodeInternal is everything else.
	CodeInternal = "internal"
)

// Error is a failure with a code the interface can act on.
//
// The message is written for the person reading it in a browser, not for a log:
// it says what happened and what to try, because the reader is often not the
// operator and has no other way to find out. What it must never say is anything
// about the router that the reader did not already supply — this page has no
// login and answers to the internet.
type Error struct {
	Code    string
	Message string
	// Err is the underlying cause, kept for the log and never shown.
	Err error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Err }

// Denied reports whether err is an access refusal, which the interface marks
// on the row rather than showing as a transient failure.
func Denied(err error) bool {
	var coded *Error
	return errors.As(err, &coded) && coded.Code == CodeDenied
}

// AuthFailed reports whether err means the credentials themselves are wrong,
// which is the one case where asking for them again is worth doing.
func AuthFailed(err error) bool {
	var coded *Error
	return errors.As(err, &coded) && coded.Code == CodeAuthFailed
}

// Code returns err's code, or CodeInternal if it carries none.
func Code(err error) string {
	var coded *Error
	if errors.As(err, &coded) {
		return coded.Code
	}
	return CodeInternal
}

// Message returns the text to show for err.
func Message(err error) string {
	var coded *Error
	if errors.As(err, &coded) {
		return coded.Message
	}
	return "Something went wrong reading that."
}

// NTSTATUS values from [MS-ERREF]. Only the ones that mean something different
// to a reader are listed; everything else becomes CodeInternal, which is
// honest about the fact that we do not know what to tell them.
const (
	statusNoSuchFile           = 0xC000000F
	statusAccessDenied         = 0xC0000022
	statusObjectNameNotFound   = 0xC0000034
	statusObjectPathNotFound   = 0xC000003A
	statusSharingViolation     = 0xC0000043
	statusLogonFailure         = 0xC000006D
	statusAccountRestriction   = 0xC000006E
	statusInvalidLogonHours    = 0xC000006F
	statusInvalidWorkstation   = 0xC0000070
	statusPasswordExpired      = 0xC0000071
	statusAccountDisabled      = 0xC0000072
	statusFileIsADirectory     = 0xC00000BA
	statusNetworkNameDeleted   = 0xC00000C9
	statusBadNetworkName       = 0xC00000CC
	statusNotADirectory        = 0xC0000103
	statusLogonTypeNotGranted  = 0xC000015B
	statusTrustedRelationship  = 0xC000018D
	statusPasswordMustChange   = 0xC0000224
	statusAccountLockedOut     = 0xC0000234
	statusObjectNameCollision  = 0xC0000035
	statusInsufficientResource = 0xC000009A
)

// classify turns a failure from the SMB stack into something worth showing.
//
// account is the identity a message may name out loud, which is not the same
// as the identity the attempt was made with — see Host.nameable. Callers pass
// the empty string when the account is the router's own, because these
// messages are read by anonymous visitors from the internet.
func classify(err error, account string) error {
	if err == nil {
		return nil
	}
	var coded *Error
	if errors.As(err, &coded) {
		return coded
	}

	if errors.Is(err, context.Canceled) {
		return &Error{Code: CodeBusy, Message: "That request was cancelled.", Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{
			Code:    CodeUnreachable,
			Message: "The file server took too long to answer.",
			Err:     err,
		}
	}

	var response *smb2.ResponseError
	if errors.As(err, &response) {
		return classifyStatus(response.Code, account, err)
	}

	// os.ErrNotExist arrives from the VFS wrapper for some lookups rather than
	// as a ResponseError.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
		return &Error{Code: CodeNotFound, Message: "That folder is no longer there.", Err: err}
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, os.ErrPermission) {
		return deniedError(account, err)
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return &Error{
			Code:    CodeUnreachable,
			Message: "The file server isn't answering.",
			Err:     err,
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return &Error{
			Code:    CodeUnreachable,
			Message: "The file server isn't answering.",
			Err:     err,
		}
	}

	return &Error{Code: CodeInternal, Message: "Something went wrong reading that.", Err: err}
}

func classifyStatus(status uint32, account string, err error) *Error {
	switch status {
	case statusAccessDenied, statusLogonTypeNotGranted:
		return deniedError(account, err)

	case statusLogonFailure, statusAccountRestriction, statusInvalidLogonHours,
		statusInvalidWorkstation, statusTrustedRelationship:
		return &Error{
			Code:    CodeAuthFailed,
			Message: "Those credentials were rejected by the file server.",
			Err:     err,
		}
	case statusPasswordExpired, statusPasswordMustChange:
		return &Error{
			Code:    CodeAuthFailed,
			Message: "That account's password has expired and needs changing before it can be used here.",
			Err:     err,
		}
	case statusAccountDisabled:
		return &Error{Code: CodeAuthFailed, Message: "That account is disabled.", Err: err}
	case statusAccountLockedOut:
		return &Error{
			Code:    CodeAuthFailed,
			Message: "That account is locked out. Wait for the lockout to expire before trying again.",
			Err:     err,
		}

	case statusBadNetworkName:
		return &Error{
			Code:    CodeNoSuchShare,
			Message: "There's no share by that name on this host.",
			Err:     err,
		}
	case statusNetworkNameDeleted:
		return &Error{
			Code:    CodeNoSuchShare,
			Message: "That share was disconnected while it was being read.",
			Err:     err,
		}

	case statusNoSuchFile, statusObjectNameNotFound, statusObjectPathNotFound:
		return &Error{Code: CodeNotFound, Message: "That's no longer there.", Err: err}
	case statusNotADirectory:
		return &Error{Code: CodeNotFound, Message: "That's a file, not a folder.", Err: err}
	case statusFileIsADirectory:
		return &Error{Code: CodeNotFound, Message: "That's a folder, not a file.", Err: err}

	case statusSharingViolation, statusObjectNameCollision:
		return &Error{
			Code:    CodeBusy,
			Message: "That file is in use on the server right now. Try again shortly.",
			Err:     err,
		}
	case statusInsufficientResource:
		return &Error{
			Code:    CodeBusy,
			Message: "The file server is out of resources right now. Try again shortly.",
			Err:     err,
		}
	}

	return &Error{
		Code:    CodeInternal,
		Message: "The file server refused that for a reason it didn't explain.",
		Err:     err,
	}
}

// deniedError phrases a refusal.
//
// It names the account only when the visitor supplied it, which is the whole
// of the rule. Naming their own username answers the obvious question with
// something they already know. Naming the router's account instead publishes a
// campus enrolment number — a real person's — to anyone who clicks a locked
// folder on a page that has no login and is reachable from the internet.
func deniedError(account string, err error) *Error {
	message := "This folder isn't shared with the account this browser uses."
	if account != "" {
		message = "This folder isn't shared with " + account +
			", the account you signed in with."
	}
	return &Error{Code: CodeDenied, Message: message, Err: err}
}
