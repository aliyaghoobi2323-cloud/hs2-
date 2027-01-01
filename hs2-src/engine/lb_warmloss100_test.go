package engine

import "testing"

// A plain link kept beside a carrier says nothing of the path's loss, also
// while the carrier's status is not known; once it counts again, what it had
// resent before is no reading.
func TestWarmLossAside(t *testing.T) {
	ow, os, on := LBUDPWant, LBCarrierSaid, warmLossOn
	defer func() { LBUDPWant, LBCarrierSaid, warmLossOn = ow, os, on }()
	known, said := true, true
	LBUDPWant = func(string) (bool, bool) { return said && known, known }
	LBCarrierSaid = func(string) bool { return said }
	run := func(sw bool) (during, after uint64) {
		warmLossOn, known, said = sw, true, true
		st := &lbSteerState{}
		ml := &managedLink{link: &fakeLink{alive: true}, mtr: &linkMeter{path: "a>b"}}
		o := &linkObs{tsOK: true}
		step := func() {
			o.ts.segsOut += 100
			o.ts.retrans += 30
			st.note(ml, o)
		}
		said = false // plain TCP is what the path uses: it counts
		step()
		step()
		if st.upRt["a>b"] != 30 {
			t.Fatal("not counted on plain TCP", st.upRt)
		}
		st.upRt, st.upSegs = map[string]uint64{}, map[string]uint64{}
		said = true
		for range 60 {
			step()
		}
		known = false // the status is gone for a moment
		step()
		during = st.upRt["a>b"]
		st.upRt, st.upSegs = map[string]uint64{}, map[string]uint64{}
		said = false // back on plain TCP
		step()
		step()
		return during, st.upRt["a>b"]
	}
	if d, a := run(true); d != 0 || a != 30 {
		t.Fatal(d, a)
	}
	if d, _ := run(false); d != 61*30 {
		t.Fatal("the old fault is not what this test shows:", d)
	}
}

// The path test on a plain link beside a carrier: no verdict on the path.
func TestWarmProveAside(t *testing.T) {
	defer func(o bool) { warmLossOn = o }(warmLossOn)
	for _, on := range []bool{true, false} {
		warmLossOn = on
		b, err := NewLB([]LBPath{{Local: "a", Remote: "b", Addr: "b:1", Weight: 50, Primary: true}, {Local: "a", Remote: "c", Addr: "c:1", Weight: 50}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		b.judge = newQ2Judge(lb2Floor, "l", "r", nil)
		b.SetCarrier("a>c", true)
		plain, in := &linkMeter{path: "a>c"}, &linkMeter{path: "a>c", udp: true}
		for l, m := range map[string]*linkMeter{"p": plain, "u": in} {
			b.held[l] = 1
			b.hooks[l] = lbHooks{mtr: m, stats: func() (tcpStat, bool) { return tcpStat{segsOut: 10, retrans: 6}, true }}
		}
		if v := b.p61Proven(plain, tcpStat{}); (v == p61Again) != on {
			t.Fatal(on, v)
		}
		if v := b.p61Proven(in, tcpStat{}); v != p61Lossy {
			t.Fatal("the carrier's own link:", v)
		}
	}
}
