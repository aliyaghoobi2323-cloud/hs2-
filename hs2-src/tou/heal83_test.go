package tou

import (
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"
)

// Production 2027-01-01 12:32:31: hs2 of Iran restarts, its GRE stays up. A
// refused dial closed GRE for 95 s.
func TestL83RefusedKeepsCarrier(t *testing.T) {
	err := fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	if !DialAnswered(err) || !DialAnswered(io.EOF) || DialAnswered(syscall.EHOSTUNREACH) || DialAnswered(syscall.ETIMEDOUT) {
		t.Fatal("which errors are an answer")
	}
	for _, via := range []string{"gre", "auto"} {
		m := newScoreSim()
		m.s.Twice, m.s.GRE, m.tcp = true, true, [2]float64{35, 35}
		m.run(120)
		if !m.s.On {
			t.Fatal("not on GRE")
		}
		tick := func(n int, plain bool) (off int) {
			for i := range n {
				m.now = m.now.Add(time.Second)
				if i < 12 { // the time hs2 is down
					m.s.DialRefused(m.now, plain)
				}
				m.s.Tick(m.now, via, m.c, true, 0)
				if !m.s.On {
					off++
				}
			}
			return
		}
		if n := tick(120, false); n != 0 {
			t.Fatalf("%s: TCP for %d s after a restart", via, n)
		}
		// one dial of the restart runs into its deadline
		m.s.DialRefused(m.now, false)
		m.s.DialFailedFrom(m.now.Add(-2*time.Second), m.now, false)
		m.s.Tick(m.now.Add(time.Second), via, m.c, true, 0)
		if !m.s.On {
			t.Fatalf("%s: one late dial of a restart", via)
		}
		m.s.DialOK()
		// never answers in there, while TCP reaches it: off within 3 s, and it stays off
		if n := tick(60, true); n < 57 {
			t.Fatalf("%s: on a carrier hs2 does not listen in, off %d of 60 s", via, n)
		}
	}
}

// The way back from failed dials: a proof through the carrier, no hold.
func TestL83DialBackNoHold(t *testing.T) {
	for _, via := range []string{"gre", "auto"} {
		m := newScoreSim()
		m.s.Twice, m.s.GRE, m.tcp = true, true, [2]float64{35, 35}
		m.run(120)
		tick := func(up bool) {
			m.now = m.now.Add(time.Second)
			m.s.Tick(m.now, via, m.c, up, 0)
		}
		fail := func() {
			m.s.DialFailedFrom(m.now.Add(-2*time.Second), m.now, false)
			m.s.DialFailedFrom(m.now.Add(time.Millisecond), m.now, false)
			tick(true)
		}
		fail()
		if m.s.On || m.s.died {
			t.Fatalf("%s: on %v, died %v", via, m.s.On, m.s.died)
		}
		n := 0
		for ; !m.s.On && n < 400; n++ {
			if m.s.ProofDue(m.now) {
				m.s.Proof(m.now, n > 6)
			}
			tick(true)
		}
		if n > 15 {
			t.Fatalf("%s: back after %d s", via, n)
		}
		// each turn waits longer: no flapping where dials keep failing but proofs pass
		turns := 0
		for range 600 {
			if m.s.On {
				fail()
				turns++
			}
			if m.s.ProofDue(m.now) {
				m.s.Proof(m.now, true)
			}
			tick(true)
		}
		if turns > 9 {
			t.Fatalf("%s: %d turns in 10 min", via, turns)
		}
		// it dies meanwhile: as any death, the proof is void
		if m.s.On {
			fail()
		}
		m.s.Proof(m.now, true)
		tick(false)
		if m.s.heal.byDial || !m.s.died || m.s.On {
			t.Fatalf("%s: a dead carrier", via)
		}
	}
}

func TestL83DialBackTick3(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.tcp, m.uOK, m.ul = 35, false, 0
	m.run(400)
	if !m.g.On {
		t.Fatal(m.log)
	}
	m.g.DialFailedFrom(m.now.Add(-2*time.Second), m.now, false)
	m.g.DialFailedFrom(m.now.Add(time.Millisecond), m.now, false)
	m.run(1)
	if m.g.On || m.g.deaths != 0 {
		t.Fatal(m.log, m.g.deaths)
	}
	m.run(3)
	if !m.g.ProofDue(m.now) {
		t.Fatal("no proof asked")
	}
	m.g.Proof(m.now, true)
	if m.run(1); !m.g.On {
		t.Fatal(m.log)
	}
	if m.run(600) != 0 {
		t.Fatal(m.log)
	}
}
