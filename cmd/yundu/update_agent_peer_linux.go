//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func peerUIDFromConn(c net.Conn) (uint32, bool) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, false
	}
	rc, err := uc.SyscallConn()
	if err != nil {
		return 0, false
	}
	var uid uint32
	var found bool
	err = rc.Control(func(fd uintptr) {
		ucred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			return
		}
		uid = ucred.Uid
		found = true
	})
	if err != nil {
		return 0, false
	}
	return uid, found
}

func validateRootOwnedInstaller(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("installer 是符号链接")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("无法获取 installer 文件系统信息")
	}
	if st.Uid != 0 {
		return fmt.Errorf("installer 属主不是 root")
	}
	if info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("installer 可被 group 或 other 写入")
	}
	return nil
}
