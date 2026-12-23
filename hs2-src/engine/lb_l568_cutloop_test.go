package engine

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func withL568(t *testing.T, on bool) {
	t.Helper()
	o, d, g := l568On.Load(), l517Div.Load(), l568GoSpread
	l568GoSpread = 2 * time.Second
	l568On.Store(on)
	l517Div.Store(true)
	t.Cleanup(func() { l568On.Store(o); l517Div.Store(d); l568GoSpread = g })
}

func l568CutAll(ls []Link) map[any]bool {
	var a []any
	for _, l := range ls {
		a = append(a, l)
	}
	return rescueCutMark(nil, a)
}

// The cause: the primary on the one good Iran IP a, unmarked links free there,
// every other IP cut. The second copy goes to a cut link and counts "no
// unmarked link": l517's first step leaves IP a out and falls back to the cut
// links before the step that allows a. (l517 off: the free link is taken.)
func TestL568Cause(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, false)
	withRescue(t, true)
	withRescueCut(t, true)
	withB340(t, true, true)
	withL568(t, false)
	m, ls := pathLinks("a>x", "a>x", "a>y", "b>x", "b>y", "c>x", "c>y")
	prev := l568CutAll([]Link{ls[3], ls[4], ls[5], ls[6]})
	defer rescueCutMark(prev, nil)
	for _, div := range []bool{true, false} {
		av := []any{avoidKey(Link(ls[0]))}
		if div {
			av = append(av, &l517DivMark{keys: []any{avoidKey(Link(ls[0]))}})
		}
		fb := b340Fallback.Load()
		l, rel, ok := m.pickPlaneCall(planeLight, av)
		if !ok || rescueCutKey(l) != div || (b340Fallback.Load() != fb) != div {
			t.Fatalf("l517 mark %v: link %d ok %v", div, linkIndex(ls, l), ok)
		}
		rel()
	}
}

