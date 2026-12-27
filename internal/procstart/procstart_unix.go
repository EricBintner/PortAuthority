//go:build !windows

package procstart

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// StartTime returns the OS-reported start time string for pid.
// It returns ErrNotFound if pid is invalid or no such process exists, and a
// different error if the lookup itself failed (for example, ps timed out).
func StartTime(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d: %w", pid, ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	start := strings.TrimSpace(string(out))
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("ps lstart for pid %d: %w", pid, ctx.Err())
		}
		// ps exits non-zero with no output when the pid does not exist.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.Exited() && start == "" {
			return "", fmt.Errorf("pid %d: %w", pid, ErrNotFound)
		}
		return "", fmt.Errorf("ps lstart for pid %d: %w", pid, err)
	}
	if start == "" {
		return "", fmt.Errorf("pid %d: %w", pid, ErrNotFound)
	}
	return start, nil
}
