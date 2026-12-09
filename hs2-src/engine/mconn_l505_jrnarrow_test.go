package engine

import (
	"testing"
	"time"
)

// l505: with HS2_L505_JRNARROW the joining sub takes only the silent sub's
// chunks written after its link went quiet (lastRecv - RTT), its unsent
// queue, none the peer acked, at most l505Cap; a later join takes the rest.
func TestL505JoinNarrow(t *testing.T) {
	cs223Keys(t)
	o1, o2, oc := rc15fJoinRes.Load(), l505Narrow.Load(), l505Cap
	t.Cleanup(func() { rc15fJoinRes.Store(o1); l505Narrow.Store(o2); l505Cap = oc })
	rc15fJoinRes.Store(true)
	l505Narrow.Store(true)
	now := time.Now()
	quiet := now.Add(-time.Second) // the link last answered here
	m := &mConn{lite: true, callLikeAt: now, mode: planeLight}
	a := &msub{m: m, idx: 0, subSrtt: 100 * time.Millisecond}
	old := cs223Chunk(0, 1000)    // written 500 ms before the silence: read by the peer
	ack := cs223Chunk(1000, 1000) // written after the cut but acked
	ack.acked = true
	r1 := cs223Chunk(2000, 1000) // written 50 ms before lastRecv: within one RTT
	r2 := cs223Chunk(3000, 1000) // written after the silence began
	q := cs223Chunk(4000, 1000)  // never sent
	a.sent = []sentRec{{c: old, t: quiet.Add(-500 * time.Millisecond)}, {c: ack, t: quiet}, {c: r1, t: quiet.Add(-50 * time.Millisecond)}, {c: r2, t: quiet.Add(200 * time.Millisecond)}}
	a.q = []*mchunk{q}
	a.lastRecv.Store(monoNano(quiet))
	m.subs = []*msub{a}
	m.primary.Store(a)
	join := func() *msub {
		nw := &msub{m: m, idx: len(m.subs), missEnd: 1 << 40}
		nw.lastRecv.Store(monoNano(now))
		m.subs = append(m.subs, nw)
		m.rc15fJoinResLocked(nw, now)
		return nw
	}
	l505Cap = 2
	nw := join()
	if len(nw.q) != 2 || nw.q[0] != r1 || nw.q[1] != r2 {
		t.Fatalf("capped narrowed resend: q %d", len(nw.q))
	}
	nw2 := join()
	if len(nw2.q) != 1 || nw2.q[0] != q {
		t.Fatalf("second join takes the rest: q %d", len(nw2.q))
	}
	if nw3 := join(); len(nw3.q) != 0 {
		t.Fatalf("third join: q %d", len(nw3.q))
	}
	// key off: the whole history (rc15f's rule), the acked one too
	l505Narrow.Store(false)
	a.b270End = 0
	if nw4 := join(); len(nw4.q) != 5 {
		t.Fatalf("rc15f rule: q %d", len(nw4.q))
	}
}
