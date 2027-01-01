package engine

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

// dirSim is one auto path with live links of either direction, driven every
// 2 s on a made-up clock as cmd/hs2 drives the hub.
type dirSim struct {
	t     *testing.T
	h     *DirectHub
	now   time.Time
	loss  [2][2]float64 // direction, side: %
	cut   func(direct bool) bool
	links []bool // direct?
	c     []LinkCount
	id    []int
	nid   int
	up    [4]uint64
	upID  int64
	segs  int // segments a link and side per 2 s, download; upload a third
	max   int // most links of the direction not in use while a try ran
	rnd   *rand.Rand
}

func newDirSim(t *testing.T) *dirSim {
	m := &dirSim{t: t, now: time.Unix(1e9, 0), upID: 7, segs: 60, rnd: rand.New(rand.NewSource(1))}
	m.h = NewDirectHub(func(string, ...any) {})
	m.h.now = func() time.Time { return m.now }
	m.h.m["k>i"] = &directPath{want: DirAuto, last: m.now, q: []parkedConn{{nil, m.now}}}
	m.cut = func(d bool) bool { l := m.loss[dirIdx(d)]; return l[0] > 3 || l[1] > 3 }
	for range 12 {
		m.add(false)
	}
	return m
}

func (m *dirSim) add(d bool) {
	m.nid++
	m.links, m.id = append(m.links, d), append(m.id, m.nid)
	m.c = append(m.c, LinkCount{Link: m.nid, Key: "k>i", Direct: d})
}

func (m *dirSim) lost(n int, pct float64) (r uint64) {
	for range n {
		if m.rnd.Float64()*100 < pct {
			r++
		}
	}
	return
}

func (m *dirSim) run(d time.Duration) (changes int) {
	p := m.h.m["k>i"]
	for end := m.now.Add(d); m.now.Before(end); {
		m.now = m.now.Add(2 * time.Second)
		p.last, p.q[0].at = m.now, m.now
		was := p.direct
		for i := range m.c {
			l := m.loss[dirIdx(m.links[i])]
			c := &m.c[i]
			c.Segs, c.Resent = c.Segs+uint64(m.segs), c.Resent+m.lost(m.segs, l[0])
			c.Down, c.Up = c.Down+uint64(m.segs*1400), c.Up+uint64(m.segs*140)
			j := 2 * dirIdx(m.links[i])
			m.up[j], m.up[j+1] = m.up[j]+uint64(m.segs/3), m.up[j+1]+m.lost(m.segs/3, l[1])
		}
		m.h.Count(m.c)
		if m.upID != 0 && m.now.Unix()%6 == 0 {
			m.h.PeerUp(map[string][4]uint64{"i>k": m.up}, m.upID)
		}
		if w, ok := m.h.Turn("k", "i", m.cut(p.direct)); ok {
			for i := range m.links { // one idle link of the wrong direction closes and is dialed again
				if m.links[i] != w {
					m.links, m.id, m.c = append(m.links[:i], m.links[i+1:]...), append(m.id[:i], m.id[i+1:]...), append(m.c[:i], m.c[i+1:]...)
					m.add(m.h.Use("k", "i", m.cut(p.direct)))
					break
				}
			}
		}
		if p.a.trial {
			n := 0
			for _, d := range m.links {
				if d != p.direct {
					n++
				}
			}
			m.max = max(m.max, n)
		}
		if p.direct != was {
			changes++
		}
	}
	return
}

func (m *dirSim) want(direct bool, changes, got int) {
	m.t.Helper()
	if p := m.h.m["k>i"]; p.direct != direct || got != changes {
		m.t.Fatalf("direct %v (want %v), %d changes (want %d): %s", p.direct, direct, got, changes, m.h.Info("k", "i"))
	}
}

// Production, 30 Dec: what the dialing side sends loses 22 %, cut either way.
func TestDirAutoOneSidedRoute(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{21.6, 0}, {0.2, 23}}
	n := m.run(25 * time.Minute)
	m.want(true, 1, n) // the rule before changed 6 times in this time
	if m.max > dirTrialLinks+1 {
		t.Fatalf("%d links in a try", m.max)
	}
	m.want(true, 0, m.run(4*time.Hour))
	if a := m.h.m["k>i"].a; a.trials > 9 { // 1, then 5 10 20 40 60 60 60 min
		t.Fatalf("%d tries", a.trials)
	}
	if s := m.h.Info("k", "i"); !strings.Contains(s, "auto: direct") || !strings.Contains(s, "upload 2") {
		t.Fatal(s)
	}
}

