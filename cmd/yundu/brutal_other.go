//go:build !linux

package main

import (
	"errors"
	"net"
)

func applyBrutalToConn(conn net.Conn, cfg *brutalConfig) error {
	return errors.New("tcp brutal is linux-only")
}
