package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func withL578(t *testing.T, on bool) {
	t.Helper()
	old, o576, o574 := l578On.Load(), l576On.Load(), l574On.Load()
	l578On.Store(on)
	t.Cleanup(func() { l578On.Store(old); l576On.Store(o576); l574On.Store(o574) })
}

// l578Open: the budget stays open from now on (withL573 caps it), so the raw
// ticks may upgrade.
func l578Open(t *testing.T) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			resetLiteBudget()
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// l578Answer: the exit answers req with resp; the answer's arrival is timed.
func l578Answer(n *l573Net, iran *mConn, req, resp []byte) chan error {
	done := make(chan error, 1)
	go func() {
		if err := readN(n.exit, req); err == nil {
			n.exit.Write(resp)
		}
	}()
	go func() { done <- readN(iran, resp) }()
	return done
}

// The first link goes dark with the request on it after l573's looks are over
// (the request is sent late). Without the key the raw tick upgrades and no
// answer comes; with it RESCUE brings it, on one extra sub of role 4. With
// every other key on it is still one sub.
func TestL578LateDark(t *testing.T) {
	for _, c := range []struct {
		name    string
		on, all bool
	}{{"off", false, false}, {"on", true, false}, {"on with l573 l574 l576", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			var dark atomic.Bool
			withL573(t, c.all, func(s *msub) bool { return s.key == any(0) && dark.Load() })
			withL578(t, c.on)
			l574On.Store(c.all)
			l576On.Store(c.all)
			n, iran := l573Conn(t, 5781)
			time.Sleep(l573Until + 200*time.Millisecond) // l573's looks are over
			dark.Store(true)
			l578Open(t)
			req, resp := randBytes(300, 1), randBytes(1024, 2)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			done := l578Answer(n, iran, req, resp)
			select {
			case err := <-done:
				o, f := n.count()
				if !c.on && err != nil && f == 0 {
					return // the defect: the handshake's joins were refused, no answer ever
				}
				if !c.on || err != nil || o != 2 || f != 1 {
					t.Fatalf("answered: err %v, links %d, role 4: %d", err, o, f)
				}
				time.Sleep(1200 * time.Millisecond) // no second rescue follows
				iran.mu.Lock()
				hs, live := iran.handshaking, len(iran.subs)
				iran.mu.Unlock()
				if o, f := n.count(); hs || f != 1 || o > 3 || live > 2 {
					t.Fatalf("later: handshaking %v, links %d, role 4: %d, live %d", hs, o, f, live)
				}
			case <-time.After(4 * time.Second):
				iran.mu.Lock()
				hs := iran.handshaking
				iran.mu.Unlock()
				if c.on {
					o, f := n.count()
					t.Fatalf("no answer: handshaking %v, links %d, role 4: %d", hs, o, f)
				}
			}
		})
	}
}

// A slow origin behind a link that reads upgrades as before.
func TestL578SlowOrigin(t *testing.T) {
	withL573(t, false, func(*msub) bool { return false })
	withL578(t, true)
	r0 := l578Stat.rescued.Load()
	n, iran := l573Conn(t, 5782)
	l578Open(t)
	if _, err := iran.Write(randBytes(300, 3)); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "the upgrade", 4*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return iran.handshaking
	})
	if _, f := n.count(); f != 0 || l578Stat.rescued.Load() != r0 {
		t.Fatalf("role 4: %d, rescued %d", f, l578Stat.rescued.Load()-r0)
	}
}

// A tick that finds a RESCUE opening keeps the ticks going (before: the timer
// was not set again, and a rescue that failed left the connection alone).
func TestL578TicksGoOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		withL573(t, false, func(*msub) bool { return true })
		withL578(t, on)
		n, iran := l573Conn(t, 5783)
		l578Open(t)
		iran.mu.Lock()
		iran.lightOpening = true // a rescue's open, pending over two ticks
		iran.mu.Unlock()
		if _, err := iran.Write(randBytes(300, 4)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2200 * time.Millisecond)
		iran.mu.Lock()
		iran.lightOpening = false // it failed
		iran.mu.Unlock()
		time.Sleep(1500 * time.Millisecond)
		if _, f := n.count(); (f == 1) != on {
			t.Fatalf("key %v: role 4: %d", on, f)
		}
	}
}

