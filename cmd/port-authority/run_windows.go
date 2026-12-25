//go:build windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
)

func configureChildProcessGroup(cmd *exec.Cmd) {}

func forwardSignals(cmd *exec.Cmd) func() {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			}
		}
	}()
	return func() {
		signal.Stop(sigCh)
		close(done)
	}
}
