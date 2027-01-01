package tou

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// Two paths have the same other ports. A test packet on a port where a path has
// not been heard before is mostly longer than a hello; it was dropped there
// until a short one had come by chance, so a port without any loss showed up to
// 100 % and was never taken.
func TestPortsSharedByPaths(t *testing.T) {
	for _, c := range []struct {
		name string
		of   [2]string
	}{
		{"an address each", [2]string{"192.0.2.1:6000", "192.0.2.9:6000"}},
		{"one address", [2]string{"192.0.2.1:6000", "192.0.2.1:6001"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := time.Now()
			g := &group{}
			kharej := netip.MustParseAddr("192.0.2.7")
			first, other := &usock{known: g.knownOf(kharej)}, &usock{known: g.knownOf(kharej)}
			var is []*link
			var rs []*runner
			for k := range c.of {
				edit := func(p *PathConfig) {
					a, b := fmt.Sprintf("10.77.%d.1", k), fmt.Sprintf("10.77.%d.2", k)
					if p.Initiate {
						p.InnerLocal, p.InnerPeer, p.Local = a, b, c.of[k]
					} else {
						p.InnerLocal, p.InnerPeer = b, a
						p.Remote = netip.AddrPortFrom(netip.MustParseAddrPort(c.of[k]).Addr(), 0).String()
					}
				}
				is = append(is, mustLink(t, testConf(t, false, true, edit), testKey))
				rs = append(rs, &runner{link: mustLink(t, testConf(t, false, false, edit), testKey)})
			}
			r1, r2 := slices.Clone(rs), slices.Clone(rs)
			first.rs.Store(&r1)
			other.rs.Store(&r2)
			var small [helloMax]byte
			for k, i := range is {
				for m, n := i.hello(0, now), 0; m != nil && n < 8; n++ {
					_, _, rep := first.route(clone(m), i.p.local, now, &small)
					if m = nil; rep != nil {
						_, m = i.handle(rep, i.p.remote, now)
					}
				}
				if i.cur.Load() == nil {
					t.Fatalf("path %d: no session", k)
				}
			}
			for k, i := range is {
				for n := 0; n < 50; n++ {
					m := i.probePkt(1, now)
					for len(m) <= helloMax {
						m = i.probePkt(1, now)
					}
					if r, _, rep := other.route(m, i.p.local, now, &small); r != rs[k] || rep == nil {
						t.Fatalf("path %d: test packet %d of %d bytes has no answer", k, n, len(m))
					}
				}
			}
			// a stranger's long packet still gets none
			if _, _, rep := other.route(make([]byte, 900), netip.MustParseAddrPort("192.0.2.1:7777"), now, &small); rep != nil {
				t.Fatal("a stranger is answered")
			}
		})
	}
}
