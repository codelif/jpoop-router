// Package smb reads campus SMB shares on behalf of a web visitor.
//
// It is a client, not a mount. Nothing here touches the kernel's CIFS layer:
// both systemd units in this project block the mount syscalls outright, and
// shelling out to smbclient would put a fork on the request path, which the
// rest of the router deliberately avoids. A userspace SMB2 client needs
// neither privilege, so the console process can do this itself while staying
// as unprivileged as it was.
//
// Everything here is read-only. There is no create, rename, delete, or write
// path, and adding one would be a change of kind rather than of degree: the
// service reads with a shared account that many people reach anonymously, so
// the only safe thing it can do with that account is look.
package smb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"regexp"
	"strings"
	"time"
)

// AuthMode says where the credentials for a host come from.
type AuthMode string

const (
	// AuthRouter means the router holds an account and uses it for everyone.
	// Visitors browse this host without signing in.
	AuthRouter AuthMode = "router"
	// AuthUser means each visitor supplies their own credentials, which are
	// held in memory for their session and nowhere else.
	AuthUser AuthMode = "user"
)

// Host is one browsable server. The set of hosts is fixed by configuration:
// there is no way to ask this package for an address that was not configured,
// which is the point — a file browser that accepts an arbitrary host is a
// proxy, and this one is deliberately not.
type Host struct {
	// ID is the stable identifier used in URLs.
	ID string
	// Label is what the interface shows.
	Label string
	// Address is the host or host:port to dial. Port 445 is assumed.
	Address string
	// Auth says whose credentials are used.
	Auth AuthMode
	// Shares, when non-empty, is the only set of shares this host will offer.
	// Empty means ask the server what it has.
	Shares []string

	// Featured, when non-empty, is what a host's root shows before anyone asks
	// for more. Unlike Shares it hides nothing: the caller drops this field to
	// get the server's own list.
	//
	// It exists because a campus file server's share list is mostly doors that
	// do not open. On fileserver2, five of 218 shares are readable by the
	// account this browser uses and three of those hold anything, so the
	// unfiltered list is 215 rows that do nothing but bury the three that work.
	Featured []string

	// Personal matches share names that belong to one person, which are shown
	// only to that person. Nil shows every share.
	Personal *regexp.Regexp
	// PersonalPrefixes are prefixes a visitor's own share may carry in
	// addition to their bare username.
	PersonalPrefixes []string
}

// hidden reports whether a share belongs to somebody other than username.
//
// The comparison is by whole name, never by prefix or substring: a share is
// this visitor's or it is not, and a rule that merely resembles their username
// would show them a stranger's folder — which is exactly what the filter is
// there to stop.
//
// Hiding is presentation only. The file server decides what can actually be
// read, and refuses these to this visitor whether or not they are listed. What
// this buys is a share list of the two dozen things anyone came for instead of
// ten thousand names of people they do not know.
func (h Host) hidden(name, username string) bool {
	if h.Personal == nil || !h.Personal.MatchString(name) {
		return false
	}
	if username == "" {
		return true
	}
	if name == username {
		return false
	}
	for _, prefix := range h.PersonalPrefixes {
		if name == prefix+username {
			return false
		}
	}
	return true
}

// nameable returns the account a message about this host may name out loud,
// or the empty string when naming it would tell a visitor something about the
// router rather than about themselves.
//
// The distinction is the whole of it. On a user-authenticated host the account
// is the one the visitor typed a moment ago, and naming it answers the obvious
// question — denied to whom? — with something they already know.
//
// On a router-authenticated host it is the router's own campus account, this
// page has no gate on it, and the hostname is reachable from the internet. So
// "this folder isn't shared with 2401030223" publishes a real person's
// enrolment number to anyone who clicks a locked folder, which is a fact about
// the operator that no visitor needs and cannot act on.
func (h Host) nameable(cred Credential) string {
	if h.Auth == AuthUser {
		return cred.Username
	}
	return ""
}

// Addr returns the dial address, defaulting the port.
func (h Host) Addr() string {
	if strings.Contains(h.Address, ":") && !strings.HasSuffix(h.Address, "]") {
		return h.Address
	}
	return h.Address + ":445"
}

// Credential is one SMB identity.
//
// The password lives in this struct, in memory, for as long as a request or a
// visitor's session needs it. It is never logged, never written to the
// database, never carried over the control socket, and the String method below
// exists so that a struct printed by accident does not become the exception.
type Credential struct {
	Username string
	Password string
	Domain   string
}

// String redacts the password.
//
// Go's %v and %+v reach for this method, so a Credential that ends up in a log
// line or an error through some path nobody anticipated still does not spill.
// This is cheap insurance for a promise made to every visitor who types their
// own password into this thing.
func (c Credential) String() string {
	if c.Username == "" {
		return "smb.Credential(none)"
	}
	return "smb.Credential(" + c.Username + ", password redacted)"
}

// GoString redacts the password under %#v as well.
func (c Credential) GoString() string { return c.String() }

// Empty reports whether the credential names nobody.
func (c Credential) Empty() bool { return c.Username == "" }

// Fingerprint is a stable identity for cache and pool keys.
//
// It covers the password as well as the name, so that a visitor who signs in
// again with a corrected password does not inherit the sessions or the cached
// listings of the attempt that was rejected. It is a hash rather than the
// values themselves because these keys are held in maps that get iterated,
// counted, and occasionally printed while debugging.
func (c Credential) Fingerprint() string {
	sum := sha256.Sum256([]byte(c.Domain + "\x00" + c.Username + "\x00" + c.Password))
	return hex.EncodeToString(sum[:16])
}

// Entry is one row of a directory listing.
//
// Size and MTime are what the request asked for and are carried for every
// entry; a directory reports no size, because computing one means walking it,
// which on a campus link is minutes of round trips for a number nobody needs.
type Entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
	// Size is in bytes, and is zero for a directory.
	Size int64 `json:"size"`
	// MTime is a unix timestamp, zero when the server did not give one.
	MTime int64 `json:"mtime"`
}

// Listing is the result of reading one directory.
type Listing struct {
	Entries []Entry `json:"entries"`
	// Truncated is set when the directory held more entries than were
	// returned. A single directory with a hundred thousand files should not
	// become a multi-megabyte response on a metered uplink.
	Truncated bool `json:"truncated"`
	// More is set when this is a host's root answered from Featured, so the
	// server has shares beyond the ones listed. It is what lets the page offer
	// the full list without pretending the short one is everything.
	More bool `json:"more,omitempty"`
}

// File is an open file, positioned for reading.
//
// It is an io.ReadSeeker rather than an io.Reader because http.ServeContent
// needs to seek to satisfy a Range request, and Range is what lets an
// interrupted download of a large file resume instead of starting over.
type File interface {
	io.ReadSeeker
	io.Closer
	// Size is the file's length in bytes.
	Size() int64
	// ModTime is when it last changed.
	ModTime() time.Time
}

// Backend reads from a host.
//
// The interface exists so the console can run with no file server on the
// network. `make dev` selects the memory backend and gets a fixed tree,
// including a folder that always denies, which is the one behaviour that is
// otherwise awkward to exercise deliberately.
type Backend interface {
	// List reads a directory. A root path lists the host's shares.
	List(ctx context.Context, host Host, cred Credential, path Path) (Listing, error)
	// Open returns a file for reading. The caller must close it.
	Open(ctx context.Context, host Host, cred Credential, path Path) (File, error)
	// Close releases every pooled connection.
	Close() error
}

// maxEntries bounds one listing.
const maxEntries = 2000
