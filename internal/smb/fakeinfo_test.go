package smb

import (
	"io/fs"
	"os"
	"time"
)

// fakeInfo stands in for the os.FileInfo values an SMB directory read returns.
type fakeInfo struct {
	name  string
	dir   bool
	size  int64
	mtime time.Time
}

func (f fakeInfo) Name() string { return f.name }
func (f fakeInfo) Size() int64  { return f.size }
func (f fakeInfo) Mode() fs.FileMode {
	if f.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (f fakeInfo) ModTime() time.Time { return f.mtime }
func (f fakeInfo) IsDir() bool        { return f.dir }
func (f fakeInfo) Sys() any           { return nil }

func toFileInfos(infos []fakeInfo) []os.FileInfo {
	out := make([]os.FileInfo, len(infos))
	for i, info := range infos {
		out[i] = info
	}
	return out
}
