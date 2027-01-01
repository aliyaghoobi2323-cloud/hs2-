package tou

import (
	"strings"
	"testing"
	"time"
)

// sim3 drives Tick3 on a made-up clock: links over TCP while nothing is on, a
// probe every 15 s, both carriers warm.
type sim3 struct {
	u, g   Switch
	c      AutoConf
	now    time.Time
	tcp    float64 // loss %; 100: nothing gets through
	links  bool    // plain links with traffic
	uOK    bool
	gOK    bool
	ul, gl float64
	log    []string
	n      int
}

func newSim3(t *testing.T, c AutoConf) *sim3 {
	c, err := c.Norm()
	if err != nil {
		t.Fatal(err)
	}
	return &sim3{u: Switch{Score: true, Twice: true}, g: Switch{Score: true, Twice: true, GRE: true}, c: c, now: time.Unix(1e9, 0), links: true, uOK: true, gOK: true}
}

func (m *sim3) run(sec int) (changes int) {
	for range sec {
		m.now = m.now.Add(time.Second)
		m.n++
		m.u.Moved(m.now, time.Minute, 9e6, 1e6)
		m.g.Moved(m.now, time.Minute, 9e6, 1e6)
		segs := func(n uint64) {
			for d := range 2 {
				for _, x := range []*Switch{&m.u, &m.g} {
					x.TCP(m.now, d, n, uint64(float64(n)*m.tcp/100))
				}
			}
		}
		if m.links && m.tcp < 100 {
			segs(100)
			m.u.TCPAlive()
		}
		if m.n%15 == 0 {
			m.u.Probed(m.now.Add(-4*time.Second), m.tcp < 100)
			segs(map[bool]uint64{true: 95, false: 40}[m.tcp < 100])
		}
		for d := range 2 {
			m.u.UDPSent(m.now, m.c, d, 4, uint64(0))
			m.g.UDPSent(m.now, m.c, d, 4, uint64(0))
			if m.n%5 == 0 {
				m.u.UDPSent(m.now, m.c, d, 100, uint64(m.ul))
				m.g.UDPSent(m.now, m.c, d, 100, uint64(m.gl))
			}
		}
		if Tick3(m.now, m.c, &m.u, &m.g, m.uOK, m.ul, m.gOK, m.gl) {
			changes++
			w := "TCP: " + m.u.Why + "|" + m.g.Why
			if m.u.On {
				w = "UDP: " + m.u.Why
			} else if m.g.On {
				w = "GRE: " + m.g.Why
			}
			m.log = append(m.log, w)
		}
		if m.u.On && m.g.On {
			m.log = append(m.log, "BOTH")
		}
	}
	return
}

func (m *sim3) want(t *testing.T, on string, changes, got int) {
	t.Helper()
	now := map[[2]bool]string{{false, false}: "TCP", {true, false}: "UDP", {false, true}: "GRE", {true, true}: "both"}[[2]bool{m.u.On, m.g.On}]
	if now != on || got != changes {
		t.Fatalf("on %s (want %s), %d changes (want %d): %v", now, on, got, changes, m.log)
	}
}

func TestTick3Filter(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.want(t, "TCP", 0, m.run(1200))
	m.tcp, m.uOK = 100, false // both shut, GRE open
	m.want(t, "GRE", 1, m.run(45))
	if !strings.Contains(m.g.Why, "TCP does not get through, GRE") {
		t.Fatal(m.g.Why)
	}
	m.want(t, "GRE", 0, m.run(1800))
	m.uOK = true // UDP is back: no reason to move
	m.want(t, "GRE", 0, m.run(900))
	m.tcp = 0
	m.want(t, "GRE", 0, m.run(590)) // ten good minutes first
	m.want(t, "TCP", 1, m.run(120))
	m.want(t, "TCP", 0, m.run(1200))
}

func TestTick3LossTakesUDP(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.run(300)
	m.tcp = 10
	m.want(t, "UDP", 1, m.run(90))
	m.want(t, "UDP", 0, m.run(3600))
	m = newSim3(t, AutoConf{}) // UDP loses too, GRE does not
	m.tcp, m.ul = 20, 8
	m.want(t, "GRE", 1, m.run(120))
	m = newSim3(t, AutoConf{}) // all three alike: stay
	m.tcp, m.ul, m.gl = 12, 11, 12
	m.want(t, "TCP", 0, m.run(1800))
	m = newSim3(t, AutoConf{}) // a small lead does not pay for GRE
	m.tcp, m.ul, m.gl = 20, 2, 1
	m.want(t, "UDP", 1, m.run(120))
}

// GRE came up a little earlier than UDP: UDP all the same, once it is known.
func TestTick3UDPFirst(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.tcp, m.uOK = 15, false
	m.want(t, "TCP", 0, m.run(20))
	m.uOK = true
	m.want(t, "UDP", 1, m.run(100))
	m = newSim3(t, AutoConf{}) // UDP comes and goes: GRE does not wait for it
	m.tcp = 15
	for range 12 {
		m.uOK = !m.uOK
		m.run(10)
	}
	m.want(t, "GRE", 1, len(m.log))
}

