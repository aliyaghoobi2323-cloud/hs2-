package engine

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func withL573(t *testing.T, on bool, silent func(*msub) bool) {
	t.Helper()
	old, rate, o578 := l573On.Load(), l573Rate, l578On.Load()
	l578On.Store(false) // withL578 (after this) turns it on
	l573On.Store(on)
	l573SilHook.Store(&silent)
	l573Sec.Store(0)
	setRescue(t, true)
	setLite(t, true)
	resetLiteBudget()
	capLite := func() { liteBud.add(time.Now().Unix(), 1_000_000, 500_000) }
	capLite()
	stop := make(chan struct{})
	go func() { // the budget stays capped
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
				capLite()
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		waitConnLoops(t.Logf, mCloseLinger+mRSTWait+2*time.Second)
		l573On.Store(old)
		l573Rate = rate
		l578On.Store(o578)
		l573SilHook.Store(nil)
		resetLiteBudget()
	})
}

type l573Net struct {
	mu           sync.Mutex
	opens, fresh int
	exit         *mConn
}

func (n *l573Net) count() (int, int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.opens, n.fresh
}

// l573Conn: a connection opened while the budget is capped (raw, with a
// ring) on a link that is dark: the exit never sees its first sub.
func l573Conn(t *testing.T, id uint64) (*l573Net, *mConn) {
	t.Helper()
	n := &l573Net{exit: newMConnExit(id)} // what serveMConnSub opens for a role-4 join of an unknown id
	n.exit.mu.Lock()
	n.exit.rscFresh = true
	n.exit.mu.Unlock()
	iran, err := newMConnIran(id, func(p mPlane, avoid []any) (mSub, any, error) {
		a, b := net.Pipe()
		ia, eb := newTSub(a), newTSub(b)
		n.mu.Lock()
		defer n.mu.Unlock()
		key := n.opens
		n.opens++
		if key == 0 {
			ia.raw = true
			go io.Copy(io.Discard, eb)
			return ia, key, nil
		}
		if _, ok := takeRescueFreshMark(avoid); ok {
			n.fresh++
		}
		n.exit.attach(eb, mconnRoleJoin)
		return ia, key, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if iran.raw1 == nil || !iran.rawW.Load() {
		t.Fatal("the first sub is not raw")
	}
	iran.rescueEnable()
	iran.l573Arm()
	closeAtEnd(t, iran, n.exit)
	return n, iran
}

// Budget capped, the first link dark: without the key no second sub opens
// and no answer comes; with it one RESCUE brings the answer, once and in order.
func TestL573DarkFirstLink(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			withL573(t, on, func(s *msub) bool { return s.key == any(0) })
			n, iran := l573Conn(t, 5731)
			req, resp := randBytes(300, 1), randBytes(1024, 2)
			t0 := time.Now()
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				if err := readN(n.exit, req); err == nil {
					n.exit.Write(resp)
				}
			}()
			go func() { done <- readN(iran, resp) }()
			select {
			case err := <-done:
				d := time.Since(t0)
				if o, f := n.count(); !on || err != nil || d > time.Second || o != 2 || f != 1 {
					t.Fatalf("answered in %v, err %v, links %d, role 4: %d", d, err, o, f)
				}
			case <-time.After(2500 * time.Millisecond):
				if o, _ := n.count(); on || o != 1 {
					t.Fatalf("no answer, links %d", o)
				}
			}
		})
	}
}

