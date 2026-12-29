//go:build linux

package main

import (
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Outbound (origin/master) dials must never inherit Brutal: the dialer
// pins BBR explicitly. Skips on kernels without BBR.
func TestOutboundDialerPinsBBR(t *testing.T) {
	// CI runners and stock kernels may not load the bbr module; the
	// production nodes run kernels with bbr available, where this
	// assertion stays enforced.
	if avail, err := os.ReadFile("/proc/sys/net/ipv4/tcp_available_congestion_control"); err == nil {
		found := false
		for _, name := range strings.Fields(string(avail)) {
			if name == "bbr" {
				found = true
			}
		}
		if !found {
			t.Skipf("kernel has no bbr (available: %s)", strings.TrimSpace(string(avail)))
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			time.Sleep(2 * time.Second)
		}
	}()
	conn, err := newOutboundDialer(5*time.Second, -1).Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sc, ok := conn.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		t.Skip("no raw conn")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got string
	var ctrlErr error
	_ = raw.Control(func(fd uintptr) {
		got, ctrlErr = unix.GetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION)
	})
	if ctrlErr != nil {
		t.Skipf("getsockopt TCP_CONGESTION: %v", ctrlErr)
	}
	got = strings.TrimRight(got, "\x00")
	if got != "bbr" {
		t.Fatalf("outbound congestion = %q, want bbr (brutal must stay client-side)", got)
	}
}
