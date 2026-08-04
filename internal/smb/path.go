package smb

import (
	"strings"
	"unicode/utf8"
)

// Path limits. Windows caps a single component at 255 characters; the total is
// bounded so a crafted request cannot make the server allocate a long path or
// spend time walking one.
const (
	maxComponent = 255
	maxPath      = 4096
	maxDepth     = 64
)

// Path is a canonical location inside one host: a share name and an optional
// path beneath it.
//
// The zero value means "the host itself", which lists its shares.
type Path struct {
	// Share is the share name, empty at the host root.
	Share string
	// Rest is the path below the share, in slash form, without leading or
	// trailing separators. Empty means the share's own root.
	Rest string
}

// Root reports whether p addresses the host itself rather than anything inside
// a share.
func (p Path) Root() bool { return p.Share == "" }

// SMB renders Rest in the form the wire protocol uses. The share is not part of
// it: a share is mounted separately, and paths are always relative to its root.
func (p Path) SMB() string {
	return strings.ReplaceAll(p.Rest, "/", `\`)
}

// String renders the whole path in slash form, the way it travels in a URL and
// appears in a breadcrumb.
func (p Path) String() string {
	if p.Share == "" {
		return ""
	}
	if p.Rest == "" {
		return p.Share
	}
	return p.Share + "/" + p.Rest
}

// Child returns the path of an entry inside p.
func (p Path) Child(name string) Path {
	switch {
	case p.Share == "":
		return Path{Share: name}
	case p.Rest == "":
		return Path{Share: p.Share, Rest: name}
	default:
		return Path{Share: p.Share, Rest: p.Rest + "/" + name}
	}
}

// ParsePath canonicalises a client-supplied path and refuses anything that
// could address a file the caller did not name.
//
// This is the only traversal defence in the system, and it has to be, because
// the SMB client below normalises `/` to `\` without ever resolving `..` — a
// path containing one is passed to the server verbatim. So rather than
// resolving traversal, this rejects it outright: there is no legitimate reason
// for a browser to ask for `..`, since the UI computes parent paths itself.
//
// Rejected, each for its own reason:
//
//   - `..` and `.` — traversal, and the only forms that make a cleaned path
//     mean something other than what it looks like.
//   - `\` — the SMB separator. Accepting it would mean two separator alphabets
//     and a component that looks atomic here but splits on the wire.
//   - NUL and other control characters — truncate the path in a C string, and
//     are not legal in a Windows filename.
//   - `*` and `?` — SMB directory queries are pattern-based, so a wildcard in a
//     component is a request for a set of files rather than the one named.
//   - `:` — the alternate data stream separator, which addresses hidden content
//     attached to a file the caller can otherwise see.
//   - `<`, `>`, `"`, `|` — not legal in Windows filenames; their presence means
//     the request was constructed rather than clicked.
func ParsePath(raw string) (Path, error) {
	if len(raw) > maxPath {
		return Path{}, &Error{Code: CodeInvalidPath, Message: "that path is too long"}
	}
	if !utf8.ValidString(raw) {
		return Path{}, &Error{Code: CodeInvalidPath, Message: "that path is not valid text"}
	}

	var components []string
	for _, component := range strings.Split(raw, "/") {
		// Empty components come from leading, trailing, and doubled slashes.
		// They address nothing, so they are dropped rather than refused —
		// "/Share/" and "Share" are the same place.
		if component == "" {
			continue
		}
		if err := checkComponent(component); err != nil {
			return Path{}, err
		}
		components = append(components, component)
	}

	if len(components) > maxDepth {
		return Path{}, &Error{Code: CodeInvalidPath, Message: "that path is nested too deeply"}
	}
	if len(components) == 0 {
		return Path{}, nil
	}
	return Path{Share: components[0], Rest: strings.Join(components[1:], "/")}, nil
}

func checkComponent(component string) error {
	if component == "." || component == ".." {
		return &Error{
			Code:    CodeInvalidPath,
			Message: "that path tries to step outside the folder it names",
		}
	}
	if len(component) > maxComponent {
		return &Error{Code: CodeInvalidPath, Message: "a name in that path is too long"}
	}
	for _, r := range component {
		if r < 0x20 || r == 0x7f {
			return &Error{Code: CodeInvalidPath, Message: "that path contains a control character"}
		}
		if strings.ContainsRune(`\*?:<>"|`, r) {
			return &Error{
				Code:    CodeInvalidPath,
				Message: "that path contains a character a file name cannot hold",
			}
		}
	}
	// Trailing dots and spaces are silently stripped by Windows, so a component
	// ending in one can name a different file than it appears to.
	if trimmed := strings.TrimRight(component, ". "); trimmed != component {
		return &Error{
			Code:    CodeInvalidPath,
			Message: "that path contains a name ending in a dot or a space",
		}
	}
	return nil
}

// safeName reports whether a name returned by a server can be shown and
// navigated into.
//
// Servers are not trusted to return sane names: `.` and `..` always appear in a
// directory listing and are navigation, not content, and anything containing a
// separator would build a path that means something other than the entry it
// came from.
func safeName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return checkComponent(name) == nil
}
