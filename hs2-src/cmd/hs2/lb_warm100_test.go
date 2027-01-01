package main

import (
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// Plain links beside a healthy carrier that last a few seconds each are not
// dialed again and again; one that stands is not touched and ends the rests.
func TestWarmRest(t *testing.T) {
	defer func(o bool) { warmRestOn = o }(warmRestOn)
	dials := func(on bool) int {
		warmRestOn = on
		l := newSwapLab(t, []string{k1}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000}, "udp")
		l.run(3)
		p := l.m.st.Pairs[0]
		r := l.m.run[pairKey(p)]
		n, now := 0, l.now
		live := map[any]engine.LinkCount{}
		var ends time.Time
		var cur any
		for i := 0; i < 3600; i++ {
			now = now.Add(time.Second)
			if cur != nil && !now.Before(ends) {
				delete(live, cur)
				cur = nil
			}
			l.m.mu.Lock()
			l.m.warmLook(now, live)
			rest := now.Before(r.warmRest)
			l.m.mu.Unlock()
			if cur == nil && !rest {
				n++
				x := n
				cur, ends = x, now.Add(6*time.Second)
				live[x] = engine.LinkCount{}
				l.m.warmDialed(p, x, now)
			}
		}
		return n
	}
	if n := dials(false); n < 500 {
		t.Fatal("the fault is not what this test shows:", n)
	}
	if n := dials(true); n > 12 {
		t.Fatal("dials in an hour:", n)
	}
	l := newSwapLab(t, []string{k1}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000}, "udp")
	l.run(3)
	p := l.m.st.Pairs[0]
	r := l.m.run[pairKey(p)]
	r.warmBad = 3
	l.m.warmDialed(p, "x", l.now)
	l.m.warmLook(l.now.Add(3*time.Minute), map[any]engine.LinkCount{"x": {}})
	if r.warmBad != 0 || len(r.warm) != 0 || !r.warmRest.IsZero() {
		t.Fatal("a link that stands", r.warmBad, r.warmRest)
	}
}

func TestRelayRest(t *testing.T) {
	a, b, c := engine.LBPath{Local: k1, Remote: "192.0.2.2"}, engine.LBPath{Local: k1, Remote: "192.0.2.3"}, engine.LBPath{Local: k1, Remote: "192.0.2.4", Gone: true}
	all, now, r := []engine.LBPath{a, b, c}, time.Now(), relayRest{}
	is := func(l []engine.LBPath, want ...engine.LBPath) {
		t.Helper()
		if len(l) != len(want) {
			t.Fatal(l)
		}
		for i := range l {
			if l[i].Name() != want[i].Name() {
				t.Fatal(l)
			}
		}
	}
	is(r.pick([]engine.LBPath{b}, all, now), b)
	r.ended(b.Name(), now.Add(-5*time.Second), now)
	is(r.pick([]engine.LBPath{a, b}, all, now), a)
	is(r.pick([]engine.LBPath{b}, all, now), a) // rather beside the other relay than on b
	r.ended(a.Name(), now.Add(-5*time.Second), now)
	is(r.pick([]engine.LBPath{b}, all, now), b) // every one rests: as before
	is(r.pick([]engine.LBPath{b}, all, now.Add(2*time.Minute)), b)
	r.ended(b.Name(), now.Add(-time.Hour), now)
	is(r.pick([]engine.LBPath{b}, all, now), b)
}
