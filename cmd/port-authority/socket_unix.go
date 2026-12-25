//go:build !windows

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
)

func listenUnixSocket(sockPath string) (net.Listener, error) {
	// daemon.lock already guarantees single-instance; remove any stale socket file.
	if err := os.Remove(sockPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale socket %s: %w", sockPath, err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod unix socket %s: %w", sockPath, err)
	}
	return ln, nil
}

func openBrowserURL(u string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("open", u)
	} else {
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}
