package engine

import (
	"bytes"
	"testing"
)

// l531: the auto ceiling rose from 300 to 500 (tune.MaxLinksCap). In a
// reverse tunnel the exit holds the lower of the two servers' ceilings, so a
// mixed pair during a staged upgrade (Kharej first, then Iran, ZDU) runs at the
// old 300 until both sides run the new release, and never above either side's
// own ceiling.
func TestL531MixedCeilingTakesTheLower(t *testing.T) {
	for _, c := range []struct{ own, peer, want int }{
		{500, 300, 300}, // new Kharej, old Iran (first step of the upgrade)
		{300, 500, 300}, // old Kharej, new Iran (rollback of the Kharej only)
		{500, 500, 500}, // both new
		{500, 0, 500},   // the edge has not reported (or a pre-kindInfo edge)
	} {
		tp := newTestPool(t, 2, c.own)
		var ps linkPeers
		if c.peer > 0 {
			m := &linkMeter{}
			m.peerMax.Store(uint32(c.peer))
			ps.add(m)
		}
		tp.peers = &ps
		lo, hi := tp.bounds()
		if want := exitHeadroomHi(c.want); hi != want || lo != 2 {
			t.Errorf("own %d, edge %d: bounds [%d,%d], want [2,%d]", c.own, c.peer, lo, hi, want)
		}
	}
}

// The ceiling crosses the wire as a u16 (peerinfo.go): 500 must survive the
// round trip unchanged.
func TestL531PeerInfoCarries500(t *testing.T) {
	b := encodeInfo(peerInfo{MaxLinks: 500})
	pi, err := readInfo(bytes.NewReader(b))
	if err != nil || pi.MaxLinks != 500 {
		t.Fatalf("decode: %+v %v", pi, err)
	}
}
