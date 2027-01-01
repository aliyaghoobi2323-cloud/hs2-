package tou

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A carrier with proto "gre": the same datagrams, each behind a four byte GRE
// header (no flags, type 0x6558) in IP protocol 47 (IPv4 or IPv6), for routes that drop TCP
// and UDP. There are no ports: every such path has a raw socket of its own
// with port 0 everywhere, the kernel hands each a copy of all GRE to its local
// address, a filter drops what is not from the peer or not of this form, and
// the keys (bound to the inner pair) tell the paths between two hosts apart.
//
// The socket is not connected: with the ip_gre module loaded the peer's kernel
// answers with ICMP(v6) port unreachable, and a connected socket would report it
// as an error of the next call.
type greConn struct {
	*net.IPConn
	to *net.IPAddr
}

func listenGRE(local, remote netip.Addr) (*greConn, error) {
	c, err := net.ListenIP(map[bool]string{true: "ip4:47", false: "ip6:47"}[local.Is4()], &net.IPAddr{IP: local.AsSlice()})
	if errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("proto gre needs CAP_NET_RAW (root, or the capability in the service): %w", err)
	}
	if err != nil {
		return nil, err
	}
	rc, err := c.SyscallConn()
	if err == nil {
		err = greFilter(rc, remote)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return &greConn{c, &net.IPAddr{IP: remote.AsSlice()}}, nil
}

// sendTo: the same from a socket of another local address (split_linux.go).
func (g *greConn) sendTo(b []byte, to *net.IPAddr) error {
	_, err := g.WriteToIP(append(greHead(make([]byte, 0, greLen+len(b))), b...), to)
	return err
}

func greFilter(rc syscall.RawConn, remote netip.Addr) error {
	f := greFilter6(remote)
	if remote.Is4() {
		f = greFilter4(remote)
	}
	var err error
	if e := rc.Control(func(fd uintptr) {
		err = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
	}); e != nil {
		return e
	}
	return err
}

func greFilter4(remote netip.Addr) []unix.SockFilter {
	a := remote.As4()
	return []unix.SockFilter{ // the packet starts with its IP header
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 12},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]), Jf: 4},
		{Code: unix.BPF_LDX | unix.BPF_B | unix.BPF_MSH, K: 0},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_IND, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: greType, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0xffffffff},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0},
	}
}

// greFilter6: here the packet starts behind its IP headers; the source address
// is read from the IPv6 header with the kernel's network header offset.
func greFilter6(remote netip.Addr) []unix.SockFilter {
	const netOff = 0xfff00000 // SKF_NET_OFF
	a := remote.As16()
	f := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: greType, Jf: 9},
	}
	for i := range 4 {
		f = append(f, unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: netOff + 8 + uint32(i)*4},
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: binary.BigEndian.Uint32(a[i*4:]), Jf: uint8(7 - 2*i)})
	}
	return append(f, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: 0xffffffff}, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: 0})
}

// send is one datagram outside the batches (hellos, pings).
func (g *greConn) send(b []byte) error {
	return g.sendTo(b, g.to)
}

// greWrap copies datagrams behind GRE headers into room, which it returns.
func greWrap(room [][]byte, bufs [][]byte) [][]byte {
	for len(room) < len(bufs) {
		room = append(room, nil)
	}
	for i, b := range bufs {
		room[i] = append(greHead(room[i][:0]), b...)
	}
	return room
}
