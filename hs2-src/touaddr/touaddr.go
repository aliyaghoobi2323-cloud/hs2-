// Package touaddr maps the inner addresses of a TCP-over-UDP carrier (package
// tou) to the outer ones they stand for, so a link inside the carrier has the
// path identity (Iran IP > Kharej IP), certificate and front of a plain one.
// Empty unless the load balancer uses such a carrier.
package touaddr

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
)

var (
	mu  sync.Mutex
	cur atomic.Pointer[map[netip.Addr]netip.Addr]
)

// Set adds inner -> outer. An entry stays for the life of the process: a link
// may outlive its carrier's configuration.
func Set(inner, outer netip.Addr) {
	mu.Lock()
	defer mu.Unlock()
	m := map[netip.Addr]netip.Addr{}
	if p := cur.Load(); p != nil {
		if (*p)[inner] == outer {
			return
		}
		for k, v := range *p {
			m[k] = v
		}
	}
	m[inner.Unmap()] = outer.Unmap()
	cur.Store(&m)
}

var gres atomic.Pointer[map[netip.Addr]bool]

// SetGRE notes whether the carrier of an inner address is GRE, not UDP. The
// same inner address may change its carrier; links look at it when they start.
func SetGRE(inner netip.Addr, gre bool) {
	mu.Lock()
	defer mu.Unlock()
	m := map[netip.Addr]bool{}
	if p := gres.Load(); p != nil {
		if (*p)[inner.Unmap()] == gre {
			return
		}
		for k, v := range *p {
			m[k] = v
		}
	} else if !gre {
		return
	}
	m[inner.Unmap()] = gre
	gres.Store(&m)
}

// InGRE reports whether c runs inside a GRE carrier.
func InGRE(c net.Conn) bool {
	p := gres.Load()
	if p == nil || !Inside(c) {
		return false
	}
	ip, _ := netip.AddrFromSlice(c.LocalAddr().(*net.TCPAddr).IP)
	return (*p)[ip.Unmap()]
}

// Outer is the address a stands for (a itself when it is no inner one).
func Outer(a netip.Addr) (netip.Addr, bool) {
	p := cur.Load()
	if p == nil {
		return a, false
	}
	o, ok := (*p)[a.Unmap()]
	if !ok {
		return a, false
	}
	return o, true
}

// Of maps a TCP address, keeping its port.
func Of(a net.Addr) net.Addr {
	if cur.Load() == nil {
		return a
	}
	t, ok := a.(*net.TCPAddr)
	if !ok {
		return a
	}
	ip, ok := netip.AddrFromSlice(t.IP)
	if !ok {
		return a
	}
	o, ok := Outer(ip)
	if !ok {
		return a
	}
	return &net.TCPAddr{IP: o.AsSlice(), Port: t.Port}
}

// Inside reports whether c runs inside a carrier.
func Inside(c net.Conn) bool {
	if c == nil || cur.Load() == nil {
		return false
	}
	t, ok := c.LocalAddr().(*net.TCPAddr)
	if !ok {
		return false
	}
	ip, _ := netip.AddrFromSlice(t.IP)
	_, ok = Outer(ip)
	return ok
}
