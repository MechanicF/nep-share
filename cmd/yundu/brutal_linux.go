//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"math"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// tcp-brutal sockopt numbers (apernet/tcp-brutal). TCP_CONGESTION is the
// standard 13; the params struct is { uint64 rate_bytes_per_sec;
// uint32 gain_x10 } little-endian, as verified by nep-kernel install.sh
// (struct.pack("<QI", rate, 15)).
const (
	tcpBrutalParams  = 23301
	tcpBrutalVersion = 23302
)

func applyBrutalToConn(conn net.Conn, cfg *brutalConfig) error {
	if conn == nil || cfg == nil || cfg.upMbps <= 0 {
		return errors.New("brutal not configured")
	}
	sc, ok := conn.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return errors.New("connection does not expose raw socket")
	}
	rawConn, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	rate := uint64(cfg.upMbps) * 1000000 / 8 // bytes/s
	var params [12]byte
	binary.LittleEndian.PutUint64(params[0:8], rate)
	gain := cfg.gain
	if gain < 0 {
		gain = 0
	}
	if gain > math.MaxUint32 {
		gain = math.MaxUint32
	}
	binary.LittleEndian.PutUint32(params[8:12], uint32(gain)) // #nosec G115 -- gain clamped to uint32 range above

	var ctrlErr error
	if err := rawConn.Control(func(fd uintptr) {
		if fd > math.MaxInt {
			ctrlErr = unix.EINVAL
			return
		}
		// Switch congestion control, then set params immediately; on
		// params failure revert to bbr (parameter-less brutal caps ~1Mbps).
		if err := unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, "brutal"); err != nil {
			ctrlErr = err
			return
		}
		if err := setsockoptBytes(int(fd), unix.IPPROTO_TCP, tcpBrutalParams, params[:]); err != nil {
			ctrlErr = err
			// Best effort: revert to bbr so we don't strand the
			// connection on parameter-less brutal.
			_ = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, "bbr")
			return
		}
	}); err != nil {
		return err
	}
	return ctrlErr
}

func setsockoptBytes(fd, level, opt int, value []byte) error {
	if len(value) == 0 {
		return unix.EINVAL
	}
	_, _, errno := unix.Syscall6(
		unix.SYS_SETSOCKOPT,
		uintptr(fd),
		uintptr(level),
		uintptr(opt),
		uintptr(unsafe.Pointer(&value[0])),
		uintptr(len(value)),
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// outboundDialControl pins BBR on agent-originated sockets. Errors are
// ignored: if BBR is unavailable the socket keeps the system default,
// which is still never Brutal unless sysctl says so.
func outboundDialControl(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		if fd <= math.MaxInt {
			_ = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, "bbr")
		}
	})
	return nil
}
