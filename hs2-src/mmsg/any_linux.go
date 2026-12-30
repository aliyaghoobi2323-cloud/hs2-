//go:build linux

package mmsg

import (
	"encoding/binary"
	"net/netip"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Sockaddr is a kernel address of either family (the IPv6 one is the larger).
type Sockaddr struct {
	sa unix.RawSockaddrInet6
	n  uint32
}

// SockaddrOf is a's kernel form.
func SockaddrOf(a netip.AddrPort) *Sockaddr {
	s := &Sockaddr{}
	if a.Addr().Is4() {
		s4 := (*unix.RawSockaddrInet4)(unsafe.Pointer(&s.sa))
		s4.Family, s4.Addr, s.n = unix.AF_INET, a.Addr().As4(), unix.SizeofSockaddrInet4
	} else {
		s.sa.Family, s.sa.Addr, s.n = unix.AF_INET6, a.Addr().As16(), unix.SizeofSockaddrInet6
	}
	binary.BigEndian.PutUint16((*[2]byte)(unsafe.Pointer(&s.sa.Port))[:], a.Port()) // same offset in both
	return s
}

// AddrPort is the address back (no zone).
func (s *Sockaddr) AddrPort() netip.AddrPort {
	port := binary.BigEndian.Uint16((*[2]byte)(unsafe.Pointer(&s.sa.Port))[:])
	if s.sa.Family == unix.AF_INET {
		return netip.AddrPortFrom(netip.AddrFrom4((*unix.RawSockaddrInet4)(unsafe.Pointer(&s.sa)).Addr), port)
	}
	return netip.AddrPortFrom(netip.AddrFrom16(s.sa.Addr), port)
}

// SendTo is Send to an address of either family.
func (b *Batch) SendTo(rc syscall.RawConn, bufs [][]byte, to *Sockaddr) (int, error) {
	n := b.fill(bufs, nil, nil)
	for i := 0; i < n; i++ {
		b.hdrs[i].hdr.Name, b.hdrs[i].hdr.Namelen = (*byte)(unsafe.Pointer(&to.sa)), to.n
	}
	return b.sendFilled(rc, n)
}

// RecvFrom reads up to len(bufs) waiting datagrams (it waits for the first):
// sizes[i] and from[i] are datagram i's length and source, either family.
func (b *Batch) RecvFrom(rc syscall.RawConn, bufs [][]byte, sizes []int, from []Sockaddr) (int, error) {
	n := b.fill(bufs, nil, nil)
	for i := 0; i < n; i++ {
		b.hdrs[i].hdr.Name, b.hdrs[i].hdr.Namelen = (*byte)(unsafe.Pointer(&from[i].sa)), unix.SizeofSockaddrInet6
	}
	return b.recvFilled(rc, n, sizes)
}
