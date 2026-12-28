//go:build !linux

package main

import (
	"errors"
	"net"
	"syscall"
)

func applyBrutalToConn(conn net.Conn, cfg *brutalConfig) error {
	return errors.New("tcp brutal is linux-only")
}

// outboundDialControl is a no-op off Linux.
func outboundDialControl(_, _ string, _ syscall.RawConn) error { return nil }
