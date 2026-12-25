//go:build windows

package main

import (
	"net"
	"os/exec"
)

func listenUnixSocket(_ string) (net.Listener, error) {
	return nil, nil
}

func openBrowserURL(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
}
