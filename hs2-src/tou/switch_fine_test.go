package tou

import (
	"strings"
	"testing"
	"time"
)

// The path seen in production: GRE loses 1.7 %, UDP beside it nothing, TCP is
// shut. It changes once, says why, and stays.
func TestFineSteadyLoss(t *testing.T) {
	m := newFineSim(3, simG)
	m.rt[simT].closed = true
	for range 1200 {
		m.step()
	}
	m.rt[simG].loss[0] = 1.7
	for range 3600 {
		m.step()
	}
	if len(m.hist) != 1 || !m.u.On || !strings.Contains(m.u.Why, "GRE steadily loses") || !strings.Contains(m.u.Why, "Kharej to Iran, UDP 0.0%") {
		t.Fatal(m.hist)
	}
}

// What a carrier lost under load is remembered only if it loses nothing unused.
func TestFineFloor(t *testing.T) {
	for _, idle := range []float64{0, 5} {
		var f fineRec
		now := time.Unix(1e9, 0)
		put := func(s int, n, pct float64) {
			for range s {
				now = now.Add(time.Second)
				f.add(now, 0, n, n*pct/100)
				f.add(now, 1, n, 0)
			}
		}
		put(60, 1000, 5)
		f.left(now, now.Add(-time.Minute), true)
		if x := f.floorNow(now); x[0] < 4.9 || x[0] > 5.1 || x[1] != 0 {
			t.Fatal(x)
		}
		put(301, 5, idle)
		if x := f.floorNow(now); (x[0] > 4.9) != (idle == 0) {
			t.Fatal(idle, x)
		}
		if idle == 0 {
			if now = now.Add(floorBad - 10*time.Minute); f.floorNow(now)[0] == 0 {
				t.Fatal("forgotten too soon")
			}
			if now = now.Add(11 * time.Minute); f.floorNow(now)[0] != 0 {
				t.Fatal("never forgotten")
			}
			if f.left(now, now.Add(-time.Minute), true); f.till.Sub(now) != 2*floorBad {
				t.Fatal("does not grow", f.till.Sub(now))
			}
		}
	}
}

// Silent links and one failed probe: TCP is closed. A refused probe is a restart
// of hs2, silence alone nothing, and a probe from before the silence neither.
func TestFineQuiet(t *testing.T) {
	var k Talk
	now := time.Unix(1e9, 0)
	sec := func(heard bool) time.Time {
		now = now.Add(time.Second)
		return k.Note(now, heard, true)
	}
	for range 5 {
		sec(true)
	}
	for range 30 { // never said much
		if !sec(false).IsZero() {
			t.Fatal("quiet links")
		}
	}
	for range 15 {
		sec(true)
	}
	last := now
	var at time.Time
	for range 3 {
		at = sec(false)
	}
	if !at.Equal(last) {
		t.Fatal(at, last)
	}
	var s Switch
	s.PlainQuiet(at)
	now = now.Add(4 * time.Second)
	if s.tcpDead(now) {
		t.Fatal("no probe")
	}
	s.Probed(at.Add(-time.Second), false)
	if s.tcpDead(now) {
		t.Fatal("a probe from before")
	}
	s.Probed(at.Add(3*time.Second), false)
	if !s.tcpDead(now) {
		t.Fatal("closed")
	}
	if s.ProbeAnswered(); s.quietDead(now) {
		t.Fatal("refused")
	}
	s.Probed(at.Add(4*time.Second), false)
	if s.TCPAlive(); s.tcpDead(now) || s.PlainIsQuiet() {
		t.Fatal("it talks")
	}
}

// Healthy TCP does not take a path from a carrier that loses less.
func TestFineTCPBack(t *testing.T) {
	for _, x := range []struct {
		tcp, gre float64
		back     bool
	}{{0, 0, true}, {1.8, 0, false}, {0.2, 0, true}, {1, 1.2, true}} {
		m := newFineSim(5, simG)
		m.rt[simT].closed = true
		m.rt[simU].closed = true
		m.rt[simG].loss = loss(x.gre)
		for range 900 {
			m.step()
		}
		m.rt[simT].closed, m.rt[simT].loss = false, loss(x.tcp)
		for range 3 * 3600 {
			m.step()
		}
		if back := m.on() == simT; back != x.back {
			t.Errorf("TCP %v GRE %v: %v", x.tcp, x.gre, m.hist)
		}
	}
}

// A clean count that stopped growing, or one that has just turned bad, is no
// reason to go there.
func TestFineOldCounts(t *testing.T) {
	now := time.Unix(1e9, 0)
	var a, b, c fineRec
	for s := range 1200 {
		now = now.Add(time.Second)
		for d := range 2 {
			a.add(now, d, 200, 4)
			if s < 1160 {
				b.add(now, d, 5, 0)
				c.add(now, d, 5, 0)
			} else {
				c.add(now, d, 5, 2.5)
			}
		}
		if s == 1100 {
			if _, _, _, ok := fineBetter(now, time.Time{}, &a, &b, 0, fineOdd, fineSigma); !ok {
				t.Fatal("live and clean")
			}
		}
	}
	if _, _, _, ok := fineBetter(now, time.Time{}, &a, &b, 0, fineOdd, fineSigma); ok {
		t.Fatal("old counts")
	}
	if _, _, _, ok := fineBetter(now, time.Time{}, &a, &c, 0, fineOdd, fineSigma); ok {
		t.Fatal("loses half by now")
	}
}
