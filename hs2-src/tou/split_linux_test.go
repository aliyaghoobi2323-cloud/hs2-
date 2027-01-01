package tou

import (
	crand "crypto/rand"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The kernel's filter takes exactly the packets it should: own address any,
// registered ones with the tag, no others. Run on a unix socket, on which the
// IPv4 form sees the packet as we write it.
func TestSplitFilter(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	key := tagKey{0xdeadbeef, 0x01234567}
	ip := netip.MustParseAddr
	f := splitFilter(ip("10.0.0.1"), []netip.Addr{ip("10.0.0.2"), ip("10.0.0.3")}, key)
	t.Log(len(f), "instructions")
	if err := unix.SetsockoptSockFprog(fds[1], unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]}); err != nil {
		t.Fatal(err)
	}
	unix.SetNonblock(fds[1], true)
	for n := range 400 {
		for _, c := range []struct {
			src     string
			tag, ok bool
		}{{"10.0.0.1", false, true}, {"10.0.0.2", true, true}, {"10.0.0.3", true, true}, {"10.0.0.2", false, false}, {"10.0.0.4", true, false}} {
			b := make([]byte, 20+4+60)
			b[0] = 0x45
			a := ip(c.src).As4()
			copy(b[12:], a[:])
			copy(b[20:], greHead(nil))
			crand.Read(b[24:])
			if c.tag {
				key.put(b[24:])
			}
			if err := unix.Send(fds[0], b, 0); err != nil && err != unix.EPERM {
				t.Fatal(err)
			}
			_, err := unix.Read(fds[1], make([]byte, 200))
			if (err == nil) != c.ok {
				t.Fatalf("round %d, %s tag %v: %v", n, c.src, c.tag, err)
			}
		}
	}
}

// The IPv6 form on a real raw socket.
func TestSplitFilter6(t *testing.T) {
	me := netip.MustParseAddr("::1")
	key := tagKey{5, 6}
	c, err := listenGRE(me, netip.MustParseAddr("2001:db8::9"))
	if err != nil {
		t.Skip(err)
	}
	defer c.Close()
	rc, _ := c.SyscallConn()
	if err := attach(rc, splitFilter(netip.MustParseAddr("2001:db8::9"), []netip.Addr{netip.MustParseAddr("2001:db8::8"), me}, key)); err != nil {
		t.Fatal(err)
	}
	for _, tag := range []bool{false, true} {
		b := make([]byte, 80)
		crand.Read(b)
		if tag {
			key.put(b)
		}
		if err := c.sendTo(b, &net.IPAddr{IP: me.AsSlice()}); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, _, err := c.ReadFrom(make([]byte, 200)); (err == nil) != tag {
			t.Fatal(tag, err)
		}
	}
	var _ syscall.RawConn = rc
}
