//go:build !darwin && !windows

package installer

import "os"

func checkVolumeReadOnly(volRoot string) bool {
	info, err := os.Stat(volRoot)
	if err == nil && info.Mode().Perm()&0o222 == 0 {
		return true
	}
	return false
}

func isExecutableFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
