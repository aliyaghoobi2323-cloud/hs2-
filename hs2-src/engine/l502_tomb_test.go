package engine

import (
	"testing"
	"time"
)

type l502FakeSt struct {
	w      []byte
	closed bool
}

func (f *l502FakeSt) Write(p []byte) (int, error)      { f.w = append(f.w, p...); return len(p), nil }
func (f *l502FakeSt) SetWriteDeadline(time.Time) error { return nil }
func (f *l502FakeSt) Close() error                     { f.closed = true; return nil }

// A published conn's id is tombstoned at remove; a creating sub for it is
// refused with an RST only with the key (counted in count-only mode); an
// unpublished (reserve-lost) id and an unknown id are never tombstoned;
// tombstones expire after two generations.
func TestL502Tomb(t *testing.T) {
	oOn, oCnt, oFor := l502TombOn.Load(), l502TombCount.Load(), l502TombFor
	t.Cleanup(func() { l502TombOn.Store(oOn); l502TombCount.Store(oCnt); l502TombFor = oFor })
	tbl := newMConnTable()
	mc := &mConn{sendOff: 1} // it carried bytes (l606: one that did not refuses nothing)

	// key off: nothing kept
	l502TombOn.Store(false)
	l502TombCount.Store(false)
	tbl.create(1, mc)
	tbl.remove(1, mc)
	if tbl.tombed(1) || l502TombRefuse(tbl, 1, mconnRoleFirst, &l502FakeSt{}) {
		t.Fatal("key off: tombstoned")
	}

	// count only: kept and counted, not refused
	l502TombCount.Store(true)
	h0, r0 := l502TombStat.hits.Load(), l502TombStat.refused.Load()
	tbl.create(2, mc)
	tbl.remove(2, mc)
	f := &l502FakeSt{}
	if !tbl.tombed(2) || l502TombRefuse(tbl, 2, mconnRoleHedge, f) || f.closed || l502TombStat.hits.Load() != h0+1 || l502TombStat.refused.Load() != r0 {
		t.Fatal("count only")
	}

	// key on: refused with an RST record
	l502TombOn.Store(true)
	f = &l502FakeSt{}
	if !l502TombRefuse(tbl, 2, mconnRoleFirst, f) || !f.closed || len(f.w) != 1 || f.w[0] != mRecRst || l502TombStat.refused.Load() != r0+1 {
		t.Fatalf("key on: %v %v", f.w, f.closed)
	}
	// unknown id, and a reserved-never-published id: not refused
	if l502TombRefuse(tbl, 3, mconnRoleFirst, &l502FakeSt{}) {
		t.Fatal("unknown id refused")
	}
	tbl.reserve(4, mc)
	tbl.remove(4, mc)
	if tbl.tombed(4) {
		t.Fatal("unpublished id tombstoned")
	}
	// a live conn id is not tombed; after its end it is
	tbl.create(5, mc)
	if tbl.tombed(5) {
		t.Fatal("live id tombed")
	}
	tbl.remove(5, mc)
	if !tbl.tombed(5) {
		t.Fatal("ended id not tombed")
	}

	// expiry: two generations
	l502TombFor = 20 * time.Millisecond
	tbl.create(6, mc)
	tbl.remove(6, mc)
	time.Sleep(25 * time.Millisecond)
	if !tbl.tombed(6) {
		t.Fatal("expired after one generation")
	}
	time.Sleep(25 * time.Millisecond)
	tbl.tombed(7) // rotate
	if tbl.tombed(6) {
		t.Fatal("not expired after two generations")
	}
}
