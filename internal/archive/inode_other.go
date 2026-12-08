//go:build !unix

package archive

import "io/fs"

// inodeKey identifies one inode, so several names for the same file can be
// recognised as hardlinks.
type inodeKey struct {
	dev uint64
	ino uint64
}

// hardlinkKey always reports no inode: platforms without unix stat have no
// hardlink identity to compare, so every file is archived on its own.
func hardlinkKey(fs.FileInfo) (inodeKey, bool) {
	return inodeKey{}, false
}
