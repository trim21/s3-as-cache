//go:build unix

package archive

import (
	"io/fs"
	"syscall"
)

// inodeKey identifies one inode, so several names for the same file can be
// recognised as hardlinks.
type inodeKey struct {
	dev uint64
	ino uint64
}

// hardlinkKey reports the inode behind info when other names may share it.
func hardlinkKey(info fs.FileInfo) (inodeKey, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink < 2 {
		return inodeKey{}, false
	}
	return inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}