// The drop: held while no good link off both IPs of the good copy would take
// the replacement, taken as soon as one would; a link still lowered (its path
// probed) does not count; past the duplicating rate, moving under a capped budget,
// or its link going (not for a call), the copy goes.
func TestL568Hold(t *testing.T) {
	withRescue(t, true)
	withRescueCut(t, true)
	resetLiteBudget()
	t.Cleanup(resetLiteBudget)
	m, ls := pathLinks("a>x", "b>x", "a>y", "c>x", "c>y")
	e := &mconnEdge{lm: m}
	good := &msub{key: Link(ls[0]), rw: &mconnSub{edge: e}}
	bad := &msub{key: Link(ls[1]), rw: &mconnSub{edge: e}}
	live := []*msub{bad, good}
	c := &mConn{iran: true, id: 255}
	now := time.Now()
	hold := func(cut ...int) bool {
		prev := map[any]bool{}
		for _, i := range cut {
			prev[Link(ls[i])] = true
		}
		var a []any
		for k := range prev {
			a = append(a, k)
		}
		rescueCutMark(nil, a)
		m.l568NoteLocked()
		h := c.l568HoldLocked(good, bad, live, now)
		rescueCutMark(prev, nil)
		return h
	}
	withL568(t, false)
	if hold(1, 2, 3, 4) {
		t.Fatal("key off: held")
	}
	withL568(t, true)
	if !hold(1, 2, 3, 4) {
		t.Fatal("nothing good but the good copy's own link: not held")
	}
	if !hold(1, 3, 4) || !hold(1, 4) {
		t.Fatal("only links on an IP of the good copy: not held")
	}
	if hold(1, 3) {
		t.Fatal("c>y good: held")
	}
	lp := rescueMark(nil, []any{Link(ls[4])})
	h := hold(1, 3)
	rescueMark(lp, nil)
	if !h {
		t.Fatal("c>y still lowered: not held")
	}
	// budget capped: a moving connection gives the copy up, an idle one not
	liteBud.add(now.Unix(), 1_000_000, 500_000)
	if !hold(1, 3, 4) {
		t.Fatal("budget capped, idle: not held")
	}
	busy := func() bool { // a second of bytes a tick, longer than mLiteIdle and every turn
		for i := 0; i < int(mLiteIdle/time.Second)+l568BudTurns+1; i++ {
			now = now.Add(time.Second)
			liteBud.add(now.Unix(), 1_000_000, 500_000)
			good.lastPush = now
			if !hold(1, 3, 4) {
				if i < int(mLiteIdle/time.Second) {
					t.Fatalf("given up after %d s of bytes", i)
				}
				return false
			}
		}
		return true
	}
	if busy() {
		t.Fatal("budget capped, moving: held")
	}
	c.callOn = true
	if !busy() {
		t.Fatal("budget capped, a call: not held")
	}
	c.callOn = false
	resetLiteBudget()
	now = now.Add(time.Second)
	if !hold(1, 3, 4) {
		t.Fatal("moving, budget open: not held")
	}
	// the replacement: only on a good link
	want := func(wait bool, cut ...int) {
		t.Helper()
		var a []any
		for _, i := range cut {
			a = append(a, Link(ls[i]))
		}
		p := rescueCutMark(nil, a)
		m.l568NoteLocked()
		w := c.l568WaitLocked(good, now)
		rescueCutMark(p, nil)
		if w != wait {
			t.Fatalf("cut %v: wait %v", cut, w)
		}
	}
	c.l568Gave = true
	want(true, 1, 3, 4)
	want(false, 1, 3)
	want(false, 1, 3, 4) // once
	// one copy a chunk: gone, a call stays
	c.dupOff = true
	if hold(1, 3, 4) {
		t.Fatal("one-copy connection held")
	}
	c.callOn = true
	if !hold(1, 3, 4) {
		t.Fatal("call not held")
	}
	c.dupOff, c.callOn = false, false
	c.r.next += 10 * mDupMaxRate
	now = now.Add(2 * time.Second)
	if hold(1, 3, 4) {
		t.Fatal("download past the rate held")
	}
	now = now.Add(2 * time.Second)
	if !hold(1, 3, 4) {
		t.Fatal("small again: not held")
	}
	// the bad copy's link is going
	m.links[1].retiring = true
	if !hold(1, 3, 4) {
		t.Fatal("link going: given up at once, not spread")
	}
	now = now.Add(l568GoSpread)
	c.callOn = true
	if !hold(1, 3, 4) {
		t.Fatal("link going: call not held")
	}
	c.callOn = false
	if hold(1, 3, 4) {
		t.Fatal("link going: held past the spread")
	}
	if c.l568Gave {
		t.Fatal("link going: the replacement waits for a good link")
	}
	// the good copy's link fell silent and is heard again: not trusted yet
	sil := true
	h2 := func(*msub, int64) bool { return sil }
	l511SilentHook.Store(&h2)
	defer l511SilentHook.Store(nil)
	if !c.l568ShakyLocked(good, now) {
		t.Fatal("silent link trusted")
	}
	sil = false
	if !c.l568ShakyLocked(good, now.Add(l568Settle/2)) || c.l568ShakyLocked(good, now.Add(l568Settle)) {
		t.Fatal("heard again: trusted before, or not after, l568Settle")
	}
	m.links[1].retiring = false
	if m.links[4].retiring = true; !hold(1, 3) {
		t.Fatal("the one good link retires: not held")
	}
}

// An idle second sub on a cut link stays with the key.
func TestL568KeepLowered(t *testing.T) {
	withRescueCut(t, true)
	setL560(t, true, 10*time.Second)
	_, iran, exit := newLitePair(t)
	mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	iran.mu.Lock()
	defer iran.mu.Unlock()
	now := time.Now()
	p := iran.primary.Load()
	var s *msub
	for _, x := range iran.subs {
		x.lastPush = now.Add(-time.Minute)
		x.lastRecv.Store(monoNano(now.Add(-time.Minute)))
		if x != p {
			s = x
		}
	}
	rescueLow.Store(s.key, true)
	defer rescueLow.Delete(s.key)
	defer rescueCutMark(rescueCutMark(nil, []any{s.key}), nil)
	for _, on := range []bool{false, true} {
		withL568(t, on)
		if iran.l560KeepLocked(s, p, now) != on {
			t.Fatalf("key %v: kept %v", on, !on)
		}
		s.l560Kept = false
		p.lastPush = now.Add(-7 * time.Second) // the good one joined 7 s ago
		if iran.l560KeepLocked(s, p, now) != on {
			t.Fatalf("key %v, fresh primary: kept %v", on, !on)
		}
		p.lastPush = now.Add(-time.Minute)
	}
}

