package engine

import (
	"testing"
	"time"
)

func setL560(t *testing.T, on bool, idle time.Duration) {
	o, i, k, r := l560On.Load(), mLiteIdle, l560KeepMax, lbRescue.Load()
	lbRescue.Store(true) // prod: a dual connection's manager looks every second
	l560On.Store(on)
	mLiteIdle = idle
	t.Cleanup(func() { l560On.Store(o); mLiteIdle, l560KeepMax = i, k; lbRescue.Store(r) })
	setCloseHS(t, true)
}

// l560FeedBudget: 1 MB of other traffic every 50 ms, dup of it copies.
func l560FeedBudget(t *testing.T, dup int) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			liteBud.add(time.Now().Unix(), 1_000_000, dup)
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
}

// An idle connection: without the key its second sub is closed and asked for
// again and again; with it the pair stays, and the connection outlives the
// death of its first link.
func TestL560IdleKeep(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setL560(t, on, 1200*time.Millisecond)
			n, iran, exit := newLitePair(t)
			l560FeedBudget(t, 0) // a busy process: room in the budget
			msg := randBytes(300, 560)
			both(t, func() error { return xfer(iran, msg, 300, 0) }, func() error { return readN(exit, msg) })
			mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			time.Sleep(8 * time.Second)
			c := n.count(planeLight)
			if !on {
				if c < 4 {
					t.Fatalf("off: %d light opens, want the close/reopen cycle (>= 4)", c)
				}
				return
			}
			if c != 2 || liveSubs(iran) != 2 || liveSubs(exit) != 2 {
				t.Fatalf("on: %d light opens, live subs %d/%d, want 2 and 2/2", c, liveSubs(iran), liveSubs(exit))
			}
			n.link(0).iran.Close()
			n.link(0).exit.Close()
			b := randBytes(200, 561)
			both(t, func() error { return xfer(iran, b, 200, 0) }, func() error { return readNTimeout(exit, b, 3*time.Second) })
			both(t, func() error { return xfer(exit, b, 200, 0) }, func() error { return readNTimeout(iran, b, 3*time.Second) })
		})
	}
}

// Bytes again on a kept pair: with room in the budget it stays dual, with the
// budget capped the kept sub goes, and no byte is lost either way.
func TestL560ResumeBudget(t *testing.T) {
	for _, capped := range []bool{false, true} {
		t.Run(map[bool]string{true: "capped", false: "room"}[capped], func(t *testing.T) {
			setL560(t, true, 1200*time.Millisecond)
			_, iran, exit := newLitePair(t)
			mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			mWaitFor(t, "the idle sub kept", 5*time.Second, func() bool {
				iran.mu.Lock()
				defer iran.mu.Unlock()
				for _, s := range iran.subs {
					if s.l560Kept {
						return true
					}
				}
				return false
			})
			if capped {
				l560FeedBudget(t, 100_000)
			} else {
				l560FeedBudget(t, 0)
			}
			time.Sleep(100 * time.Millisecond)
			b := randBytes(900, 562)
			both(t, func() error { return xfer(iran, b, 300, 0) }, func() error { return readN(exit, b) })
			both(t, func() error { return xfer(exit, b, 300, 0) }, func() error { return readN(iran, b) })
			if capped {
				mWaitFor(t, "the kept sub closed", 3*time.Second, func() bool { return liveSubs(iran) == 1 && liveSubs(exit) == 1 })
			} else {
				time.Sleep(1100 * time.Millisecond)
				if liveSubs(iran) != 2 {
					t.Fatalf("budget has room: %d live subs, want 2", liveSubs(iran))
				}
			}
			both(t, func() error { return xfer(iran, b, 300, 0) }, func() error { return readN(exit, b) })
			both(t, func() error { return xfer(exit, b, 300, 0) }, func() error { return readN(iran, b) })
		})
	}
}

