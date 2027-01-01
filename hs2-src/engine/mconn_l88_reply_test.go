package engine

import (
	"testing"
	"time"
)

// TestL88ReplyDark: the exit of a striped upload queues its one-byte answer on
// the first sub, whose link is dark and never writes it. Key off: nobody
// watches. Key on: the next visit gives it to the live sub, once.
func TestL88ReplyDark(t *testing.T) {
	for _, on := range []bool{false, true} {
		st := l79Setup(t, true)
		ok := l88Reply.Load()
		l88Reply.Store(on)
		t.Cleanup(func() { l88Reply.Store(ok) })
		m := &mConn{lite: true, mode: planeLight, stN: 1}
		m.mu.Lock()
		a, b := &msub{m: m, idx: 0}, &msub{m: m, idx: 1, stripe: true, missEnd: 1 << 40}
		m.subs = []*msub{a, b}
		m.primary.Store(a)
		st[a], st[b] = [2]bool{true, false}, [2]bool{false, true}
		c := cs223Chunk(0, 1)
		m.sendOff = 1
		a.push(c)
		m.l88RegLocked()
		if m.l595Reg != on {
			t.Fatalf("on=%v: watched %v", on, m.l595Reg)
		}
		keep := m.l595VisitLocked(time.Now(), 0)
		if keep != on || len(b.q) != map[bool]int{true: 1}[on] {
			t.Fatalf("on=%v: keep %v, %d chunks on the live sub", on, keep, len(b.q))
		}
		if on {
			if m.l595VisitLocked(time.Now(), 0); len(b.q) != 1 || b.q[0].off != 0 || m.primary.Load() != b {
				t.Fatal("twice, or the primary stayed")
			}
			a.q, b.q = nil, nil // both written and read
			if m.l595VisitLocked(time.Now(), 0) {
				t.Fatal("watched with nothing held")
			}
			m.l595Reg = false
			l595Stat.now.Add(-1)
		}
		l595Release(m)
	}
}

// TestL88ArmWhole: the only sub of an upload dies with 600 KB unread. Key off:
// the armed ring has the last 32 KB. On: all of them, exact, and the budgets
// are given back.
func TestL88ArmWhole(t *testing.T) {
	for _, on := range []bool{false, true} {
		l595Setup(t, true)
		l597Keys(t, true, true)
		setRescue(t, true)
		oc := rescueRecOn.Load()
		rescueRecOn.Store(true)
		t.Cleanup(func() { rescueRecOn.Store(oc) })
		or, oh, ob, on3 := l88Ring.Load(), rescueRstOn.Load(), l543Max.Load(), l543On.Load()
		l88Ring.Store(on)
		rescueRstOn.Store(true)
		l543On.Store(true)
		t.Cleanup(func() { l88Ring.Store(or); rescueRstOn.Store(oh); l543Max.Store(ob); l543On.Store(on3) })
		mem0, big0 := rrStat.mem.Load(), l543Stat.mem.Load()
		m, a, b := l595Conn()
		m.removeSubLocked(b)
		want := make([]byte, 0, m.sendOff)
		for i, r := range a.sent {
			for j := range r.c.n {
				r.c.buf[mDataHdr+j] = byte(i*7 + j)
			}
			want = append(want, r.c.buf[mDataHdr:mDataHdr+r.c.n]...)
		}
		if len(want) != 600000 {
			t.Fatalf("kept %d", len(want))
		}
		m.l597ArmLocked(a)
		got, ok := m.rrRangeLocked(0, m.sendOff)
		if ok != on || on && string(got) != string(want) {
			t.Fatalf("on=%v: covered %v, %d B", on, ok, len(got))
		}
		if !on {
			if _, ok := m.rrRangeLocked(m.sendOff-32<<10, m.sendOff); !ok {
				t.Fatal("off: the last 32 KB are gone")
			}
		}
		if on { // the connection writes on while the rescue waits for its answer
			m.rrWait.Store(true)
			for range 100 {
				p := make([]byte, 16000)
				for j := range p {
					p[j] = byte(len(want) + j*3)
				}
				want = append(want, p...)
				m.sendOff += uint64(len(p))
				m.rrKeepLocked(p)
			}
			m.rrWait.Store(false)
			if got, ok := m.rrRangeLocked(0, m.sendOff); !ok || string(got) != string(want) {
				t.Fatalf("2.2 MB with the answer pending: covered %v, %d B", ok, len(got))
			}
			m.sendOff, want = 600000, want[:600000]
		}
		m.rrReleaseLocked()
		if rrStat.mem.Load() != mem0 || l543Stat.mem.Load() != big0 {
			t.Fatalf("budgets leak: %d %d", rrStat.mem.Load()-mem0, l543Stat.mem.Load()-big0)
		}
		if on { // the budget is spent: the old ring, and nothing wrong in it
			l543Max.Store(1)
			m.rscCap = false
			m.l597ArmLocked(a)
			if _, ok := m.rrRangeLocked(0, m.sendOff); ok {
				t.Fatal("covered without a budget")
			}
			if g, ok := m.rrRangeLocked(m.sendOff-1000, m.sendOff); !ok || string(g) != string(want[599000:]) {
				t.Fatal("the last bytes are wrong")
			}
			m.rrReleaseLocked()
		}
		rrConns.Delete(m)
		rrStat.conns.Add(-1)
		l595Release(m)
	}
}

// TestL88ArmFollow: a ring that already covers at the death (here: nothing was
// sent yet) is armed too: what the connection writes before the answer comes
// stays in it (st88b n2a: a download reset, armed at 0, sent 380138).
func TestL88ArmFollow(t *testing.T) {
	for _, on := range []bool{false, true} {
		l597Keys(t, true, true)
		setRescue(t, true)
		oc, or, oh, o5 := rescueRecOn.Load(), l88Ring.Load(), rescueRstOn.Load(), l543On.Load()
		rescueRecOn.Store(true)
		rescueRstOn.Store(true)
		l543On.Store(true)
		l88Ring.Store(on)
		t.Cleanup(func() { rescueRecOn.Store(oc); l88Ring.Store(or); rescueRstOn.Store(oh); l543On.Store(o5) })
		m := &mConn{lite: true, mode: planeLight}
		m.mu.Lock()
		a := &msub{m: m}
		m.l597ArmLocked(a)
		m.l597ArmLocked(a) // rstAllDiedLocked arms once more: the early return
		m.rrWait.Store(true)
		p := make([]byte, 16<<10)
		for range 24 {
			m.sendOff += uint64(len(p))
			m.rrKeepLocked(p)
		}
		if _, ok := m.rrRangeLocked(0, m.sendOff); ok != on {
			t.Fatalf("on=%v: covered %v, ring %d", on, ok, len(m.rk.buf))
		}
		m.rrReleaseLocked()
		rrConns.Delete(m)
		rrStat.conns.Add(-1)
		m.mu.Unlock()
	}
}
