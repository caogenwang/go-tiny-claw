//go:build darwin && !ios

package workflowstore

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

func canonicalDir(dir string) string {
	// macOS provides these root-owned system aliases. Do not resolve arbitrary
	// symlinks, or aliases supplied as the store directory itself.
	for _, base := range []string{"/var", "/tmp"} {
		if strings.HasPrefix(dir, base+"/") {
			if dst, err := os.Readlink(base); err == nil && dst == "private"+base {
				return "/private" + dir
			}
		}
	}
	return dir
}

// macOS ACLs can grant access independently of the POSIX mode bits. Reject
// explicit ACLs on private store objects rather than trying to evaluate them.
func checkPrivateACL(file *os.File) error {
	const extendedSecurity = 0x00400000 // ATTR_CMN_EXTENDED_SECURITY
	const reportFullSize = 4            // FSOPT_REPORT_FULLSIZE
	attrs := struct {
		count, reserved                       uint16
		common, volume, directory, file, fork uint32
	}{count: 5, common: extendedSecurity}
	// The fixed portion of the response is the total length, the attribute
	// data offset, and the data length. We need only know if any data exists.
	var stat [3]uint32
	_, _, errno := syscall.Syscall6(syscall.SYS_FGETATTRLIST, file.Fd(), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&stat)), unsafe.Sizeof(stat), reportFullSize, 0)
	runtime.KeepAlive(file)
	if errno != 0 {
		return fmt.Errorf("%w: cannot inspect access control list: %v", errUnsafe, errno)
	}
	if stat[0] != uint32(unsafe.Sizeof(stat)) || stat[2] != 0 {
		return fmt.Errorf("%w: explicit access control list", errUnsafe)
	}
	return nil
}

func checkLocal(dir *os.File) error {
	const mntLocal = 0x00001000 // MNT_LOCAL from <sys/mount.h>.
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return fmt.Errorf("workflowstore: inspect filesystem: %w", err)
	}
	if fs.Flags&mntLocal == 0 {
		return fmt.Errorf("%w: directory must be on a local filesystem", errUnsafe)
	}
	return nil
}
