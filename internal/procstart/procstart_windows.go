//go:build windows

package procstart

import (
	"errors"
	"fmt"
	"strconv"
	"syscall"
)

const (
	processQueryLimitedInformation = 0x1000
	errorInvalidParameter          = syscall.Errno(87) // OpenProcess: no such pid
	stillActive                    = 259
)

// StartTime returns the creation time of the live process pid, in 100ns
// intervals since 1601 as a decimal string.
func StartTime(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d: %w", pid, ErrNotFound)
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		if errors.Is(err, errorInvalidParameter) {
			return "", fmt.Errorf("pid %d: %w", pid, ErrNotFound)
		}
		return "", fmt.Errorf("open process %d: %w", pid, err)
	}
	defer syscall.CloseHandle(h)

	// A handle can outlive its process, so an open handle does not prove it is running.
	var exitCode uint32
	if err := syscall.GetExitCodeProcess(h, &exitCode); err != nil {
		return "", fmt.Errorf("exit code for pid %d: %w", pid, err)
	}
	if exitCode != stillActive {
		return "", fmt.Errorf("pid %d has exited: %w", pid, ErrNotFound)
	}

	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", fmt.Errorf("process times for pid %d: %w", pid, err)
	}
	ticks := int64(creation.HighDateTime)<<32 | int64(creation.LowDateTime)
	return strconv.FormatInt(ticks, 10), nil
}
