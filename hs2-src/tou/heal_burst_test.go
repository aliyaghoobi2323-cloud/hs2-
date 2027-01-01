package tou

import (
	"strings"
	"testing"
	"time"
)

// A path taken for its bursts loses its carrier to failed dials (hs2 of Iran
// restarts) and gets it back by a proof. It is still there for the bursts: a
// carrier that then loses more than TCP is left, as without the restart.
func TestBurstWorseAfterDialBack(t *testing.T) {
	setBurst(t, true)
	for _, two := range []bool{false, true} {
		m := newBurstSim(3, two)
		m.lossAt = m.prodBursts(7200)
		for m.sec < 3600 && !m.on() {
			m.run(1)
		}
		x := &m.g
		if m.u.On {
			x = &m.u
		}
		if !m.on() || !strings.HasPrefix(x.Why, burstWhy) {
			t.Fatal(two, m.log)
		}
		m.run(120)
		x.DialFailedFrom(m.now.Add(-2*time.Second), m.now, false)
		x.DialFailedFrom(m.now.Add(time.Millisecond), m.now, false)
		if m.run(1); m.on() {
			t.Fatal(two, "still on", m.log)
		}
		if m.run(3); !x.ProofDue(m.now) {
			t.Fatal(two, "no proof asked", m.log)
		}
		x.Proof(m.now, true)
		if m.run(1); !x.On {
			t.Fatal(two, "not back", m.log)
		}
		m.inUse = 4
		m.run(900)
		if x.On || !strings.Contains(x.Why, "loses more than TCP") {
			t.Fatal(two, m.log)
		}
	}
}