// A slow origin behind a link that reads opens nothing; neither does a look
// past the process-wide rate.
func TestL573Bounds(t *testing.T) {
	for _, c := range []struct {
		name   string
		silent bool
		rate   int64
	}{{"slow origin", false, 300}, {"rate", true, 0}} {
		t.Run(c.name, func(t *testing.T) {
			withL573(t, true, func(*msub) bool { return c.silent })
			l573Rate = c.rate
			h0 := l573Stat.held.Load()
			n, iran := l573Conn(t, 5733)
			if _, err := iran.Write(randBytes(300, 3)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(1200 * time.Millisecond)
			if o, _ := n.count(); o != 1 {
				t.Fatalf("%d links", o)
			}
			if (l573Stat.held.Load() > h0) != c.silent {
				t.Fatalf("rate-held %d", l573Stat.held.Load()-h0)
			}
		})
	}
}

// The live sub on a cut path is not given up for a good one that brought
// nothing or whose link is silent; once that link reads, it goes.
func TestL573KeepCut(t *testing.T) {
	silent := false
	withL573(t, true, func(*msub) bool { return silent })
	m := &mConn{iran: true}
	good := &msub{key: 1, l485Join: monoNano(time.Now())}
	if !m.l573KeepCutLocked(good) {
		t.Fatal("nothing received: given up")
	}
	m.r.next = 10
	if m.l573KeepCutLocked(good) {
		t.Fatal("the good link reads: kept")
	}
	silent = true
	if !m.l573KeepCutLocked(good) {
		t.Fatal("the good link silent: given up")
	}
	l573On.Store(false)
	if m.l573KeepCutLocked(good) {
		t.Fatal("key off: kept")
	}
}

// Every other IP cut, the good one (a) stalled: RESCUE leaves out both paths
// of a, and a first sub picked on a moves; with nothing else both stay.
func TestL573OffDarkIP(t *testing.T) {
	withL573(t, true, func(*msub) bool { return true })
	withRescue(t, true)
	withRescueCut(t, true)
	m, ls := pathLinks("a>x", "a>y", "b>x", "c>y")
	off := m.l573OffIP([]any{Link(ls[0])}, []any{Link(ls[0])})
	if !avoided(ls[0], off) || !avoided(ls[1], off) || avoided(ls[2], off) || avoided(ls[3], off) {
		t.Fatalf("avoid %v", off)
	}
	marks := []any{Link(ls[0]), callStuckMark{path: "a>x"}, rescueJoinMark{}}
	if off := m.l573OffIP(marks, []any{Link(ls[0])}); len(off) != len(marks)+2 {
		t.Fatalf("an unmarked link is left: %v", off)
	}
	prev := rescueCutMark(nil, []any{Link(ls[2]), Link(ls[3])})
	off = m.l573OffIP(marks, []any{Link(ls[0])})
	l, _, ok := m.pickPlaneCall(planeLight, off)
	rescueCutMark(prev, nil)
	if _, _, stuck := takeCallStuckMark(off); stuck || !ok || l == Link(ls[0]) || l == Link(ls[1]) {
		t.Fatalf("only cut links left: marks kept %v, picked %v", stuck, ok)
	}
	b := b399On.Load()
	b399On.Store(true)
	t.Cleanup(func() { b399On.Store(b) })
	for _, ml := range m.links {
		ml.b399Stall.Store(ml.link == Link(ls[0]) || ml.link == Link(ls[1]))
	}
	e := &mconnEdge{lm: m}
	kept := func() {}
	if l, _ := e.l573FirstPick(ls[1], kept); l == Link(ls[0]) || l == Link(ls[1]) {
		t.Fatal("the first sub stayed on the stalled path")
	}
	if l, _ := e.l573FirstPick(ls[2], kept); l != Link(ls[2]) {
		t.Fatal("moved off a path that reads")
	}
	l573On.Store(false)
	if l, _ := e.l573FirstPick(ls[1], kept); l != Link(ls[1]) {
		t.Fatal("key off: moved")
	}
	l573On.Store(true)
	m2, l2 := pathLinks("a>x", "a>y")
	if a := m2.l573OffIP([]any{Link(l2[0])}, []any{Link(l2[0])}); len(a) != 1 {
		t.Fatalf("one IP: avoid %v", a)
	}
}

// The bounds grow with the open connections, and only with the key.
func TestL573PerSec(t *testing.T) {
	withL573(t, true, func(*msub) bool { return true })
	o := mconnStat.open.Load()
	t.Cleanup(func() { mconnStat.open.Store(o) })
	for _, c := range []struct {
		on         bool
		open, want int64
	}{{true, 3800, 300}, {true, 60000, 60000 / l573Div}, {false, 60000, 300}} {
		l573On.Store(c.on)
		mconnStat.open.Store(c.open)
		if g := l573PerSec(300); g != c.want {
			t.Fatalf("%+v: %d", c, g)
		}
	}
}
