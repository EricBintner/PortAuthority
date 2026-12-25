//go:build windows

package broker

import "os"

func sendProcessSignal(pid, pgid int, sigName string, killGroup bool) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
