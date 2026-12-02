package engine

import (
	"testing"
	"time"
)

type l496FakeSub struct{ mark, set int }

func (f *l496FakeSub) Read([]byte) (int, error)  { return 0, nil }
func (f *l496FakeSub) Write([]byte) (int, error) { return 0, nil }
func (f *l496FakeSub) Close() error              { return nil }
func (f *l496FakeSub) SetUpdCall(on bool) {
	f.set++
	if on {
		f.mark = 1
	} else {
		f.mark = 0
	}
}

// l496b: a call-like connection marks its live subs, unmarks them once it is
// quiet for b274RecentTTL; a connection that never was a call walks nothing.
func TestL496MarkCallSubs(t *testing.T) {
	old := l496Call
	t.Cleanup(func() { l496Call = old })
	l496Call = true
	a, b, d := &l496FakeSub{}, &l496FakeSub{}, &l496FakeSub{}
	now := time.Now()
	m := &mConn{subs: []*msub{{rw: a}, {rw: b}, {rw: d, dead: true}}}
	m.l496MarkLocked(now)
	if a.set+b.set+d.set != 0 {
		t.Fatalf("not a call: subs touched")
	}
	m.callLikeAt = now
	m.l496MarkLocked(now)
	if a.mark != 1 || b.mark != 1 || d.mark != 0 {
		t.Fatalf("call: marks %d %d %d", a.mark, b.mark, d.mark)
	}
	if !m.l496Mk {
		t.Fatalf("call: not remembered")
	}
	m.l496MarkLocked(now.Add(b274RecentTTL))
	if a.mark != 0 || b.mark != 0 || m.l496Mk {
		t.Fatalf("quiet: marks %d %d mk %v", a.mark, b.mark, m.l496Mk)
	}
	n := a.set
	m.l496MarkLocked(now.Add(2 * b274RecentTTL))
	if a.set != n {
		t.Fatalf("quiet again: walked")
	}
	l496Call = false
	m.callLikeAt = now
	m.l496MarkLocked(now)
	if a.mark != 0 {
		t.Fatalf("key off: marked")
	}
}
