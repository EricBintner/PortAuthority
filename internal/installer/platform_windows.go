//go:build windows

package installer

import "os"

func checkVolumeReadOnly(volRoot string) bool {
	return false
}

func isExecutableFile(info os.FileInfo) bool {
	return info.Mode().IsRegular()
}
