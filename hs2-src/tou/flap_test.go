package tou

import (
	"testing"
	"time"
)

// A route that lets the carrier through for 7 s every few minutes: no turn to
// it, and each short opening makes the next use wait longer.
func TestSwitchShortOpenings(t *testing.T) {
	c, _ := AutoConf{}.Norm()
	s := Switch{Score: true, Twice: true, GRE: true}
	now := time.Unix(1e9, 0)
	run := func(sec int, ok bool) (on int) {
		for range sec {
			now = now.Add(time.Second)
			if s.Tick(now, "gre", c, ok, 0) && s.On {
				on++
			}
		}
		return
	}
	if run(600, true) != 1 {
		t.Fatal("not taken")
	}
	run(1, false)
	shut := now
	for i := range 5 {
		if run(200, false)+run(7, true) != 0 {
			t.Fatal("taken in opening ", i)
		}
	}
	run(1, false)
	if at, n := s.Shut(); n != 5 || !at.Equal(shut) {
		t.Fatal(at, n)
	}
	// the new process after an upgrade knows it
	x := Switch{Score: true, Twice: true, GRE: true}
	at, n := s.Shut()
	x.Restore(now, at, n)
	s = x
	if run(239, true) != 0 {
		t.Fatal("taken before the wait is over")
	}
	if run(5, true) != 1 {
		t.Fatal("not taken after it")
	}
	if at, _ := s.Shut(); !at.IsZero() {
		t.Fatal("still shut")
	}
	// half an hour later it is forgotten
	run(1900, true)
	run(1, false)
	if run(28, true) != 0 || run(5, true) != 1 {
		t.Fatal("one death after a long calm: 30 s")
	}
}

// The same on auto with both carriers, TCP losing half.
func TestTick3ShortOpenings(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.tcp = 50
	if m.run(200); !m.u.On {
		t.Fatal("UDP not taken")
	}
	m.uOK, m.gOK = false, false
	if m.run(5); m.u.On || m.g.On {
		t.Fatal("stays in a dead carrier")
	}
	for range 5 {
		m.uOK, m.gOK = false, false
		n := m.run(200)
		m.uOK, m.gOK = true, true
		if n+m.run(7) != 0 {
			t.Fatal(m.log)
		}
	}
	m.uOK, m.gOK = false, false
	m.run(1)
	m.uOK, m.gOK = true, true
	if m.run(50) != 0 {
		t.Fatal("taken too early", m.log)
	}
	if m.run(20); !m.u.On && !m.g.On { // TCP loses half: not the hold time
		t.Fatal("never taken again", m.log)
	}
}
