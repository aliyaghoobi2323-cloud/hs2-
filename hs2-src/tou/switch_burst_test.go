package tou

import (
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

// burstSim drives Tick3 (two) or Tick (GRE alone) every second over a path
// whose Kharej to Iran way loses in bursts. Plain TCP sends 400 segments a
// second while it has the users, 30 on its few warm links else; an unused
// carrier sends 5 packets a second, one in use 400 and counts the bursts, as
// its service does (burst.go).
type burstSim struct {
	u, g   Switch
	two    bool
	c      AutoConf
	now    time.Time
	rnd    *rand.Rand
	lossAt func(sec int) float64 // of the route, percent
	base   float64               // TCP always loses this, percent

	repairs bool
	open    bool
	extra   float64 // the carriers lose this on top, repaired or not
	inUse   float64 // ... only while used
	late    bool    // the bursts are a standing queue
	bursts  uint64
	was     bool
	sec     int
	log     []string
	moves   []int // seconds
}

func newBurstSim(seed int64, two bool) *burstSim {
	c, _ := AutoConf{LossPct: 5}.Norm()
	m := &burstSim{two: two, c: c, now: time.Unix(1e9, 0), rnd: rand.New(rand.NewSource(seed)), repairs: true, open: true,
		u: Switch{Score: true, Twice: true}, g: Switch{Score: true, Twice: true, GRE: true}}
	m.lossAt = func(int) float64 { return 0 }
	return m
}

// prodBursts: every 1 to 4 min 5 to 20 s of 3 to 11 %, up to second until.
func (m *burstSim) prodBursts(until int) func(int) float64 {
	l := make([]float64, until)
	for t := 60; t < until; {
		p := 3 + 8*m.rnd.Float64()
		for d := 5 + m.rnd.Intn(16); d > 0 && t < until; d, t = d-1, t+1 {
			l[t] = p
		}
		t += 60 + m.rnd.Intn(181)
	}
	return func(s int) float64 {
		if s < until {
			return l[s]
		}
		return 0
	}
}

func (m *burstSim) lost(n int, pct float64) (bad uint64) {
	if pct <= 0 {
		return 0
	}
	for i := 0; ; i++ { // from one lost packet to the next
		if i += int(m.rnd.ExpFloat64() / -math.Log1p(-pct/100)); i >= n {
			return
		}
		bad++
	}
}

func (m *burstSim) run(sec int) {
	for range sec {
		m.now, m.sec = m.now.Add(time.Second), m.sec+1
		p := m.lossAt(m.sec)
		used := m.u.On || m.g.On
		segs := 400
		if used {
			segs = 30
		}
		if p > 0 && !m.was && used {
			m.bursts++
		}
		m.was = p > 0
		down, up := m.lost(segs, p+m.base), m.lost(segs/4, m.base)
		for _, x := range []*Switch{&m.u, &m.g} {
			x.Moved(m.now, time.Minute, 9e6, 1e6)
			n, pc := 5, p+m.extra
			if x.On {
				n, pc = 400, p/20+m.extra+m.inUse // repaired
			}
			if m.open {
				x.UDPSent(m.now, m.c, 0, uint64(n), m.lost(n, pc))
				x.UDPSent(m.now, m.c, 1, uint64(n), m.lost(n, m.extra))
			}
			s := &Status{RTTMs: 80, MinRTTMs: 80}
			if m.late && p > 0 {
				s.RTTMs = 120
			}
			if m.repairs {
				s.Fec = &FecStatus{}
				if x.On {
					s.Fec.Bursts = m.bursts
				}
			}
			x.Carrier(m.now, s)
			x.TCP(m.now, 0, uint64(segs), down)
			x.TCP(m.now, 1, uint64(segs/4), up)
		}
		m.u.TCPAlive()
		changed := false
		if m.two {
			changed = Tick3(m.now, m.c, &m.u, &m.g, m.open, 0, m.open, 0)
		} else {
			changed = m.g.Tick(m.now, "auto", m.c, m.open, 0)
		}
		if changed {
			m.moves = append(m.moves, m.sec)
			why := "TCP: " + m.g.Why
			if m.u.On {
				why = "UDP: " + m.u.Why
			} else if m.g.On {
				why = "GRE: " + m.g.Why
			}
			m.log = append(m.log, why)
		}
	}
}

func (m *burstSim) on() bool { return m.u.On || m.g.On }

func setBurst(t *testing.T, on bool) {
	old := viaBurst
	viaBurst = on
	t.Cleanup(func() { viaBurst = old })
}

// The path moves after its second burst, once, and stays; without the key it
// stays on TCP for hours.
func TestBurstMoves(t *testing.T) {
	for _, two := range []bool{false, true} {
		for seed := int64(1); seed <= 3; seed++ {
			setBurst(t, true)
			m := newBurstSim(seed, two)
			m.lossAt = m.prodBursts(2 * 3600)
			m.run(2 * 3600)
			if len(m.moves) != 1 || !m.on() || m.moves[0] > 1200 || !strings.Contains(m.log[0], burstWhy) {
				t.Errorf("two %v seed %d: moves at %v: %q", two, seed, m.moves, m.log)
			}
			setBurst(t, false)
			m = newBurstSim(seed, two)
			m.lossAt = m.prodBursts(2 * 3600)
			m.run(2 * 3600)
			if slices.ContainsFunc(m.log, func(s string) bool { return strings.Contains(s, burstWhy) }) {
				t.Errorf("two %v seed %d: key off: %q", two, seed, m.log)
			}
		}
	}
}

// Bursts that end: back to TCP, not sooner than burstFor and back_s after the
// last. Bursts that come and go never make it change faster than burstFor.
func TestBurstCalmBack(t *testing.T) {
	setBurst(t, true)
	m := newBurstSim(1, true)
	m.lossAt = m.prodBursts(3600)
	m.run(3 * 3600)
	if len(m.moves) != 2 || m.on() || m.moves[1] < 3600+int(burstFor.Seconds()) || m.moves[1] > 3600+2400 {
		t.Errorf("moves at %v: %q", m.moves, m.log)
	}
	for seed := int64(1); seed <= 2; seed++ {
		m := newBurstSim(seed, true)
		b, k := m.prodBursts(12*3600), 900+m.rnd.Intn(2700)
		m.lossAt = func(s int) float64 {
			if s/k%2 == 1 {
				return 0
			}
			return b(s)
		}
		m.run(12 * 3600)
		for i := 1; i < len(m.moves); i++ {
			if m.moves[i]-m.moves[i-1] < int(burstFor.Seconds()) {
				t.Errorf("seed %d, period %d s: moves at %v", seed, k, m.moves)
			}
		}
	}
}

// What must not move: a carrier that is shut, one that loses more than TCP, a
// peer without repair, a healthy route, one burst alone, a standing queue.
func TestBurstStays(t *testing.T) {
	setBurst(t, true)
	for name, set := range map[string]func(m *burstSim){
		"shut":    func(m *burstSim) { m.open = false },
		"worse":   func(m *burstSim) { m.extra = 4 },
		"old":     func(m *burstSim) { m.repairs = false },
		"queue":   func(m *burstSim) { m.late = true },
		"healthy": func(m *burstSim) { m.lossAt, m.base = func(int) float64 { return 0 }, 0.5 },
		"one": func(m *burstSim) {
			m.lossAt = func(s int) float64 {
				if s%3600 > 600 && s%3600 < 615 {
					return 8
				}
				return 0
			}
		},
		"blips": func(m *burstSim) { // a second of loss now and then
			m.lossAt = func(s int) float64 {
				if s%97 == 0 {
					return 10
				}
				return 0
			}
		},
	} {
		for _, two := range []bool{false, true} {
			for seed := int64(1); seed <= 2; seed++ {
				m := newBurstSim(seed, two)
				m.lossAt = m.prodBursts(2 * 3600)
				set(m)
				m.run(2 * 3600)
				if len(m.moves) != 0 {
					t.Errorf("%s, two %v, seed %d: moves at %v: %q", name, two, seed, m.moves, m.log)
				}
			}
		}
	}
}

// A carrier that loses only what it carries cannot be told before: it is left
// again, and each next try waits longer.
func TestBurstWorseInUse(t *testing.T) {
	setBurst(t, true)
	for _, two := range []bool{false, true} {
		m := newBurstSim(3, two)
		m.lossAt, m.inUse = m.prodBursts(6*3600), 4.5
		m.run(6 * 3600)
		t.Logf("two %v: moves at %v", two, m.moves)
		if len(m.moves) < 4 || len(m.moves) > 12 {
			t.Fatalf("two %v: moves at %v: %q", two, m.moves, m.log)
		}
		for i := 2; i < len(m.moves); i += 2 {
			if w := m.moves[i] - m.moves[i-1]; w < int(burstFor.Seconds())<<min(i/2, 3) {
				t.Errorf("two %v: try %d after %d s only: %v", two, i/2, w, m.moves)
			}
		}
	}
}

// A carrier that says itself it holds ready needs no count of TCP: hs2 was
// started anew beside it. Loss that goes on is one burst.
func TestBurstCounts(t *testing.T) {
	setBurst(t, true)
	t0 := time.Unix(1e9, 0)
	s := Switch{Score: true}
	s.Carrier(t0, &Status{Fec: &FecStatus{Bursts: 7}})
	if s.Bursty(t0) {
		t.Fatal("bursts from before counted")
	}
	s.Carrier(t0, &Status{Fec: &FecStatus{Bursts: 7, Ready: true}})
	if !s.Bursty(t0) {
		t.Fatal("ready not taken")
	}
	s.Carrier(t0, nil)
	if s.Bursty(t0) {
		t.Fatal("no carrier")
	}
	s = Switch{Score: true}
	s.Carrier(t0, &Status{Fec: &FecStatus{}})
	for i := range 1200 {
		s.TCP(t0.Add(time.Duration(i)*time.Second), 0, 400, 28)
	}
	if s.burst.n != 1 {
		t.Fatalf("lasting loss: %d bursts", s.burst.n)
	}
}
