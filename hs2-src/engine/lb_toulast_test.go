package engine

import (
	"testing"
	"time"
)

// touLastPool: links 0-1 plain, the rest in the carrier of the one path; the
// plain ones are idle, the others carry users.
func touLastPool(t *testing.T, n int) (m *LinkManager, ls []*mcLink, dead *bool) {
	t.Helper()
	ow, od, oon := LBUDPWant, LBUDPDead, touLastOn
	paths := make([]string, n)
	for i := range paths {
		paths[i] = "a>b"
	}
	m, ls = pathLinks(paths...)
	dead = new(bool)
	LBUDPWant = func(string) (bool, bool) { return true, true }
	LBUDPDead = func(string) bool { return *dead }
	for i, ml := range m.links {
		if ml.mtr.udp = i >= 2; i >= 2 {
			ml.users.Store(20)
		}
	}
	t.Cleanup(func() {
		touLastOn = true
		LBUDPWant = func(string) (bool, bool) { return false, true }
		*dead = false
		for _, ml := range m.links {
			ml.mtr.udp = false
		}
		m.touLastTick()
		LBUDPWant, LBUDPDead, touLastOn = ow, od, oon
		touStat.warm.Store(0)
		if k := touLastStat.links.Load(); k != 0 {
			t.Errorf("%d marks left", k)
		}
	})
	m.touLastTick()
	return m, ls, dead
}

func TestTouLastMarks(t *testing.T) {
	m, _, dead := touLastPool(t, 12)
	marks := func() (plain, udp int) {
		m.touLastTick()
		for _, ml := range m.links {
			if ml.mtr.touLast.Load() {
				if ml.mtr.udp {
					udp++
				} else {
					plain++
				}
			}
		}
		return
	}
	is := func(what string, wp, wu int) {
		t.Helper()
		if p, u := marks(); p != wp || u != wu {
			t.Fatalf("%s: %d plain, %d udp marked; want %d, %d", what, p, u, wp, wu)
		}
	}
	is("up", 2, 0)
	m.links[0].degraded = true // the warm mark comes off such a link; this one stays
	is("degraded", 2, 0)
	*dead = true
	is("dead", 0, 10)
	*dead = false
	for i, ml := range m.links { // two were heard since, one long before
		if i >= 2 {
			ml.mtr.lastRd.Store(ctrlNow() - int64(13*time.Second))
		}
	}
	m.links[2].mtr.lastRd.Store(ctrlNow() + 1)
	is("back, one of ten heard", 0, 9)
	for _, ml := range m.links[3:6] {
		ml.mtr.lastRd.Store(ctrlNow() + 1)
	}
	is("back, four of ten heard", 2, 6)
	for _, ml := range m.links[6:] {
		ml.mtr.touDeadAt -= int64(touBackFor)
	}
	is("nothing to hear for long", 2, 0)
	for _, ml := range m.links[3:] {
		ml.mtr.udp = false
	}
	is("one left of twelve: stays", 11, 0)
	m.links[2].suspect = true
	is("none usable", 0, 0)
	m.links[2].suspect = false
	is("one of twelve is not enough to begin", 0, 0)
	m.links[3].mtr.udp, m.links[4].mtr.udp = true, true
	is("a quarter", 9, 0)
	touLastOn = false
	is("key off", 0, 0)
}

