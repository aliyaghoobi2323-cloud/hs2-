package tou

import (
	"strings"
	"testing"
	"time"
)

// swSim drives a Switch second by second on a made-up clock.
type swSim struct {
	s       Switch
	c       AutoConf
	via     string
	now     time.Time
	tcp, up float64 // TCP loss %: Kharej to Iran, Iran to Kharej
	segs    uint64  // TCP segments a second (0: no traffic)
	usable  bool
	udp     float64
	log     []string
}

func newSim(t *testing.T, via string, c AutoConf) *swSim {
	c, err := c.Norm()
	if err != nil {
		t.Fatal(err)
	}
	return &swSim{c: c, via: via, now: time.Unix(1e9, 0), segs: 100, usable: true}
}

func (m *swSim) run(sec int) (changes int) {
	for i := 0; i < sec; i++ {
		m.now = m.now.Add(time.Second)
		m.s.TCP(m.now, 0, m.segs, uint64(float64(m.segs)*m.tcp/100))
		m.s.TCP(m.now, 1, m.segs, uint64(float64(m.segs)*m.up/100))
		if m.s.Tick(m.now, m.via, m.c, m.usable, m.udp) {
			changes++
			m.log = append(m.log, m.s.Why)
		}
	}
	return
}

func (m *swSim) want(t *testing.T, on bool, changes, got int) {
	t.Helper()
	if m.s.On != on || got != changes {
		t.Fatalf("on=%v (want %v), %d changes (want %d): %v", m.s.On, on, got, changes, m.log)
	}
}

func TestSwitchGoAndBack(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	m.want(t, false, 0, m.run(600)) // clean TCP
	m.tcp = 25
	m.want(t, false, 0, m.run(10)) // 25% for 10 s is under 5% of the minute
	m.want(t, true, 1, m.run(60))
	if !strings.Contains(m.s.Why, "TCP loses") {
		t.Fatal(m.s.Why)
	}
	m.want(t, true, 0, m.run(3600)) // TCP stays bad
	m.tcp = 0
	m.want(t, true, 0, m.run(600)) // the bad minute must leave the window first
	m.want(t, false, 1, m.run(61))
	m.want(t, false, 0, m.run(3600))
}

func TestSwitchUpDirectionCounts(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	m.up = 12 // only Iran to Kharej loses
	m.want(t, true, 1, m.run(90))
}

func TestSwitchUDPDeath(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	m.tcp = 30
	m.want(t, true, 1, m.run(90))
	m.usable = false
	m.want(t, false, 1, m.run(1)) // at once, inside the hold time
	m.usable = true
	m.want(t, false, 0, m.run(298)) // back to UDP only after the hold
	m.want(t, true, 1, m.run(10))
}

func TestSwitchFlapping(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	n := 0
	for i := 0; i < 60; i++ { // an hour of TCP good 30 s, bad 30 s
		m.tcp = 20
		n += m.run(30)
		m.tcp = 0
		n += m.run(30)
	}
	m.want(t, true, 1, n) // moved once and stayed: TCP never had ten good minutes
	n = 0
	for i := 0; i < 60; i++ { // UDP dying every minute
		m.usable = false
		n += m.run(20)
		m.usable = true
		n += m.run(40)
	}
	if n > 2 {
		t.Fatalf("%d changes: %v", n, m.log)
	}
}

func TestSwitchNoEvidence(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	m.segs = 0
	m.want(t, false, 0, m.run(3600)) // no traffic: nothing known, no change
	m.segs, m.tcp = 100, 20
	m.want(t, true, 1, m.run(90))
	m.segs = 0
	m.want(t, true, 0, m.run(3600)) // silence is not health
	m.segs, m.tcp = 2, 0
	m.want(t, true, 0, m.run(1200)) // 120 segments a minute: still too few
}

func TestSwitchUDPMustBeBetter(t *testing.T) {
	m := newSim(t, "auto", AutoConf{})
	m.tcp, m.udp = 10, 8
	m.want(t, false, 0, m.run(900))
	m.udp = 1
	m.want(t, true, 1, m.run(90))
	m.tcp, m.udp = 3, 30 // now UDP is the worse one, TCP above "healthy"
	m.want(t, false, 1, m.run(400))
}

func TestSwitchLimits(t *testing.T) {
	m := newSim(t, "auto", AutoConf{LossPct: 15, WindowS: 20, BackS: 30, HoldS: 40})
	m.tcp = 12
	m.want(t, false, 0, m.run(300))
	m.tcp = 20
	m.want(t, true, 1, m.run(25))
	m.tcp = 0
	m.want(t, true, 0, m.run(39))
	m.want(t, false, 1, m.run(20))
	for _, c := range []AutoConf{{LossPct: 0.1}, {BackLossPct: 6}, {Better: 1}, {WindowS: 5}, {HoldS: -1}, {BackS: 1e6}} {
		if _, err := c.Norm(); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestSwitchFixed(t *testing.T) {
	m := newSim(t, "udp", AutoConf{})
	m.want(t, true, 1, m.run(5))
	m.usable = false
	m.want(t, false, 1, m.run(1))
	m.usable = true
	m.want(t, false, 0, m.run(29))
	m.want(t, true, 1, m.run(5))
	m.s.DialFailed(m.now, false)
	m.want(t, false, 1, m.run(5))
	m.via = "tcp"
	m.want(t, false, 0, m.run(600))
	m.via = "udp"
	m.want(t, true, 1, m.run(40))
	m.via = "tcp"
	m.want(t, false, 1, m.run(1))
}

// A dial that failed because the carrier was dying costs nothing beyond the
// death itself, whether the carrier knew it yet (silent) or only later.
func TestSwitchDialFailedAtDeath(t *testing.T) {
	for _, silent := range []bool{false, true} {
		m := newSim(t, "udp", AutoConf{})
		m.want(t, true, 1, m.run(5))
		m.s.DialFailed(m.now, silent)
		m.want(t, false, 1, m.run(1)) // TCP at once
		m.run(2)                      // the carrier still says up
		m.usable = false
		m.want(t, false, 0, m.run(10))
		m.usable = true
		m.want(t, false, 0, m.run(29))
		m.want(t, true, 1, m.run(3)) // was 60 s of penalty and 30 more
	}
	// a cut too short for the carrier to notice
	m := newSim(t, "udp", AutoConf{})
	m.run(5)
	m.s.DialFailed(m.now, true)
	m.want(t, false, 1, m.run(1))
	m.want(t, true, 1, m.run(35))
	// hs2 itself not there, the carrier fine: the minute stays
	m = newSim(t, "udp", AutoConf{})
	m.run(5)
	m.s.DialFailed(m.now, false)
	m.want(t, false, 1, m.run(60))
	m.want(t, true, 1, m.run(40))
	// a silent failure does not shorten a running minute
	m.s.DialFailed(m.now, false)
	m.s.DialFailed(m.now, true)
	m.want(t, false, 1, m.run(60))
}

func TestStatusSilent(t *testing.T) {
	now := time.Unix(1e9, 0)
	for _, c := range []struct {
		s    *Status
		want bool
	}{{nil, true}, {&Status{UpdatedMs: now.UnixMilli(), LastRxMs: -1}, true}, {&Status{UpdatedMs: now.UnixMilli() - 900, LastRxMs: 400}, false},
		{&Status{UpdatedMs: now.UnixMilli() - 900, LastRxMs: 1800}, true}} {
		if got := c.s.Silent(now); got != c.want {
			t.Errorf("%+v: %v", c.s, got)
		}
	}
}
