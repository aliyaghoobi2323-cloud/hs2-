package tou

import (
	"testing"
	"time"
)

// Seen on a real path: TCP loses half, UDP dies, GRE 3 s later, both are open
// again after 50 s, and new links stayed on TCP for the hold time.
func TestShelterEnds(t *testing.T) {
	both := func(f func(t *testing.T)) {
		t.Run("fine", f)
		t.Run("coarse", func(t *testing.T) { coarseOnly(t); f(t) })
	}
	run := func(m *fineSim, s int) {
		for range s {
			m.step()
		}
	}
	both(func(t *testing.T) {
		for seed := range int64(10) {
			m := newFineSim(seed, simU)
			m.rt[simT].loss = loss(48)
			run(m, 600)
			m.rt[simU].closed = true
			run(m, 3)
			m.rt[simG].closed = true
			run(m, 50)
			if m.on() != simT {
				t.Fatalf("seed %d: on %d with both carriers closed", seed, m.on())
			}
			m.rt[simU].closed, m.rt[simG].closed = false, false
			s := 0
			for ; m.on() == simT && s < 400; s++ {
				m.step()
			}
			t.Logf("seed %d: %d s after they opened: %s", seed, s, m.hist[len(m.hist)-1].why)
			if s > 15 {
				t.Errorf("seed %d: new links on bad TCP for %d s", seed, s)
			}
		}
	})
	both(func(t *testing.T) { // TCP is well: it keeps the path, also after an outage of the whole route
		for seed := range int64(10) {
			m := newFineSim(seed, simU)
			run(m, 600)
			for i := range m.rt {
				m.rt[i].closed = true
			}
			run(m, 8)
			for i := range m.rt {
				m.rt[i].closed = false
			}
			run(m, 15)
			n := len(m.hist)
			if run(m, 1200); m.on() != simT || len(m.hist) > n+1 {
				t.Errorf("seed %d: on %d, %d changes after the outage", seed, m.on(), len(m.hist)-n)
			}
		}
	})
	both(func(t *testing.T) { // the carriers open for 20 s in every 40: ever fewer changes
		for seed := range int64(10) {
			m := newFineSim(seed, simU)
			m.rt[simT].loss = loss(48)
			run(m, 600)
			for range 90 {
				m.rt[simU].closed, m.rt[simG].closed = true, true
				run(m, 20)
				m.rt[simU].closed, m.rt[simG].closed = false, false
				run(m, 20)
			}
			if n := len(m.hist); n > 14 {
				t.Errorf("seed %d: %d changes in an hour", seed, n)
			} else {
				t.Logf("seed %d: %d changes in an hour", seed, n)
			}
		}
	})
}

func TestShelterOfOneCarrier(t *testing.T) {
	c, _ := AutoConf{}.Norm()
	now := time.Unix(1e9, 0)
	s := Switch{Score: true, Twice: true}
	s.Take(now, "start")
	tick := func(ok bool) {
		now = now.Add(time.Second)
		s.TCP(now, 0, 100, 48)
		s.TCP(now, 1, 100, 48)
		if ok {
			s.UDPSent(now, c, 0, 5, 0)
			s.UDPSent(now, c, 1, 5, 0)
		}
		s.Tick(now, "auto", c, ok, 0)
	}
	for range 400 {
		tick(true)
	}
	for range 30 {
		tick(false)
	}
	if s.On {
		t.Fatal("on a closed carrier")
	}
	n := 0
	for ; !s.On && n < 400; n++ {
		tick(true)
	}
	if n > 15 {
		t.Errorf("back after %d s", n)
	}
}
