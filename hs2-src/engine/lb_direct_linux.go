package engine

import "github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"

// connUp: the kernel still has the connection established (a peer that closed
// or reset a parked one shows here without reading from it).
func connUp(car *tlscarrier.Carrier) bool {
	tc := car.TCPConn()
	if tc == nil {
		return true
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return false
	}
	up := false
	rc.Control(func(fd uintptr) {
		if i, e := tcpInfo(int(fd)); e == nil {
			up = i.State == 1 // TCP_ESTABLISHED
		}
	})
	return up
}