// The carrier in use dies: straight to the other one, not over a bad TCP.
// TCP loses less than asks for a carrier but enough for the load balancer to
// leave the path: a carrier that repairs takes it, and TCP gets it back once well.
func TestTick3Repair(t *testing.T) {
	coarseOnly(t)
	m := newSim3(t, AutoConf{})
	m.tcp, m.ul, m.gl = 4, 4, 0
	if m.run(600); m.u.On || m.g.On {
		t.Fatal("without repair:", m.log)
	}
	m.g.Repair = true
	if m.run(90); !m.g.On {
		t.Fatal("with repair:", m.log)
	}
	if n := m.run(3600); n != 0 {
		t.Fatal("does not stay:", m.log)
	}
	m.tcp = 0
	if m.run(700); m.g.On {
		t.Fatal("TCP is well:", m.log)
	}
	m.tcp = 2.5
	if n := m.run(3600); n != 0 {
		t.Fatal("at 2.5%:", m.log)
	}
}

func TestTick3Failover(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.tcp, m.uOK = 100, false
	m.want(t, "GRE", 1, m.run(60))
	m.run(60)
	m.uOK = true
	m.run(20)
	m.gOK = false
	m.want(t, "UDP", 1, m.run(1)) // inside the hold time
	if m.g.On || !strings.Contains(m.u.Why, "GRE does not get through, UDP") {
		t.Fatal(m.u.Why)
	}
	m.uOK = false // nothing left
	m.want(t, "TCP", 1, m.run(1))
	m.gOK = true
	m.want(t, "TCP", 0, m.run(6)) // open is not enough
	m.want(t, "GRE", 1, m.run(6))
	m = newSim3(t, AutoConf{}) // lossy TCP the same; healthy TCP takes it
	m.tcp = 12
	m.run(120)
	m.uOK = false
	m.want(t, "GRE", 1, m.run(1))
	m.tcp = 0
	m.run(100)
	m.gOK = false
	m.want(t, "TCP", 1, m.run(1))
}

// Nothing known of TCP is not health: neither no links nor failing probes.
func TestTick3SilenceIsNotHealth(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.tcp = 100
	m.want(t, "UDP", 1, m.run(60))
	m.links = false
	m.want(t, "UDP", 0, m.run(3600))
	for range 3600 { // not even probes
		m.now = m.now.Add(time.Second)
		if Tick3(m.now, m.c, &m.u, &m.g, true, 0, true, 0) {
			t.Fatal(m.u.Why)
		}
	}
}

func TestTick3NoFlap(t *testing.T) {
	m := newSim3(t, AutoConf{})
	m.want(t, "TCP", 0, m.run(3600))
	n := 0
	for i := range 120 { // two hours of TCP bad and good by the minute, GRE dying often
		m.tcp = float64(i % 2 * 20)
		m.gOK = i%3 != 0
		n += m.run(60)
	}
	if n > 1 || !m.u.On {
		t.Fatalf("%d changes: %v", n, m.log)
	}
	n = 0
	m = newSim3(t, AutoConf{}) // both carriers die in turn over a lossy TCP
	m.tcp = 20
	for i := range 60 {
		m.uOK, m.gOK = i%4 != 0, i%4 != 2
		n += m.run(60)
	}
	if n > 32 {
		t.Fatalf("%d changes: %v", n, m.log)
	}
	for _, x := range m.log {
		if x == "BOTH" {
			t.Fatal("both on")
		}
	}
	// one failed probe, or two within a moment, is not death
	m = newSim3(t, AutoConf{})
	m.run(300)
	m.u.Probed(m.now, false)
	m.want(t, "TCP", 0, m.run(5))
	m.u.Probed(m.now, false)
	m.links = false
	m.want(t, "TCP", 0, m.run(4))
}

// GRE down for good: Tick3 does what Tick does with UDP alone.
func TestTick3SameAsTickWithoutGRE(t *testing.T) {
	coarseOnly(t)
	for _, c := range [][2]float64{{0, 0}, {10, 0}, {25, 5}, {4, 0}, {12, 11}, {1, 30}} {
		m := newSim3(t, AutoConf{})
		m.gOK = false
		o := newSim3(t, AutoConf{})
		for k := range 4 {
			m.tcp, m.ul = c[0]*float64(1-k%2), c[1]
			o.tcp, o.ul = m.tcp, m.ul
			for range 900 {
				m.run(1)
				o.now = o.now.Add(time.Second)
				o.n++
				o.u.Moved(o.now, time.Minute, 9e6, 1e6)
				for d := range 2 {
					o.u.TCP(o.now, d, 100, uint64(100*o.tcp/100))
					if o.n%15 == 0 {
						o.u.TCP(o.now, d, 95, uint64(95*o.tcp/100))
					}
					o.u.UDPSent(o.now, o.c, d, 4, 0)
					if o.n%5 == 0 {
						o.u.UDPSent(o.now, o.c, d, 100, uint64(o.ul))
					}
				}
				o.u.Tick(o.now, "auto", o.c, true, o.ul)
				if o.u.On != m.u.On || m.g.On {
					t.Fatalf("%v at %d s: %v against %v (%s)", c, m.n, o.u.On, m.u.On, m.u.Why)
				}
			}
		}
	}
}
