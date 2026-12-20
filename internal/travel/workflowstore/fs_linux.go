//go:build linux && !android

package workflowstore

import (
	"fmt"
	"os"
	"syscall"
)

func canonicalDir(dir string) string { return dir }

// POSIX ACLs on supported Linux filesystems are constrained by the group
// permission bits; 0700/0600 therefore disallow other principals' access.
func checkPrivateACL(_ *os.File) error { return nil }

func checkLocal(dir *os.File) error {
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return fmt.Errorf("workflowstore: inspect filesystem: %w", err)
	}
	// Linux has no generic equivalent of MNT_LOCAL. Accept common local
	// filesystems and fail closed for unknown, remote and arbitrary FUSE mounts.
	switch uint32(fs.Type) {
	case 0xef53, // ext2/3/4
		0x58465342, // XFS
		0x9123683e, // Btrfs
		0xf2f52010, // F2FS
		0x2fc12fc1, // ZFS
		0x858458f6, // ramfs
		0x01021994, // tmpfs
		0x794c7630: // overlayfs (e.g. Linux container local storage)
		return nil
	default:
		return fmt.Errorf("%w: unsupported local filesystem (type %#x)", errUnsafe, uint32(fs.Type))
	}
}
