//go:build linux || darwin

package tools

import (
	"os"
	"syscall"
)

func SingleLink(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
