//go:build windows

package procstart

import (
	"fmt"
	"os"
)

// StartTime verifies that pid refers to a process on Windows and returns a
// deterministic synthetic identifier derived from the PID.
func StartTime(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return "", fmt.Errorf("find process %d: %w", pid, err)
	}
	if p == nil {
		return "", fmt.Errorf("process %d not found", pid)
	}
	return fmt.Sprintf("pid-%d", pid), nil
}