// Every pick of the pool: an idle plain link is not taken while the carrier
// lives, whatever state its links are in, and is when it is dead.
func TestTouLastEveryPick(t *testing.T) {
	type pick func(m *LinkManager, ls []*mcLink) (Link, func(), bool)
	ml := func(f func(m *LinkManager, ls []*mcLink) *managedLink) pick {
		return func(m *LinkManager, ls []*mcLink) (Link, func(), bool) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if x := f(m, ls); x != nil {
				return x.link, func() {}, true
			}
			return nil, nil, false
		}
	}
	picks := map[string]pick{
		"held":       func(m *LinkManager, _ []*mcLink) (Link, func(), bool) { l, r, ok, _ := m.pickHeld(); return l, r, ok },
		"raw":        func(m *LinkManager, _ []*mcLink) (Link, func(), bool) { return m.Pick() },
		"skip":       func(m *LinkManager, ls []*mcLink) (Link, func(), bool) { return m.pickSkip([]Link{ls[3]}) },
		"plain scan": ml(func(m *LinkManager, _ []*mcLink) *managedLink { x, _ := m.pickLockedFP(0); return x }),
		"storm":      ml(func(m *LinkManager, _ []*mcLink) *managedLink { x, _ := m.pickStormFP(0); return x }),
		"records":    func(m *LinkManager, _ []*mcLink) (Link, func(), bool) { return m.pickPlane(planeLight, nil) },
		"bulk":       func(m *LinkManager, _ []*mcLink) (Link, func(), bool) { return m.pickPlane(planeBulk, nil) },
		"call":       func(m *LinkManager, _ []*mcLink) (Link, func(), bool) { return m.pickPlaneCall(planeLight, nil) },
		"rescue": ml(func(m *LinkManager, ls []*mcLink) *managedLink {
			return m.pickRescueLocked([]any{avoidKey(ls[3])}, m.exitInfo.Load())
		}),
		"call rescue": ml(func(m *LinkManager, ls []*mcLink) *managedLink {
			return m.pickCallRescueLocked([]any{avoidKey(ls[3])}, m.exitInfo.Load(), nil)
		}),
		"by bytes": ml(func(m *LinkManager, _ []*mcLink) *managedLink { return m.pickByBytesLocked(1000) }),
	}
	states := map[string]func(x *managedLink){
		"serving":  func(*managedLink) {},
		"heavy":    func(x *managedLink) { x.heavy = 2 },
		"pressed":  func(x *managedLink) { x.pressed = true },
		"retiring": func(x *managedLink) { x.retiring = true },
		"degraded": func(x *managedLink) { x.degraded = true },
	}
	for name, f := range picks {
		for st, set := range states {
			if name == "by bytes" && (st == "retiring" || st == "degraded") {
				continue // serving links only
			}
			t.Run(name+"/"+st, func(t *testing.T) {
				m, ls, dead := touLastPool(t, 8)
				for _, x := range m.links[2:] {
					set(x)
				}
				if st == "retiring" { // not usable for the share, still marked: they had the mark
					for _, x := range m.links[2:] {
						if !x.mtr.udp || x.mtr.touLast.Load() {
							t.Fatal("setup")
						}
					}
				}
				m.b327Bump()
				for i := 0; i < 60; i++ {
					l, rel, ok := f(m, ls)
					if !ok {
						t.Fatal("no link")
					}
					if linkIndex(ls, l) < 2 {
						t.Fatalf("pick %d: the plain link", i)
					}
					rel()
				}
				*dead = true
				m.touMark()
				m.touLastTick()
				if l, rel, ok := f(m, ls); !ok || linkIndex(ls, l) >= 2 {
					t.Fatal("the carrier is dead: want a plain link")
				} else {
					rel()
				}
				for _, x := range m.links {
					x.mtr.touDead.Store(false)
				}
			})
		}
	}
}