// A user that only sends: the exit's records came over the good sub, the
// destination's bytes never do. Before l578 the sub on the cut path stayed,
// and stayed primary, for as long as the path was cut.
func TestL578KeepCutBound(t *testing.T) {
	keep := l578KeepFor
	t.Cleanup(func() { l578KeepFor = keep })
	for _, c := range []struct {
		name   string
		bound  time.Duration
		age    time.Duration
		silent bool
		gone   bool
	}{
		{"no bound", 0, time.Minute, false, false},
		{"old", time.Second, 1100 * time.Millisecond, false, true},
		{"just joined", time.Second, 200 * time.Millisecond, false, false},
		{"silent", time.Second, time.Minute, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			l578KeepFor = c.bound
			withL573(t, true, func(*msub) bool { return c.silent })
			withL568(t, true)
			resetLiteBudget()
			l578Open(t)
			m, bad, good := l568DropRig(t)
			m.mu.Lock()
			defer m.mu.Unlock()
			now := time.Now()
			good.l485Join = monoNano(now) - int64(c.age)
			m.prefPrimary = bad
			m.setPrimaryLocked()
			gone := m.rescueCutDropLocked([]*msub{bad, good}, now)
			if gone != c.gone || (m.primary.Load() == good) != c.gone {
				t.Fatalf("given up %v, good copy primary %v", gone, m.primary.Load() == good)
			}
		})
	}
}

// One bound for the sweep, new connections and calls; the sweep leaves a part.
func TestL578OneBound(t *testing.T) {
	withL573(t, true, func(*msub) bool { return true })
	o := mconnStat.open.Load()
	t.Cleanup(func() { mconnStat.open.Store(o) })
	mconnStat.open.Store(0)
	now := time.Unix(time.Now().Unix()+100, 0)
	count := func(n int, f func() bool) (ok int64) {
		for range n {
			if f() {
				ok++
			}
		}
		return ok
	}
	lim := rescMaxPerSec
	old := count(1000, func() bool { return rescueAllowNow(now) })
	fresh := count(20, func() bool { return l573Take(now) })
	call := count(1000, func() bool { return rescueAllowKind(now, l578Call) })
	if old != lim-lim/l578Reserve || fresh != 20 || old+fresh+call != lim {
		t.Fatalf("sweep %d, new %d, calls %d of %d", old, fresh, call, lim)
	}
	now = now.Add(time.Second)
	fresh = count(1000, func() bool { return l573Take(now) })
	if old = count(1000, func() bool { return rescueAllowNow(now) }); fresh != min(lim, l573Rate) || fresh+old > lim {
		t.Fatalf("new %d, then sweep %d", fresh, old)
	}
}

// The dark primary's queue starts with an old chunk that b270 put there, so
// the switch counts itself as covered although the new primary lacks a kept
// chunk: without the key it stays on the dark sub (the call freezes until that
// dies), with it it moves. What the new primary holds is not sent twice.
func TestL578SwitchAll(t *testing.T) {
	cs223Keys(t)
	setDarkcall(t)
	holdDarkcallLoop(t)
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
	old := l578SwitchAll.Load()
	t.Cleanup(func() { l578SwitchAll.Store(old) })
	for _, on := range []bool{false, true} {
		l578SwitchAll.Store(on)
		now := time.Now()
		m, s := l574Conn(true, 2, 1500*time.Millisecond, now)
		s[0].dc.isDark, s[1].dc.isDark = true, true
		to := &msub{m: m, idx: 2, missEnd: m.sendOff}
		to.lastRecv.Store(monoNano(now))
		m.mu.Lock()
		m.subs = append(m.subs, to)
		c0 := darkcallStat.covered.Load()
		m.dcSwitchLocked(s[0], to, now, 0)
		n, cov := len(to.q), darkcallStat.covered.Load() > c0
		m.l578SwitchAllLocked(s[0], to, now)
		again := len(to.q)
		m.mu.Unlock()
		if want := map[bool]int{false: 0, true: 1}[on]; !cov || n != want || again != n {
			t.Fatalf("on=%v: covered %v, %d chunks on the new primary, want %d; again %d", on, cov, n, want, again)
		}
	}
}

// Callers whose time is from the second before do not open the bound again:
// two late and early ones in turn stay within one second's bound.
func TestL587LateSecond(t *testing.T) {
	o := mconnStat.open.Load()
	t.Cleanup(func() { mconnStat.open.Store(o) })
	mconnStat.open.Store(0)
	run := func(name string, lim int64, now time.Time, f func(time.Time) bool) {
		n := int64(0)
		for i := range 4000 {
			at := now
			if i%2 == 1 {
				at = now.Add(-time.Second)
			}
			if f(at) {
				n++
			}
		}
		if n > lim {
			t.Errorf("%s: %d in one second, bound %d", name, n, lim)
		}
		if !f(now.Add(time.Second)) {
			t.Errorf("%s: the next second is refused", name)
		}
		if !f(now.Add(-time.Minute)) {
			t.Errorf("%s: refused after the clock was set back", name)
		}
	}
	base := time.Unix(time.Now().Unix()+1000, 0)
	withL573(t, true, func(*msub) bool { return true })
	run("l578Take", rescMaxPerSec, base, func(at time.Time) bool { return l578Take(at, l578Call) })
	run("l573Take", l573Rate, base.Add(200*time.Second), l573Take)
	l573On.Store(false)
	withL578(t, false)
	run("rescueAllowNow", rescMaxPerSec, base.Add(400*time.Second), rescueAllowNow)
}
