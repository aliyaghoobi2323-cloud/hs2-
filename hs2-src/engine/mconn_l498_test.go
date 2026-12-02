package engine

import (
	"testing"
	"time"
)

// l498 DARKLIVE: off, the dark open's avoid is unchanged; on, it carries the
// LIVEPICK and NEWPICK marks once, and the pool pass then leaves out the
// links of the dead group (no read within l480LiveFor, or silent while
// pending) but not the live one; with no live link left, unchanged.
func TestL498DarkLiveAvoid(t *testing.T) {
	o, on := l498DarkLive.Load(), l480NewPick.Load()
	t.Cleanup(func() { l498DarkLive.Store(o); l480NewPick.Store(on) })
	l480NewPick.Store(true)
	l498DarkLive.Store(false)
	if got := l498Avoid([]any{1}); len(got) != 1 {
		t.Fatalf("key off: avoid changed %v", got)
	}
	l498DarkLive.Store(true)
	av := []any{1}
	got := l498Avoid(av)
	if len(got) != 3 || len(av) != 1 {
		t.Fatalf("key on: %v (caller's %v)", got, av)
	}
	if again := l498Avoid(got); len(again) != 3 {
		t.Fatalf("marks added twice: %v", again)
	}

	nowc := ctrlNow()
	met := func(rdAgo, wrAgo, psAgo time.Duration) *linkMeter {
		m := &linkMeter{}
		m.lastRd.Store(nowc - int64(rdAgo))
		m.lastWr.Store(nowc - int64(wrAgo))
		m.pendSince.Store(nowc - int64(psAgo))
		return m
	}
	// the call's two dark subs (0, 1), a third link of the same dead group
	// (2: read 1 s ago, a write pending 900 ms), and a live link (3)
	lm := NewLinkManager(nil, 4, 4, 50, nil)
	ls := []*fakeLink{{alive: true}, {alive: true}, {alive: true}, {alive: true}}
	for i, mt := range []*linkMeter{
		met(time.Second, 100*time.Millisecond, 900*time.Millisecond),
		met(time.Second, 100*time.Millisecond, 900*time.Millisecond),
		met(time.Second, 100*time.Millisecond, 900*time.Millisecond),
		met(20*time.Millisecond, 10*time.Millisecond, 0),
	} {
		lm.links = append(lm.links, &managedLink{link: ls[i], id: i, mtr: mt})
	}
	base := []any{avoidKey(ls[0]), avoidKey(ls[1])}
	pass := func(av []any) []any { return lm.l480PendAvoid(lm.l480LiveAvoid(av)) }
	has := func(av []any, l *fakeLink) bool {
		for _, a := range av {
			if a == avoidKey(l) {
				return true
			}
		}
		return false
	}
	l498DarkLive.Store(false)
	if out := pass(l498Avoid(base)); has(out, ls[2]) {
		t.Fatalf("key off: the dead group's third link left out %v", out)
	}
	l498DarkLive.Store(true)
	out := pass(l498Avoid(base))
	if !has(out, ls[2]) || has(out, ls[3]) {
		t.Fatalf("key on: avoid %v, want link 2 out and link 3 in", out)
	}
	// every link outside avoid dead: unchanged (the pick falls back)
	lm.links[3].mtr = met(time.Second, 100*time.Millisecond, 900*time.Millisecond)
	if out := pass(l498Avoid(base)); has(out, ls[2]) || has(out, ls[3]) {
		t.Fatalf("no live link: avoid %v, want unchanged", out)
	}
}

// l498 DARKLIVE also on b449d's target-wait open (b449TwStartLocked): off,
// the open's avoid has no marks; on, it carries LIVEPICK and NEWPICK.
func TestL498DarkLiveTgtWait(t *testing.T) {
	o := l498DarkLive.Load()
	t.Cleanup(func() { l498DarkLive.Store(o) })
	for _, on := range []bool{false, true} {
		l498DarkLive.Store(on)
		got := make(chan []any, 1)
		m := &mConn{mode: planeLight, iran: true}
		m.open = func(_ mPlane, av []any) (mSub, any, error) { got <- av; return nil, nil, errMConnClosed }
		dead := &msub{m: m, idx: 0}
		live := &msub{m: m, idx: 1, kick: make(chan struct{}, 1)}
		m.subs = []*msub{live}
		m.nsubs = 2
		m.mu.Lock()
		m.b449TwStartLocked(dead, nil, time.Now())
		m.mu.Unlock()
		var av []any
		select {
		case av = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("no target-wait open")
		}
		live1, pend := false, false
		for _, a := range av {
			switch a.(type) {
			case l480LiveMark:
				live1 = true
			case l480PendMark:
				pend = true
			}
		}
		if live1 != on || pend != on {
			t.Fatalf("key %v: avoid %v (live mark %v pend mark %v)", on, av, live1, pend)
		}
		m.mu.Lock()
		m.b449TwDead = nil
		m.mu.Unlock()
	}
}