// The second copy of a light connection still goes to the warm link.
func TestTouLastSecondCopy(t *testing.T) {
	m, ls, _ := touLastPool(t, 8)
	m.touMark()
	if !m.links[0].warm {
		t.Fatal("no warm link")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	x, _, _ := m.cs229LiteLocked(planeLight, []any{avoidKey(ls[4])}, m.exitInfo.Load())
	if x == nil || x.mtr.udp {
		t.Fatal("the copy is not on the warm link")
	}
}

func TestTouLastStripe(t *testing.T) {
	m, ls, _ := touLastPool(t, 8)
	for _, x := range m.links[2:] {
		x.users.Store(0)
	}
	for i := 0; i < 60; i++ {
		if l, rel, ok := m.pickStripe(nil); ok {
			if linkIndex(ls, l) < 2 {
				t.Fatal("a stripe on the plain link")
			}
			rel()
		}
	}
	for _, x := range m.links[2:] {
		x.heavy = 1 // no free link but the plain ones
	}
	if l, _, ok := m.pickStripe(nil); ok && linkIndex(ls, l) < 2 {
		t.Fatal("a stripe on the plain link")
	}
	m.links[0].stripeRes = time.Now()
	if stripeReserveIdle(m.links[0]) {
		t.Fatal("kept in the stripe's reserve")
	}
	m.links[0].stripeRes = time.Time{}
}

func TestTouLastL3(t *testing.T) {
	m, _, dead := touLastPool(t, 8)
	var clock int64 = 1
	var ls []*l3Link
	for i, x := range m.links {
		l := laneLink(uint32(i+1), 0)
		l.path, l.touLast = "a>b", &x.mtr.touLast
		l.dupOK = func() bool { return true }
		ls = append(ls, l)
	}
	plain := func(l *l3Link) bool { return l == ls[0] || l == ls[1] }
	for _, lane := range []bool{true, false} {
		s := plainSet(ls...)
		if lane {
			s = laneSet(&clock, ls...)
			s.dup = true
		}
		// the flows are on their links before the path goes to UDP
		*dead = true
		m.touLastTick()
		n := 0
		pkts := [][]byte{}
		for i := 0; i < 400; i++ {
			pkts = append(pkts, udpPacket(uint16(i), 9, 1400), icmpPacket(byte(i>>8), byte(i)))
		}
		for _, p := range pkts {
			if l := s.pick(p); !plain(l) {
				t.Fatal("a dead carrier's link")
			}
		}
		*dead = false
		m.touLastTick()
		for _, p := range pkts {
			f, sec := s.pickDup(p)
			if plain(f) {
				t.Fatalf("lane %v: first copy on the plain link", lane)
			}
			if sec != nil {
				n++
			}
		}
		if lane && n == 0 {
			t.Fatal("no second copies")
		}
		for _, l := range ls[2:] { // only the plain ones are left
			l.dead.Store(true)
		}
		if l := s.pick(pkts[0]); l == nil || !plain(l) {
			t.Fatal("the last live links are taken")
		}
		for _, l := range ls[2:] {
			l.dead.Store(false)
		}
	}
}

func TestMarkCarriers(t *testing.T) {
	b, err := NewLB([]LBPath{{Local: "k", Remote: "i", Addr: "i:1", Weight: 95, Primary: true}, {Local: "k", Remote: "j", Addr: "j:1", Weight: 5}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ms []*linkMeter
	b.hooks = map[any]lbHooks{}
	b.held = map[any]int{}
	for i := 0; i < 8; i++ {
		x := &linkMeter{udp: i%4 > 0}
		ms = append(ms, x)
		b.hooks[i], b.held[i] = lbHooks{mtr: x}, i/4
	}
	b.SetCarrier("k>i", true)
	down := false
	see := func(want ...int) {
		t.Helper()
		b.MarkCarriers(func(p string) bool { return down && p == "k>i" })
		var got []int
		for i, x := range ms {
			if x.touLast.Load() {
				got = append(got, i)
			}
		}
		if len(got) != len(want) {
			t.Fatal(got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatal(got, want)
			}
		}
	}
	see(0)
	down = true
	see(1, 2, 3)
	down = false
	b.SetCarrier("k>j", true)
	see(0, 4)
	ms[5].udp, ms[6].udp, ms[7].udp = false, false, false // none of its own in UDP: the other path's are there
	see(0, 4, 5, 6, 7)
	down = true
	see(1, 2, 3)
	down = false
	see(0, 4, 5, 6, 7)
	b.SetCarrier("k>i", false)
	b.SetCarrier("k>j", false)
	see()
}

// Tunnel 2, 2026-12-30: 95 and 5 set, no loss, 79 ms.
func TestLBCapKeepsSetShare(t *testing.T) {
	withAuto2(t)
	run := func(on bool, w0, w1 int, loss0 float64) (*LB, []float64) {
		old := lbCapSet
		lbCapSet = on
		defer func() { lbCapSet = old }()
		b, err := NewLB([]LBPath{{Local: "k", Remote: "i", Addr: "i:1", Weight: w0, Primary: true}, {Local: "k", Remote: "j", Addr: "j:1", Weight: w1}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		b.SetAuto(true)
		now := time.Unix(1000, 0)
		b.now = func() time.Time { return now }
		for i := 0; i < 30; i++ {
			now = now.Add(5 * time.Second)
			b.adapt2(map[int]q2Reading{0: {loss: loss0}, 1: {}})
		}
		return b, append([]float64(nil), b.mult...)
	}
	if _, f := run(false, 95, 5, 0); f[0] > 0.06 {
		t.Fatalf("the old rule gave %.2f, not what was seen", f)
	}
	b, f := run(true, 95, 5, 0)
	if f[0] != 1 || f[1] != 1 {
		t.Fatalf("both clean: factors %.2f, want 1 1", f)
	}
	if _, f = run(true, 95, 5, 0.10); f[0] > 0.2 {
		t.Fatalf("10 %% loss on the first: %.2f", f)
	}
	if _, f = run(true, 50, 50, 0.02); f[0] >= 1 {
		t.Fatalf("equal weights, 2 %% loss: %.2f", f)
	}

	// Iran draws the new connections by the report
	m, _ := pathLinks("i>k", "i>k", "j>k", "j>k")
	m.steer = newSteerState()
	r := b.report()
	r.Auto, r.Auto2 = true, true
	m.SteerReport(r)
	m.mu.Lock()
	m.steer.rep.At = time.Unix(1000, 0)
	m.steerTickLocked(time.Unix(1000, 0), 2*time.Second)
	m.mu.Unlock()
	for _, on := range []bool{true, false} {
		old := lbCapSet
		lbCapSet = on
		for _, light := range []bool{true, false} {
			ws, tot := m.steerWeightsLocked(light, []string{"i>k", "j>k"})
			if s := ws[0] / tot; on && (s < 0.94 || s > 0.96) || !on && s > 0.51 {
				t.Errorf("on %v light %v: %.2f of the new connections on the path set to 95 %%", on, light, s)
			}
		}
		lbCapSet = old
	}
}

// Two paths, 15 links and 2, none of the small path's in a carrier yet: both
// paths' plain links are marked at the same tick, and not by one carrier link.
func TestTouLastSmallPath(t *testing.T) {
	yes, no := func(string) bool { return true }, func(string) bool { return false }
	for udp := 0; udp <= 15; udp++ {
		var ls []touLastLink
		for i := 0; i < 17; i++ {
			p := "big"
			if i >= 15 {
				p = "small"
			}
			ls = append(ls, touLastLink{mtr: &linkMeter{udp: i < udp}, path: p, usable: true})
		}
		prev := int64(0)
		touLastMark(ls, &prev, yes, no)
		t.Cleanup(func() { touLastStat.links.Add(-prev) })
		want := int64(0)
		if udp >= 4 {
			want = int64(17 - udp)
		}
		if prev != want {
			t.Errorf("%d in the carrier: %d marked, want %d", udp, prev, want)
		}
	}
}
