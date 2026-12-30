package tou

import (
	"testing"
	"time"
)

// scoreSim: a Switch with Score on, both sides of both carriers.
type scoreSim struct {
	s        Switch
	c        AutoConf
	now      time.Time
	tcp, udp [2]float64
	segs     uint64 // TCP a second and side
	pkts     uint64 // UDP a second and side
}

func newScoreSim() *scoreSim {
	c, _ := AutoConf{}.Norm()
	return &scoreSim{s: Switch{Score: true}, c: c, now: time.Unix(1e9, 0), segs: 100, pkts: 100}
}

func (m *scoreSim) run(sec int) (changes int) {
	for i := 0; i < sec; i++ {
		m.now = m.now.Add(time.Second)
		m.s.Moved(m.now, time.Minute, 9e6, 1e6)
		for d := range 2 {
			m.s.TCP(m.now, d, m.segs, uint64(float64(m.segs)*m.tcp[d]/100))
			m.s.UDPSent(m.now, m.c, d, m.pkts, uint64(float64(m.pkts)*m.udp[d]/100))
		}
		if m.s.Tick(m.now, "auto", m.c, true, max(m.udp[0], m.udp[1])) {
			changes++
		}
	}
	return
}

// Production: TCP loses the download, UDP the upload. The worse side says 22
// against 24 and never leaves TCP.
func TestScoreOneSided(t *testing.T) {
	m := newScoreSim()
	m.tcp, m.udp = [2]float64{22, 0}, [2]float64{0, 24}
	if n := m.run(4 * 3600); n != 1 || !m.s.On {
		t.Fatalf("%d changes, on %v", n, m.s.On)
	}
	m = newScoreSim()
	m.s.Score, m.tcp, m.udp = false, [2]float64{22, 0}, [2]float64{0, 24}
	if n := m.run(3600); n != 0 {
		t.Fatalf("the rule before: %d changes", n)
	}
}

func TestScoreMirrorHealthyEqual(t *testing.T) {
	for _, c := range [][2][2]float64{{{0, 22}, {24, 0}}, {{0, 0}, {0, 0}}, {{15, 15}, {15, 15}}} {
		m := newScoreSim()
		m.tcp, m.udp = c[0], c[1]
		if n := m.run(3 * 3600); n != 0 {
			t.Errorf("%v: %d changes", c, n)
		}
	}
}

func TestScoreRealChange(t *testing.T) {
	m := newScoreSim()
	m.tcp, m.udp = [2]float64{22, 0}, [2]float64{0, 24}
	m.run(3600)
	m.tcp, m.udp = [2]float64{0, 0}, [2]float64{22, 24}
	if n := m.run(3 * 3600); n != 1 || m.s.On {
		t.Fatalf("%d changes, on %v", n, m.s.On)
	}
}

// An idle carrier's few packets decide nothing until there are enough of them.
func TestScoreNeedsSamples(t *testing.T) {
	m := newScoreSim()
	m.tcp, m.pkts = [2]float64{22, 0}, 0
	for i := 0; i < 60; i++ {
		m.s.UDPSent(m.now, m.c, 0, 3, 0)
		m.s.UDPSent(m.now, m.c, 1, 3, 0)
		if n := m.run(1); n != 0 {
			t.Fatalf("changed on %d packets", 3*i)
		}
	}
	if _, u := m.s.Sides(m.now, m.c); u[0] != -1 {
		t.Fatal(u)
	}
	for i := 0; i < 60; i++ {
		m.s.UDPSent(m.now, m.c, 0, 4, 0)
		m.s.UDPSent(m.now, m.c, 1, 4, 0)
		m.run(1)
	}
	if !m.s.On {
		t.Fatal("240 packets a side are enough")
	}
}

func TestWinBounded(t *testing.T) {
	var w Win
	now := time.Unix(1e9, 0)
	for i := 0; i < 100000; i++ {
		now = now.Add(200 * time.Millisecond)
		w.Add(now, time.Minute, 10, 1)
	}
	if p, n := w.Loss(now, time.Minute, 1); len(w.s) > 200 || p < 9.9 || p > 10.1 || n < 2900 || n > 3100 {
		t.Fatal(len(w.s), p, n)
	}
}

// One failed dial in a live carrier leaves an auto path on UDP; two in a row,
// or the carrier's death, do not. via=udp is as before.
func TestDialFailedTwice(t *testing.T) {
	on := func(via string, twice bool) *scoreSim {
		m := newScoreSim()
		m.s.Twice, m.tcp = twice, [2]float64{22, 0}
		m.run(120)
		if !m.s.On {
			t.Fatal("not on UDP")
		}
		if via == "udp" {
			m.s.Tick(m.now, "udp", m.c, true, 0)
		}
		return m
	}
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	fail := func(m *scoreSim, ago time.Duration) { m.s.DialFailedFrom(m.now.Add(-ago), m.now, false) }
	m := on("auto", true)
	fail(m, sec(2))
	if n := m.run(600); n != 0 || m.s.Spared != 1 {
		t.Fatalf("one failure: %d changes, spared %d", n, m.s.Spared)
	}
	m.s.DialOK()
	fail(m, sec(2)) // one again: a dial worked between
	fail(m, sec(2)) // of the same burst: begun before the first one failed
	if n := m.run(60); n != 0 {
		t.Fatal("a burst is one failure")
	}
	fail(m, sec(2))
	if n := m.run(1); n != 1 || m.s.On {
		t.Fatal("the second in a row")
	}
	m = on("auto", true) // the carrier dies: at once
	if !m.s.Tick(m.now, "auto", m.c, false, 0) || m.s.On {
		t.Fatal("death")
	}
	m = on("auto", true) // and at once when it hears nothing as the dial fails
	m.s.DialFailedFrom(m.now.Add(-sec(2)), m.now, true)
	if m.run(1) != 1 {
		t.Fatal("silent")
	}
	m = on("auto", false)
	fail(m, sec(2))
	if m.run(1) != 1 {
		t.Fatal("key off: the rule before")
	}
	m = on("udp", true)
	fail(m, sec(2))
	if !m.s.Tick(m.now.Add(time.Second), "udp", m.c, true, 0) || m.s.On {
		t.Fatal("via=udp changed")
	}
}
