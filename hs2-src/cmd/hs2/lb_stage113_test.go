package main

import (
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// rawtcp leaves Iran's list while it loses clearly more than another open way or
// the path's TCP is bad, comes back after a wait that grows, and only then.
func TestRawRest(t *testing.T) {
	p := engine.TouPair{K: "10.0.0.1", I: "10.1.0.1", KIn: "10.9.0.1", IIn: "10.9.0.2", Proto: "gre"}
	now := time.Unix(1e9, 0)
	var s *tou.Status
	m := &touMgr{edge: true, logf: t.Logf}
	m.st.Pairs = []engine.TouPair{p}
	at := func(d time.Duration, used string, rawLoss, ownLoss float64, lost uint64, ownOpen bool) bool {
		now = now.Add(d)
		if s == nil {
			s = &tou.Status{CanSplit: true}
		}
		s.SentN, s.SentBad = s.SentN+uint64(d.Seconds())*100, s.SentBad+lost
		s.Ways = []tou.WayStatus{{From: p.I, Open: ownOpen, Loss: ownLoss}, {From: "10.1.0.7", Open: true}, {From: "rawtcp", Open: true, Loss: rawLoss}}
		for i := range s.Ways {
			s.Ways[i].Used = s.Ways[i].From == used
		}
		m.stat = map[string]*tou.Status{pairKey(p): s}
		return m.rawRests(now)
	}
	sec := time.Second
	tun := touTun(p)
	for range 60 {
		if at(sec, "rawtcp", 2, 0, 0, true) {
			t.Fatal("a clean rawtcp was taken away")
		}
	}
	n := 0 // 3 % of the data lost
	for !at(sec, "rawtcp", 2, 0, 3, true) {
		if n++; n > 15 {
			t.Fatal("3 % lost and it stays")
		}
	}
	if !m.rawResting()[tun] {
		t.Fatal("not resting")
	}
	for i := 0; i < 119; i++ {
		if at(sec, p.I, 0, 0, 0, true) {
			t.Fatal("back too soon", i)
		}
	}
	if !at(2*sec, p.I, 0, 0, 0, true) || m.rawResting()[tun] {
		t.Fatal("never back")
	}
	if !at(sec, "rawtcp", 40, 0, 0, true) { // its pings are enough
		t.Fatal("40 % of its pings")
	}
	if d := m.raw[tun].till.Sub(now); d != 2*rawRest {
		t.Fatal("the second rest is", d)
	}
	now = now.Add(time.Hour)
	at(sec, p.I, 0, 0, 0, true)
	for range 30 { // nothing better: stay
		if at(sec, "rawtcp", 5, 0, 5, false) {
			t.Fatal("5 % with the pair's own way shut: the move costs more")
		}
	}
	m.tcpUpBad = map[string]bool{pathKey(p): true}
	for range 61 { // a clean way, for long enough
		at(sec, p.I, 0, 0, 0, true)
	}
	if !m.rawResting()[tun] && !at(sec, p.I, 0, 0, 0, true) {
		t.Fatal("TCP is bad and rawtcp stays on the list")
	}
	now = now.Add(time.Hour)
	if at(sec, p.I, 0, 0, 0, true) {
		t.Fatal("back while TCP is bad")
	}
	m.tcpUpBad = nil
	if !at(sec, p.I, 0, 0, 0, true) {
		t.Fatal("not back once TCP is well")
	}
}

// An unused carrier that opened lately is fed, one in use or open for long is not.
func TestYoungDue(t *testing.T) {
	now := time.Unix(1e9, 0)
	c, _ := tou.AutoConf{}.Norm()
	r := &touRun{}
	r.sw.GRE, r.sw.Score = true, true
	n := 0
	for i := range 300 {
		r.sw.Tick(now.Add(time.Duration(i)*time.Second), "tcp", c, true, 0)
		if r.youngDue(now.Add(time.Duration(i)*time.Second), true) {
			n++
			r.young = false
		}
	}
	if n < 14 || n > 32 {
		t.Fatal(n, "probes")
	}
	r = &touRun{}
	r.sw.Tick(now, "udp", c, true, 0)
	r.sw.Take(now, "test")
	if r.youngDue(now.Add(10*time.Second), true) {
		t.Fatal("fed while in use")
	}
}

// The path's TCP is bad: rawtcp is kept, or put back, when it is the only way
// that carries Iran's packets well, and that does not go back and forth.
func TestRawRestOnlyWay(t *testing.T) {
	p := engine.TouPair{K: "10.0.0.1", I: "10.1.0.1", KIn: "10.9.0.1", IIn: "10.9.0.2", Proto: "gre"}
	for _, c := range []struct {
		name     string
		gre      func(i int) (open bool, loss float64) // GRE from another address
		min, max int                                   // changes of the list in an hour
		rests    bool                                  // at the end
	}{
		{"only the relays are open", func(int) (bool, float64) { return false, 0 }, 0, 0, false},
		{"the other way loses 10 %, its pings now and then none", func(i int) (bool, float64) {
			if i%40 < 15 {
				return true, 3
			}
			return true, 10
		}, 0, 0, false},
		{"clean", func(int) (bool, float64) { return true, 0 }, 1, 1, true},
		{"clean, then shut", func(i int) (bool, float64) { return i < 600, 0 }, 2, 2, false},
		{"clean, then 20 % lost", func(i int) (bool, float64) {
			if i < 600 {
				return true, 0
			}
			return true, 20
		}, 2, 2, false},
		{"clean for 40 s at a time", func(i int) (bool, float64) { return i%60 < 40, 0 }, 0, 0, false},
		{"clean and shut by turns", func(i int) (bool, float64) { return i%200 < 150, 0 }, 2, 14, false},
	} {
		now, n := time.Unix(1e9, 0), 0
		m := &touMgr{edge: true, logf: func(string, ...any) {}, tcpUpBad: map[string]bool{pathKey(p): true}}
		m.st.Pairs = []engine.TouPair{p}
		for i := range 3600 {
			open, loss := c.gre(i)
			s := &tou.Status{CanSplit: true, SentN: uint64(i) * 100}
			s.Ways = []tou.WayStatus{{From: p.I}, {From: "10.1.0.7", Open: open, Loss: loss}, {From: "tcp0", Open: true}, {From: "tcp1", Open: true}}
			if !m.rawResting()[touTun(p)] {
				s.Ways = append(s.Ways, tou.WayStatus{From: "rawtcp", Open: true, Used: true})
			}
			m.stat = map[string]*tou.Status{pairKey(p): s}
			if m.rawRests(now.Add(time.Duration(i) * time.Second)) {
				n++
			}
		}
		if got := m.rawResting()[touTun(p)]; n < c.min || n > c.max || got != c.rests && c.max < 3 {
			t.Errorf("%s: the list changed %d times, rests at the end: %v", c.name, n, got)
		}
	}
}
