package tou

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// Several paths of one remote address on one socket: a recorded hello of path
// X, sent from path Y's port, must not take that port away from Y; and paths
// that swap ports find each other again.
func TestRouteForged(t *testing.T) {
	now := time.Now()
	s := &usock{known: map[netip.AddrPort]*runner{}}
	var is []*link
	var rs []*runner
	for k := 0; k < 2; k++ {
		edit := func(p *PathConfig) {
			a, b := fmt.Sprintf("10.77.%d.1", k), fmt.Sprintf("10.77.%d.2", k)
			if p.Initiate {
				p.InnerLocal, p.InnerPeer, p.Local = a, b, fmt.Sprintf("192.0.2.1:%d", 6000+k)
			} else {
				p.InnerLocal, p.InnerPeer, p.Remote = b, a, "192.0.2.1:0"
			}
		}
		is = append(is, mustLink(t, testConf(t, false, true, edit), testKey))
		rs = append(rs, &runner{link: mustLink(t, testConf(t, false, false, edit), testKey)})
	}
	s.rs.Store(&rs)
	var probe [helloMax]byte
	talk := func(k int, port uint16, m []byte) (inner []byte) {
		from := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), port)
		for n := 0; m != nil && n < 8; n++ {
			var rep []byte
			_, inner, rep = s.route(clone(m), from, now, &probe)
			if inner != nil || rep == nil {
				return
			}
			_, m = is[k].handle(clone(rep), rs[k].p.local, now)
		}
		return
	}
	old := is[0].hello(0, now.Add(-time.Hour))
	s.route(clone(old), netip.MustParseAddrPort("192.0.2.1:6001"), now, &probe)
	talk(1, 6001, is[1].hello(0, now))
	talk(0, 6000, is[0].hello(0, now))
	for k := range is {
		if is[k].cur.Load() == nil {
			t.Fatalf("path %d: no session", k)
		}
	}
	big := func(k int) []byte {
		return dataMsg(is[k], tcpPkt(fmt.Sprintf("10.77.%d.1", k), fmt.Sprintf("10.77.%d.2", k), 5, 443, 1200), now)
	}
	for k, port := range []uint16{6001, 6000} { // swapped
		talk(k, port, is[k].ping(false, now))
		if talk(k, port, big(k)) == nil {
			t.Fatalf("path %d does not get through from the other's old port", k)
		}
	}
}
