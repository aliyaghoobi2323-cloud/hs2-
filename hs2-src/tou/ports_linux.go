package tou

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"
)

// The sockets of ports.go. On the side that listens every port is a socket of
// its own with the same paths on it, like the first one. They take turns
// (usock.rx): a path's receive state is for one goroutine at a time.

func (g *group) rxOf(a netip.Addr) *sync.Mutex {
	m := g.rx[a]
	if m == nil {
		m = &sync.Mutex{}
		g.rx[a] = m
	}
	return m
}

// knownOf: whose a source address and port is (usock.route), for all ports of a.
func (g *group) knownOf(a netip.Addr) map[netip.AddrPort]*runner {
	m := g.known[a]
	if m == nil {
		m = map[netip.AddrPort]*runner{}
		if g.known == nil {
			g.known = map[netip.Addr]map[netip.AddrPort]*runner{}
		}
		g.known[a] = m
	}
	return m
}

// samePath fits a running path to p when they differ only in what does not
// concern what runs: the other ports, or the port written in a GRE path.
func (g *group) samePath(x *running, p PathConfig) bool {
	c := x.conf
	if p.Proto == protoGRE {
		if c.local != p.local || c.remote != p.remote {
			return false
		}
		c.Local, c.Remote = p.Local, p.Remote
		return reflect.DeepEqual(c, p)
	}
	c.AltPorts = p.AltPorts
	if !reflect.DeepEqual(c, p) {
		return false
	}
	g.setPorts(x.runner, p.AltPorts, false)
	x.logf("tou %s: other UDP ports: %v", p.Name, p.AltPorts)
	return true
}

// setPorts takes the other ports: at the start, and when they change.
func (g *group) setPorts(r *runner, alts []uint16, start bool) {
	if r.p.Proto != "" || !PortsOn {
		return
	}
	if r.p.Initiate {
		r.setAltPorts(alts, time.Now())
		if w := r.ports.Load(); start && w != nil { // where the process before this one was
			var s Status
			b, err := os.ReadFile(filepath.Join(r.dir, r.p.Name+".json"))
			if err == nil && json.Unmarshal(b, &s) == nil && s.UDPPort != 0 {
				w.came(s.UDPPort, 0)
				r.toPort(w.port())
			}
		}
		return
	}
	r.wantPorts, r.portRetry = alts, time.Time{}
	for n, s := range r.extra {
		if !slices.Contains(alts, n) {
			g.closePort(r, n, s)
		}
	}
}

// openPorts opens what is still missing, of rs or of every path.
func (g *group) openPorts(now time.Time, rs ...*runner) {
	if rs == nil {
		for _, x := range g.run {
			rs = append(rs, x.runner)
		}
	}
	for _, r := range rs {
		if len(r.extra) == len(r.wantPorts) || now.Before(r.portRetry) {
			continue
		}
		for _, n := range r.wantPorts {
			if r.extra[n] != nil {
				continue
			}
			p := *r.p
			p.local = netip.AddrPortFrom(p.local.Addr(), n)
			s, err := g.sock(&p)
			if err != nil {
				if r.portRetry.IsZero() {
					r.logf("tou %s: UDP port %d: %v (tried again)", p.Name, n, err)
				}
				continue
			}
			if r.extra == nil {
				r.extra = map[uint16]*usock{}
			}
			r.extra[n] = s
			s.add(r)
		}
		r.portRetry = now.Add(10 * time.Second)
	}
}

func (g *group) closePort(r *runner, n uint16, s *usock) {
	delete(r.extra, n)
	s.rx.Lock() // no packet of it is in work
	s.drop(r)
	r.out.CompareAndSwap(s, nil)
	s.rx.Unlock()
	if len(*s.rs.Load()) == 0 {
		delete(g.socks, netip.AddrPortFrom(r.p.local.Addr(), n))
	}
}

func (g *group) closePorts(r *runner) {
	for n, s := range r.extra {
		g.closePort(r, n, s)
	}
}

func (r *runner) outSock() *usock {
	if s := r.out.Load(); s != nil {
		return s
	}
	return r.sock
}

// follow (under s.rx): the newest packet of the session came to s, so send from it.
func (r *runner) follow(s *usock) {
	if r.fresh == r.seen {
		return
	}
	r.seen = r.fresh
	if r.outSock() != s && slices.Contains(*s.rs.Load(), r) {
		r.out.Store(s)
		r.logf("tou %s: the peer uses UDP port %d now", r.p.Name, r.portNow())
	}
}

// answerFrom sends a reply from the port the question came to.
func (r *runner) answerFrom(s *usock, b []byte, src *netip.AddrPort) {
	if _, err := s.udp.WriteToUDPAddrPort(b, *src); err != nil {
		r.c.TxErr.Add(1)
		return
	}
	r.c.TxBytes.Add(uint64(len(b) + r.p.outerIPUDPSize))
}

// portNow: Kharej's UDP port in use.
func (r *runner) portNow() uint16 {
	switch {
	case r.p.Proto != "":
		return 0
	case r.p.Initiate:
		return r.dst.Load().Port()
	}
	a, _ := netip.ParseAddrPort(r.outSock().u.LocalAddr().String())
	return a.Port()
}

// tendPorts runs the tests and takes the port they ask for.
func (r *runner) tendPorts(now time.Time) bool {
	w := r.ports.Load()
	if w == nil || r.cur.Load() == nil {
		return false
	}
	out, moved := w.tend(now.Sub(r.start), r.trouble(now))
	for _, i := range out {
		w.mu.Lock()
		a := netip.AddrPortFrom(r.p.remote.Addr(), w.l[i].n)
		w.mu.Unlock()
		r.sendOne(r.probePkt(i, now), &a)
	}
	if moved {
		old := r.dst.Load().Port()
		r.toPort(w.port())
		r.logf("tou %s: UDP port %d instead of %d (%s)", r.p.Name, w.port(), old, w.why)
	}
	return moved
}
