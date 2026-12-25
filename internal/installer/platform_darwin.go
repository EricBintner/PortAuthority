//go:build darwin

package installer

import (
	"os"
	"syscall"
)

// mntReadOnly matches MNT_RDONLY in macOS <sys/mount.h>.
const mntReadOnly = 0x1

func checkVolumeReadOnly(volRoot string) bool {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(volRoot, &stat); err == nil {
		if stat.Flags&mntReadOnly != 0 {
			return true
		}
	}
	info, err := os.Stat(volRoot)
	if err == nil && info.Mode().Perm()&0o222 == 0 {
		return true
	}
	return false
}

func isExecutableFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
