//go:build !linux

package main

import "net"

func peerUIDFromConn(c net.Conn) (uint32, bool) {
	return 0, false
}

func validateRootOwnedInstaller(path string) error {
	return nil
}
