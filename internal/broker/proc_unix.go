//go:build !windows

package broker

import "syscall"

func sendProcessSignal(pid, pgid int, sigName string, killGroup bool) error {
	sig := syscall.SIGTERM
	if sigName == "SIGKILL" || sigName == "KILL" {
		sig = syscall.SIGKILL
	}
	if pgid > 1 && (killGroup || pgid == pid) {
		// Signal the whole process group when owned by a managed `pa run` group or group leader.
		if err := syscall.Kill(-pgid, sig); err == nil {
			return nil
		}
	}
	if pid <= 1 {
		return syscall.ESRCH
	}
	return syscall.Kill(pid, sig)
}