// What is not kept: a sub whose primary moves bytes, one on a lowered link,
// one past l560KeepMax, and any with the key off.
func TestL560NotKept(t *testing.T) {
	setL560(t, true, 10*time.Second)
	_, iran, exit := newLitePair(t)
	mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	iran.mu.Lock()
	defer iran.mu.Unlock()
	now := time.Now()
	p := iran.primary.Load()
	var s *msub
	for _, x := range iran.subs {
		if x != p {
			s = x
		}
	}
	age := func(x *msub, d time.Duration) {
		x.lastPush = now.Add(-d)
		x.lastRecv.Store(monoNano(now.Add(-d)))
	}
	age(p, time.Minute)
	age(s, time.Minute)
	if !iran.l560KeepLocked(s, p, now) {
		t.Fatal("idle pair not kept")
	}
	age(p, time.Second)
	if iran.l560KeepLocked(s, p, now) {
		t.Fatal("kept beside an active primary")
	}
	age(p, time.Minute)
	// a lowered link: not kept without HS2_L568_CUTLOOP, kept with it (on since
	// rc15p16: moving that copy is the rescue's business, not the idle close's)
	l568 := l568On.Load()
	defer l568On.Store(l568)
	for _, on := range []bool{false, true} {
		l568On.Store(on)
		rescueLow.Store(s.key, true)
		low := iran.l560KeepLocked(s, p, now)
		rescueLow.Delete(s.key)
		if low != on {
			t.Fatalf("on a lowered link, HS2_L568_CUTLOOP=%v: kept %v", on, low)
		}
	}
	l568On.Store(l568)
	age(s, 2*l560KeepMax)
	if iran.l560KeepLocked(s, p, now) {
		t.Fatal("kept past the limit")
	}
	age(s, time.Minute)
	l560On.Store(false)
	if iran.l560KeepLocked(s, p, now) {
		t.Fatal("kept with the key off")
	}
}

// Only links that take no new users are in the going set.
func TestL560GoingLinks(t *testing.T) {
	setL560(t, true, 10*time.Second)
	m := &LinkManager{}
	a, b := &managedLink{link: &tl560Link{}}, &managedLink{link: &tl560Link{}, retiring: true}
	m.links = []*managedLink{a, b}
	m.l560NoteLinksLocked()
	set := *m.l560Going.Load()
	if set[a.link] || !set[b.link] {
		t.Fatalf("going set %v", set)
	}
	b.retiring = false
	m.l560NoteLinksLocked()
	if len(*m.l560Going.Load()) != 0 {
		t.Fatal("a link back in service is still in the set")
	}
}

type tl560Link struct {
	Link
	_ int
}

// lab1 DA3/FA1 (key off): the primary's link goes dark, the idle rule closes
// the good second sub, and the dark link is closed before the next look
// (l511): the connection ends. With the key the good sub is kept and the
// connection lives.
func TestL560DarkPrimary(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setL560(t, on, 2500*time.Millisecond)
			// HS2_L568_CUTLOOP (on since rc15p16) alone also keeps the good sub
			// (l568ShakyLocked: the primary's link is silent): off, so that this
			// is l560's own difference
			o568 := l568On.Load()
			l568On.Store(false)
			t.Cleanup(func() { l568On.Store(o568) })
			o1, o2, o3 := mconnSubResend.Load(), stripeResend.Load(), keepStallOn.Load()
			t.Cleanup(func() { mconnSubResend.Store(o1); stripeResend.Store(o2); keepStallOn.Store(o3) })
			mconnSubResend.Store(true) // prod (envdef)
			stripeResend.Store(true)
			keepStallOn.Store(true)
			n, iran, exit := newLitePair(t)
			l560FeedBudget(t, 0)
			msg := randBytes(100, 563)
			both(t, func() error { return xfer(iran, msg, 100, 0) }, func() error { return readN(exit, msg) })
			mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			p := iran.primary.Load()
			l0 := n.link(0)
			if any(p.rw) != any(l0.iran) {
				l0 = n.link(1)
			}
			h := func(s *msub, _ int64) bool { return any(s.rw) == any(l0.iran) } // the primary's link is silent
			l511SilentHook.Store(&h)
			t.Cleanup(func() { l511SilentHook.Store(nil) })
			if on {
				time.Sleep(mHoleSafe + 1500*time.Millisecond) // prod: an idle sub is older than mHoleSafe
				if liveSubs(iran) != 2 {
					t.Fatalf("on: %d live subs, want 2", liveSubs(iran))
				}
			} else {
				mWaitFor(t, "the good second sub closed as idle", 6*time.Second, func() bool {
					iran.mu.Lock()
					defer iran.mu.Unlock()
					return len(iran.subs) == 1 && iran.subs[0] == p
				})
			}
			l0.iran.Close()
			l0.exit.Close()
			if !on {
				mWaitFor(t, "the connection's end", 2*time.Second, func() bool {
					iran.mu.Lock()
					defer iran.mu.Unlock()
					return iran.ended && iran.err == errMConnSubsDied
				})
				return
			}
			b := randBytes(200, 564)
			both(t, func() error { return xfer(iran, b, 200, 0) }, func() error { return readNTimeout(exit, b, 3*time.Second) })
			both(t, func() error { return xfer(exit, b, 200, 0) }, func() error { return readNTimeout(iran, b, 3*time.Second) })
		})
	}
}
