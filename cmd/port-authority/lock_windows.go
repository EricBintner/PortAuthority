//go:build windows

package main

import "os"

func acquireDaemonLock(_ string) (*os.File, error) {
	return nil, nil
}

func releaseDaemonLock(_ *os.File) {}