// l568Net: a pool of fake links whose streams reach real exit connections.
type l568Net struct {
	mu    sync.Mutex
	exits map[uint64]*mConn
	joins atomic.Int64   // join subs opened
	onCut atomic.Int64   // ... on a cut link
	wg    sync.WaitGroup // accepts in flight (they read the knobs the cleanups write)
}

type l568FakeLink struct {
	*mcLink
	n *l568Net
}

func (l *l568FakeLink) OpenStream() (stream, error) {
	a, b := net.Pipe()
	sa, sb := newTSub(a), newTSub(b)
	l.n.wg.Add(1)
	go func() {
		defer l.n.wg.Done()
		h := make([]byte, mconnHdrLen)
		if _, err := io.ReadFull(sb, h); err != nil {
			sb.Close()
			return
		}
		id, role := binary.BigEndian.Uint64(h[3:11]), h[11]
		l.n.mu.Lock()
		x := l.n.exits[id]
		l.n.mu.Unlock()
		if role != mconnRoleFirst {
			l.n.joins.Add(1)
			if rescueCutKey(Link(l)) {
				l.n.onCut.Add(1)
			}
		}
		x.attach(sb, role)
	}()
	return sa, nil
}

// Many connections, most links cut for a while, then all good again: the
// closes and joins a minute with the key off and on, every byte delivered.
func TestL568CrowdLoop(t *testing.T) {
	const conns, bad = 120, 24 * time.Second
	var perMin [2]float64
	for i, on := range []bool{false, true} {
		withRescue(t, true)
		withRescueCut(t, true)
		withB340(t, true, true)
		withDupPaths(t, false)
		setL560(t, true, 10*time.Second)
		setLite(t, true)
		withL568(t, on)
		resetLiteBudget()
		l560FeedBudget(t, 0) // a busy process, room for copies
		n := &l568Net{exits: map[uint64]*mConn{}}
		// 2 links of 5 on the one good Iran IP (production: 40 %)
		lm := mcManager()
		var cut []Link
		for k := 0; k < 40; k++ {
			ml := newMCLink(capPortTags | capMConn)
			ml.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn, Flags: flagMConnCloseHS})
			ml.mtr.path = string(rune('b'+k%7)) + ">" + string(rune('x'+k%2))
			ml.mtr.rttMicros.Store(50_000)
			if k%5 < 2 {
				ml.mtr.path = "a>" + string(rune('x'+k%2))
			}
			l := &l568FakeLink{ml, n}
			lm.links = append(lm.links, &managedLink{link: l, id: k, mtr: ml.mtr})
			lm.exitInfo.Store(ml.mtr.peerInfo.Load())
			if k%5 >= 2 {
				cut = append(cut, l)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		var ir, ex []*mConn
		var edges []*mconnEdge
		for k := 0; k < conns; k++ {
			id := uint64(k + 1)
			x := newMConnExit(id)
			n.mu.Lock()
			n.exits[id] = x
			n.mu.Unlock()
			e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: id}
			c, err := newMConnIran(id, e.open)
			if err != nil {
				t.Fatal(err)
			}
			ir, ex, edges = append(ir, c), append(ex, x), append(edges, e)
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var broken atomic.Int64
		for k := range ir {
			if k%3 != 0 { // two of three stay idle
				go io.Copy(io.Discard, ir[k])
				go func(c, x *mConn) {
					go io.Copy(io.Discard, x)
					for i := 0; i < 8; i++ { // until both copies are established, then idle
						c.Write([]byte("hello"))
						x.Write([]byte("hello"))
						time.Sleep(time.Second)
					}
				}(ir[k], ex[k])
				continue
			}
			wg.Add(1)
			go func(c, x *mConn) { // an echo of 200 B each 300 ms
				defer wg.Done()
				b, r := make([]byte, 200), make([]byte, 200)
				for {
					select {
					case <-stop:
						return
					case <-time.After(300 * time.Millisecond):
					}
					if _, err := c.Write(b); err != nil {
						broken.Add(1)
						return
					}
					if _, err := io.ReadFull(x, r); err != nil {
						broken.Add(1)
						return
					}
					x.Write(r)
					if _, err := io.ReadFull(c, r); err != nil {
						broken.Add(1)
						return
					}
				}
			}(ir[k], ex[k])
		}
		dual := func() int {
			d := 0
			for _, c := range ir {
				if liveSubs(c) == 2 {
					d++
				}
			}
			return d
		}
		mWaitFor(t, "duals", 20*time.Second, func() bool { return dual() > conns*9/10 })
		// the paths go bad
		var low []any
		for _, l := range cut {
			low = append(low, l)
		}
		lp := rescueMark(nil, low)
		cp := l568CutAll(cut)
		lm.mu.Lock()
		lm.l568NoteLocked()
		lm.mu.Unlock()
		d0, j0, c0 := rescueCutDrop.Load(), n.joins.Load(), n.onCut.Load()
		time.Sleep(bad / 3) // the conns wholly on cut links move
		d1, j1, c1 := rescueCutDrop.Load(), n.joins.Load(), n.onCut.Load()
		time.Sleep(bad)
		d2, j2, c2 := rescueCutDrop.Load(), n.joins.Load(), n.onCut.Load()
		dBad := dual()
		// held or not, the primary is off the cut links (a good copy is there)
		onBad := 0
		for _, c := range ir {
			c.mu.Lock()
			if p := c.primary.Load(); p != nil && rescueCutKey(p.key) {
				onBad++
			}
			c.mu.Unlock()
		}
		// the b links retire: their copies go, spread; no join
		lm.mu.Lock()
		for _, ml := range lm.links {
			if p := l508LinkPath(ml.link); pathHost(p) == "b" || pathHost(p) == "d" {
				ml.retiring = true
			}
		}
		lm.l568NoteLocked()
		lm.mu.Unlock()
		time.Sleep(4 * time.Second)
		dGo, jGo := rescueCutDrop.Load()-d2, n.joins.Load()-j2
		t.Logf("key %v: primaries on a cut link %d; two IPs' links going, 4 s: drops %d joins %d, duals %d", on, onBad, dGo, jGo, dual())
		if on && (onBad > 0 || dGo == 0 || dGo > conns || jGo > dGo) {
			t.Errorf("key on: primaries on a cut link %d; links going: drops %d joins %d", onBad, dGo, jGo)
		}
		// the duplication budget is capped from here on
		capStop := make(chan struct{})
		go func() {
			for {
				select {
				case <-capStop:
					return
				case <-time.After(20 * time.Millisecond):
					liteBud.add(time.Now().Unix(), 0, 50_000_000)
				}
			}
		}()
		dB, jB, cB := rescueCutDrop.Load(), n.joins.Load(), n.onCut.Load()
		// one IP (c) comes back: every bad copy may move there, once
		var part []any
		pc := map[any]bool{}
		for _, l := range cut {
			if pathHost(l508LinkPath(l)) != "c" {
				part = append(part, l)
				pc[l] = true
			}
		}
		lp = rescueMark(lp, part)
		cp = rescueCutMark(cp, part)
		lm.mu.Lock()
		lm.l568NoteLocked()
		lm.mu.Unlock()
		time.Sleep(6 * time.Second)
		d3, j3, c3 := rescueCutDrop.Load(), n.joins.Load(), n.onCut.Load()
		moved := 0
		for _, c := range ir {
			c.mu.Lock()
			ok := true
			for _, x := range c.subs {
				ok = ok && (x.retired || !rescueCutKey(x.key))
			}
			c.mu.Unlock()
			if ok {
				moved++
			}
		}
		t.Logf("key %v: one IP back, budget capped %v, 6 s: drops %d joins %d (on cut %d); %d conns off the cut links, duals %d", on, liteBud.capped(time.Now().Unix()), d3-dB, j3-jB, c3-cB, moved, dual())
		if on && (d3-dB > conns || moved < conns*9/10) {
			t.Errorf("key on: one IP back: drops %d, %d conns off the cut links", d3-dB, moved)
		}
		close(capStop)
		// all good again
		rescueMark(lp, nil)
		rescueCutMark(cp, nil)
		lm.mu.Lock()
		lm.l568NoteLocked()
		lm.mu.Unlock()
		worst := int64(0) // the budget is open again: every connection may take a second sub
		for k := 0; k < 5; k++ {
			a := n.joins.Load()
			time.Sleep(time.Second)
			worst = max(worst, n.joins.Load()-a)
		}
		m := 60 / bad.Seconds()
		perMin[i] = float64(d2-d1) * m
		t.Logf("key %v: %d conns: first %v: drops %d joins %d (on cut %d); then a minute: drops %.0f joins %.0f (on cut %.0f); duals %d; after recovery at most %d joins in a second",
			on, conns, bad/3, d1-d0, j1-j0, c1-c0, perMin[i], float64(j2-j1)*m, float64(c2-c1)*m, dBad, worst)
		if broken.Load() != 0 {
			t.Fatalf("key %v: %d connections broke", on, broken.Load())
		}
		if on && (j2 != j1 || dBad < conns*9/10) {
			t.Errorf("key on: joins %d, duals %d", j2-j1, dBad)
		}
		close(stop)
		wg.Wait()
		for k := range ir {
			ir[k].Close()
			ex[k].Close()
		}
		for _, e := range edges {
			e.end()
		}
		cancel()
		waitConnLoops(t.Logf, mCloseLinger+mRSTWait+2*time.Second)
		mWaitFor(t, "no open in flight", 5*time.Second, func() bool {
			for _, c := range ir {
				c.mu.Lock()
				o := c.lightOpening
				c.mu.Unlock()
				if o {
					return false
				}
			}
			return true
		})
		n.wg.Wait()
	}
	if perMin[0] < conns || perMin[1] > perMin[0]/20 {
		t.Fatalf("drops a minute: key off %.0f (want the loop), on %.0f", perMin[0], perMin[1])
	}
}