// The mirror image: the reverse direction loses only the small upload.
func TestDirAutoMirror(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{0.2, 23}, {21.6, 0}}
	m.want(false, 0, m.run(3*time.Hour))
	if m.h.m["k>i"].a.trials == 0 {
		t.Fatal("never tried")
	}
}

func TestDirAutoHealthy(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{0.5, 0.5}, {0.5, 0.5}}
	m.want(false, 0, m.run(3*time.Hour))
	if n := m.h.m["k>i"].a.trials; n != 0 {
		t.Fatalf("%d tries of a healthy path", n)
	}
}

func TestDirAutoBothBad(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{15, 15}, {15, 15}}
	m.want(false, 0, m.run(4*time.Hour))
	if n := m.h.m["k>i"].a.trials; n < 5 || n > 9 {
		t.Fatalf("%d tries in 4 h", n)
	}
}

// After an hour the route really changes: the path follows, once.
func TestDirAutoRealChange(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{21.6, 0}, {0.2, 23}}
	m.want(true, 1, m.run(time.Hour))
	m.loss = [2][2]float64{{0.2, 0}, {21.6, 23}}
	m.want(false, 1, m.run(65*time.Minute))
	m.want(false, 0, m.run(3*time.Hour))
}

// An Iran that does not count (rc15p30), or the key off: the rule before.
func TestDirAutoOldPeer(t *testing.T) {
	m := newDirSim(t)
	m.upID, m.loss = 0, [2][2]float64{{21.6, 0}, {0.2, 23}}
	if n := m.run(25 * time.Minute); n < 4 {
		t.Fatalf("%d changes", n)
	}
	dirScore = false
	defer func() { dirScore = true }()
	m = newDirSim(t)
	m.loss = [2][2]float64{{21.6, 0}, {0.2, 23}}
	if n := m.run(25 * time.Minute); n < 4 {
		t.Fatalf("key off: %d changes", n)
	}
}

// A try whose dials fail ends and costs the path nothing; a failed dial of the
// direction in use still changes it at once, also during a try.
func TestDirAutoDialFails(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{21.6, 0}, {0.2, 23}}
	p := m.h.m["k>i"]
	for i := 0; i < 100 && (p.a == nil || !p.a.trial); i++ {
		m.run(2 * time.Second)
	}
	for range dirDialFails {
		m.h.Failed("k", "i", true)
	}
	m.want(false, 0, m.run(2*time.Second))
	if p.a.trial {
		t.Fatal("the try goes on")
	}
	m.now = m.now.Add(directBackMax)
	m.h.Failed("k", "i", false)
	m.want(true, 0, 0)
}

// Iran restarts (new id, counts from zero): nothing false is counted.
func TestDirAutoPeerRestart(t *testing.T) {
	m := newDirSim(t)
	m.run(2 * time.Minute)
	m.upID, m.up = 8, [4]uint64{1 << 20, 1 << 19}
	m.h.PeerUp(map[string][4]uint64{"i>k": m.up}, 8)
	m.want(false, 0, m.run(10*time.Minute))
	if s := m.h.m["k>i"].a.num(m.now, 0, dirNeed, true); s.side[1] > 1 {
		t.Fatal(s)
	}
}

func TestDirUpBlock(t *testing.T) {
	dirUp.add("i>k", true, 100, 7)
	up, id := DirUpCounts()
	if up["i>k"] != [4]uint64{0, 0, 100, 7} || id == 0 {
		t.Fatal(up, id)
	}
}

// The cut path itself carries little and as much each way; the tunnel's users
// download over the clean path, and that weighs.
func TestDirAutoTunnelWeighs(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{18, 0}, {0, 18.7}}
	p := m.h.m["k>i"]
	other := LinkCount{Link: "clean", Key: "k>j"}
	for range 450 {
		for i := range m.c {
			m.c[i].Down, m.c[i].Up = m.c[i].Down+0, m.c[i].Up+uint64(m.segs*1260) // evens out what run adds
		}
		other.Down, other.Up = other.Down+200e6, other.Up+10e6
		m.h.Count(append(append([]LinkCount(nil), m.c...), other))
		m.run(2 * time.Second)
		m.h.last["clean"] = other
	}
	m.want(true, 0, 0)
	if w := p.a.bytes; w[0] < 5*w[1] {
		t.Fatal(w)
	}
}

