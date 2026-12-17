//go:build linux

package engine

import "syscall"

const ipBindAddressNoPort = 24 // IP_BIND_ADDRESS_NO_PORT (linux/in.h)

// bindNoPort: the dial's bind(127.0.0.x:0) reserves no port; connect() picks
// it by the 4-tuple (l552, exitspread.go).
func bindNoPort(_, _ string, rc syscall.RawConn) error {
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipBindAddressNoPort, 1)
	}); err != nil {
		return err
	}
	return serr
}