// l568DropRig: a light pair, one sub on a cut path, the other good.
func l568DropRig(t *testing.T) (c *mConn, bad, good *msub) {
	withRescue(t, true)
	withRescueCut(t, true)
	setL560(t, true, 10*time.Second)
	_, iran, exit := newLitePair(t)
	mWaitFor(t, "two subs", 4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	iran.mu.Lock()
	defer iran.mu.Unlock()
	bad = iran.primary.Load() // the first sub, as after CUT_DRAIN took its path
	for _, x := range iran.subs {
		x.lastRecv.Store(monoNano(time.Now()))
		if x != bad {
			good = x
		}
	}
	lp, cp := rescueMark(nil, []any{bad.key}), rescueCutMark(nil, []any{bad.key})
	t.Cleanup(func() { rescueMark(lp, nil); rescueCutMark(cp, nil) })
	return iran, bad, good
}

// While the bad copy waits (here: the per-connection backoff) the good one is
// the primary with the key; without it the bad one stays primary.
func TestL568HeldPrimary(t *testing.T) {
	for _, on := range []bool{false, true} {
		withL568(t, on)
		c, bad, good := l568DropRig(t)
		c.r.next = 1 // bytes came (HS2_L573_NEWRESCUE)
		c.mu.Lock()
		now := time.Now()
		c.rcNext = now.Add(time.Minute)
		c.prefPrimary = bad
		c.setPrimaryLocked()
		gone := c.rescueCutDropLocked([]*msub{bad, good}, now)
		p := c.primary.Load()
		c.mu.Unlock()
		if gone || (p == good) != on {
			t.Fatalf("key %v: given up %v, good copy primary %v", on, gone, p == good)
		}
	}
}

// The good copy's link was silent and has just been heard again: without the
// key the drop closes the copy that carries the connection (the defect).
func TestL568ShakyGood(t *testing.T) {
	for _, on := range []bool{false, true} {
		withL568(t, on)
		c, bad, good := l568DropRig(t)
		c.r.next = 1 // bytes came (HS2_L573_NEWRESCUE)
		var sil atomic.Bool
		h := func(s *msub, _ int64) bool { return s == good && sil.Load() }
		l511SilentHook.Store(&h)
		c.mu.Lock()
		now := time.Now()
		live := []*msub{bad, good}
		c.rcNext = now.Add(time.Second)
		sil.Store(true)
		first := c.rescueCutDropLocked(live, now) // the backoff holds
		sil.Store(false)
		gone := c.rescueCutDropLocked(live, now.Add(2*time.Second))
		late := gone || c.rescueCutDropLocked(live, now.Add(l568Settle+time.Second))
		c.mu.Unlock()
		l511SilentHook.Store(nil)
		if first || gone == on || !late {
			t.Fatalf("key %v: closed at once %v, 2 s after the silence %v, after l568Settle %v", on, first, gone, late)
		}
	}
}