// A busy path has no idle link to close: the try asks for a few dials beside
// them, and no more than that.
func TestDirAutoBusyPath(t *testing.T) {
	m := newDirSim(t)
	m.loss = [2][2]float64{{21.6, 0}, {0.2, 23}}
	p := m.h.m["k>i"]
	for i := 0; i < 100 && (p.a == nil || !p.a.trial); i++ {
		m.run(2 * time.Second)
	}
	n := 0
	for range 50 {
		p.a.given, p.a.links = 0, [2]int{12, 0} // none of the dials came up
		if m.h.Lacks() {
			n++
		}
	}
	if n < dirTrialLinks || n > 2*dirTrialLinks {
		t.Fatalf("%d spare dials", n)
	}
	for range 10 {
		m.h.Turned("k", "i")
	}
	if _, ok := m.h.Turn("k", "i", true); ok {
		t.Fatal("closes links without end")
	}
}

// The next process starts with the directions of the one before.
func TestDirAutoRestore(t *testing.T) {
	r := newDirectRig(t, "tcp4", "127.0.0.1", true)
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	if r.hub.Use("127.0.0.1", "127.0.0.1", false) {
		t.Fatal("auto starts in reverse")
	}
	r = newDirectRigKept(t, map[string]bool{"127.0.0.1>127.0.0.1": true, "x>y": false})
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	if !r.hub.Use("127.0.0.1", "127.0.0.1", false) || !r.hub.Directions()["127.0.0.1>127.0.0.1"] {
		t.Fatal("the direction was lost")
	}
}

// While the path runs over UDP no try begins and a running one ends; back on
// TCP it is measured anew.
func TestDirAutoUDP(t *testing.T) {
	old := dirUDP // rc15p32r3: پیش‌فرض خاموش
	dirUDP = true
	defer func() { dirUDP = old }()
	m := newDirSim(t)
	m.loss = [2][2]float64{{22, 0}, {0, 22}}
	set := func(udp bool) { m.h.SetUDP(map[LBPath]bool{{Local: "k", Remote: "i"}: udp}) }
	a := func() *dirAuto { return m.h.m["k>i"].a }
	m.run(20 * time.Second)
	if !a().trial {
		t.Fatal("no try")
	}
	set(true)
	if a().trial || !strings.Contains(m.h.Info("k", "i"), "over UDP") {
		t.Fatal(m.h.Info("k", "i"))
	}
	n := a().trials
	if m.want(false, 0, m.run(30*time.Minute)); a().trials != n {
		t.Fatal("a try over UDP")
	}
	set(false)
	if a().num(m.now, 0, 1, true).score >= 0 {
		t.Fatal("old numbers")
	}
	m.want(true, 1, m.run(4*time.Minute))
}

// A path with little traffic says how far its count is and how long a try
// still runs; a number once known is not forgotten (production, IPv6 path).
func TestL81DirAutoQuiet(t *testing.T) {
	m := newDirSim(t)
	m.upID, m.segs = 0, 0
	m.run(4 * time.Second)
	if s := m.h.Info("k", "i"); !strings.Contains(s, "measuring: waiting for the Iran side's first counts, ") || !strings.Contains(s, " s left") {
		t.Fatal(s)
	}
	m.upID = 7
	m.run(40 * time.Second)
	m.c[0].Segs += 30
	m.run(2 * time.Second)
	if s := m.h.Info("k", "i"); !strings.Contains(s, "reverse measuring, 0 of 200 packets so far") || !strings.Contains(s, "direct not measured") || strings.Contains(s, "not known") {
		t.Fatal(s)
	}
	m.segs = 60
	m.run(time.Minute)
	if s := m.h.Info("k", "i"); !strings.Contains(s, "reverse loses 0.0%") {
		t.Fatal(s)
	}
	m.segs = 0
	m.cut = func(bool) bool { return true }
	m.run(30 * time.Second)
	if s := m.h.Info("k", "i"); !strings.Contains(s, "a try runs, at most ") || !strings.Contains(s, "direct measuring, 0 of 200 packets so far") {
		t.Fatal(s)
	}
	m.want(false, 0, m.run(7*time.Minute))
	s := m.h.Info("k", "i")
	t.Log(s)
	if !strings.Contains(s, "too little traffic to tell (reverse ") || !strings.Contains(s, "last known 0.0%") || strings.Contains(s, "not known") {
		t.Fatal(s)
	}
}
