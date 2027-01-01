package tou

import (
	"strings"
	"testing"
	"time"
)

// sideSim is a path whose TCP says nothing, as on Kharej with all links in the
// carrier; the idle carrier counts only its pings, about 4 packets a second.
type sideSim struct {
	u, g   Switch
	c      AutoConf
	now    time.Time
	ul, gl func(load bool) [2]float64 // loss by side; load: links use it
	gOK    func(sec int) bool
	n      int
	why    []string
}

func newSideSim(ul, gl [2]float64) *sideSim {
	c, _ := AutoConf{}.Norm()
	m := &sideSim{u: Switch{Score: true, Twice: true, On: true}, g: Switch{Score: true, Twice: true, GRE: true}, c: c, now: time.Unix(1e9, 0)}
	m.ul, m.gl = func(bool) [2]float64 { return ul }, func(bool) [2]float64 { return gl }
	m.gOK = func(int) bool { return true }
	return m
}

func (m *sideSim) run(sec int) (changes int) {
	for range sec {
		m.now, m.n = m.now.Add(time.Second), m.n+1
		gok := m.gOK(m.n)
		for _, x := range []struct {
			s  *Switch
			l  [2]float64
			ok bool
		}{{&m.u, m.ul(m.u.On), true}, {&m.g, m.gl(m.g.On), gok}} {
			x.s.Moved(m.now, time.Minute, 35e5, 8e5) // production: a fifth is upload
			if m.n%5 == 0 && x.ok {
				pk := 21.0
				if x.s.On {
					pk = 20000
				}
				for d := range 2 {
					x.s.UDPSent(m.now, m.c, d, uint64(pk), uint64(pk*x.l[d]/100+0.5))
				}
			}
		}
		if Tick3(m.now, m.c, &m.u, &m.g, true, 0, gok, 0) {
			changes++
			m.why = append(m.why, m.u.Why+"|"+m.g.Why)
		}
	}
	return
}

// Seen in production: UDP over IPv6 lost 9.4 % of the uploads (1.8 % weighed),
// GRE beside it nothing, and auto stayed.
func TestTick3OneBadSide(t *testing.T) {
	coarseOnly(t)
	m := newSideSim([2]float64{0, 9.4}, [2]float64{0, 0})
	if n := m.run(90); n != 1 || !m.g.On || m.u.On || !strings.Contains(m.g.Why, "UDP loses 9.4% one way, GRE 0.0%") {
		t.Fatal(n, m.why)
	}
	if n := m.run(7200); n != 0 {
		t.Fatal(n, m.why)
	}
	viaSide = false
	defer func() { viaSide = true }()
	m = newSideSim([2]float64{0, 9.4}, [2]float64{0, 0})
	if n := m.run(3600); n != 0 || !m.u.On {
		t.Fatal(n, m.why)
	}
}

func TestTick3OneBadSideStays(t *testing.T) {
	coarseOnly(t)
	for _, x := range [][2][2]float64{
		{{0, 4.5}, {0, 0}}, // under the limit
		{{0, 9}, {0, 6}},   // not much better
		{{0, 9}, {3, 0}},   // worse the other way
		{{0, 9}, {9, 0}},   // the same the other way round
		{{0.5, 1}, {0, 0}}, // healthy
		{{0, 9}, {0, 100}}, // shut one way
	} {
		m := newSideSim(x[0], x[1])
		if n := m.run(3600); n != 0 || !m.u.On {
			t.Fatal(x, n, m.why)
		}
	}
	m := newSideSim([2]float64{0, 9.4}, [2]float64{0, 0}) // open 7 s every 3 min
	m.gOK = func(s int) bool { return s%180 < 7 }
	if n := m.run(7200); n != 0 || !m.u.On {
		t.Fatal(n, m.why)
	}
}

// Both lose under load only, so the idle one always looks better.
func TestTick3OneBadSideNoFlap(t *testing.T) {
	m := newSideSim([2]float64{}, [2]float64{})
	l := func(load bool) [2]float64 {
		if load {
			return [2]float64{0, 9}
		}
		return [2]float64{}
	}
	m.ul, m.gl = l, l
	if n := m.run(4 * 3600); n > 9 {
		t.Fatal(n, m.why)
	}
}

// TCP is on its way back: no detour over the other carrier, the clock runs on.
func TestTick3OneBadSideTCPWell(t *testing.T) {
	coarseOnly(t)
	m := newSim3(t, AutoConf{})
	m.tcp = 20
	m.run(120)
	m.want(t, "UDP", 0, m.run(400))
	m.tcp = 0
	m.run(200)
	for range 300 {
		m.run(1)
		m.u.UDPSent(m.now, m.c, 1, 1000, 200)
	}
	m.want(t, "UDP", 0, 0)
	m.want(t, "TCP", 1, m.run(200))
}
