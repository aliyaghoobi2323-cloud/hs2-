package engine

import (
	"context"
	"errors"
	"testing"
)

// rc15p14: the probe's link rule (l559_probe.go). A probe conn and every sub
// of it goes only to a link whose own peer announced capExtL559Probe; a ZDU
// window with an old exit (no bit) never gets one.

func l559Link(inst zduInst, bit bool) *mcLink {
	l := zduLink(inst)
	if bit {
		pi := *l.mtr.peerInfo.Load()
		pi.Ext |= capExtL559Probe
		l.mtr.peerInfo.Store(&pi)
	}
	return l
}

// setL559Probe turns the prober on (edges on l559Port are probes) with one
// live probe, as l559Start does.
func setL559Probe(t *testing.T) {
	a := l559Active.Load()
	l559Active.Store(true)
	l559Live.Add(1)
	t.Cleanup(func() {
		l559Active.Store(a)
		l559Live.Add(-1)
	})
}

func l559Streams(ls []*mcLink, bit bool) int {
	n := 0
	for _, l := range ls {
		if linkL559(l) == bit {
			n += len(l.streams())
		}
	}
	return n
}

func TestL559LinkRuleAvoided(t *testing.T) {
	with, without := l559Link(zduInst{}, true), l559Link(zduInst{}, false)
	mk := []any{l559OnlyMark{}}
	if avoided(with, mk) {
		t.Fatal("a link with the bit avoided")
	}
	if l559Live.Load() == 0 && avoided(without, mk) {
		t.Fatal("no live probe: the mark must not act")
	}
	setL559Probe(t)
	if !avoided(without, mk) || avoided(without, nil) {
		t.Fatal("the mark: a link without the bit must be avoided, only with the mark")
	}
	r0 := l559Stat.rej.Load()
	rel := 0
	if l559PickOK(without, func() { rel++ }, mk) || rel != 1 || l559Stat.rej.Load() != r0+1 {
		t.Fatal("last check: a link without the bit must be refused, released and counted")
	}
	if !l559PickOK(with, nil, mk) || !l559PickOK(without, nil, nil) || !zduPickOK(with, nil, mk) || zduPickOK(without, func() {}, mk) {
		t.Fatal("last check wrong")
	}
	// only a probe edge gets the mark
	m := mcManager(with)
	if l559Marked((&mconnEdge{lm: m, port: 443}).zduAvoid(nil)) {
		t.Fatal("a user conn got the probe mark")
	}
	e := &mconnEdge{lm: m, port: l559Port}
	av := e.zduAvoid(nil)
	if !l559Marked(av) || len(e.zduAvoid(av)) != len(av) {
		t.Fatal("probe edge: one mark")
	}
	l559Active.Store(false) // 65535 is a user port: the prober is off
	if l559Marked(e.zduAvoid(nil)) {
		t.Fatal("prober off: a conn on port 65535 got the mark")
	}
	l559Active.Store(true)
}

// Pool without ZDU: links with and without the bit (the pool's answer has
// it). Every probe sub (first, joins light and bulk, stripes, lite or not,
// both b312 paths) lands on a link with the bit; a user conn uses both. With
// no link with the bit left the probe's open fails, never crosses.
func TestL559LinkRuleMixedPool(t *testing.T) {
	setL559Probe(t)
	r0 := l559Stat.rej.Load()
	for _, lite := range []bool{false, true} {
		for _, nolock := range []bool{true, false} {
			setLite(t, lite)
			setOpenNoLock(t, nolock)
			var ls []*mcLink
			for i := 0; i < 4; i++ {
				ls = append(ls, l559Link(zduInst{}, false))
			}
			ls = append(ls, l559Link(zduInst{}, true))
			m := mcManager(ls...)
			for _, ml := range m.links {
				if linkL559(ml.link) {
					ml.users.Store(9) // every picker prefers the links without the bit
				}
			}
			var es []*mconnEdge
			for i := 0; i < 6; i++ {
				e := &mconnEdge{ctx: context.Background(), lm: m, port: l559Port, id: uint64(500 + i)}
				if _, _, err := e.open(planeLight, nil); err != nil {
					t.Fatalf("lite=%v nolock=%v first: %v", lite, nolock, err)
				}
				for r := 0; r < 3; r++ {
					for _, p := range []mPlane{planeLight, planeBulk} {
						if _, l, err := e.open(p, nil); err != nil || !linkL559(l.(Link)) {
							t.Fatalf("lite=%v nolock=%v join on a link without the bit (%v)", lite, nolock, err)
						}
					}
				}
				e.open(planeStripe, nil) // a stripe may find nothing; it must not cross
				es = append(es, e)
			}
			if n := l559Streams(ls, false); n != 0 {
				t.Fatalf("lite=%v nolock=%v: %d probe streams on links without the bit", lite, nolock, n)
			}
			u := &mconnEdge{ctx: context.Background(), lm: m, port: 443, id: 900}
			for i := 0; i < 4; i++ {
				u.open(planeLight, nil)
			}
			if l559Streams(ls, false) == 0 {
				t.Fatalf("lite=%v nolock=%v: a user conn kept off the links without the bit", lite, nolock)
			}
			u.end()
			// the links with the bit go away: the probe's join fails, never crosses
			m.mu.Lock()
			kept := m.links[:0]
			for _, ml := range m.links {
				if !linkL559(ml.link) {
					kept = append(kept, ml)
				}
			}
			m.links = kept
			m.b327Bump()
			m.mu.Unlock()
			before := l559Streams(ls, false)
			if _, _, err := es[0].open(planeLight, nil); !errors.Is(err, errMConnNoLink) {
				t.Fatalf("lite=%v nolock=%v: join with no bit link: %v, want errMConnNoLink", lite, nolock, err)
			}
			e := &mconnEdge{ctx: context.Background(), lm: m, port: l559Port, id: 990}
			if _, _, err := e.open(planeLight, nil); err == nil {
				t.Fatalf("lite=%v nolock=%v: a new probe opened with no bit link", lite, nolock)
			}
			if n := l559Streams(ls, false); n != before {
				t.Fatalf("lite=%v nolock=%v: probe crossed to a link without the bit", lite, nolock)
			}
			if m.l559HasLink() {
				t.Fatal("l559HasLink with no bit link")
			}
			e.end()
			for _, e := range es {
				e.end()
			}
		}
	}
	if d := l559Stat.rej.Load() - r0; d != 0 {
		t.Logf("last-check refusals %d (a picker missed the mark; refused, never opened)", d)
	}
}

// ZDU window: the old exit (no bit) and the new one (bit). Mix phase or not,
// a probe goes to the new exit; a rollback window (the newest exit is the old
// binary without the bit) has no eligible link: the round is skipped.
func TestL559LinkRuleZDU(t *testing.T) {
	setLite(t, true)
	setZDU(t, true)
	setL559Probe(t)
	var ls []*mcLink
	for i := 0; i < 4; i++ {
		ls = append(ls, l559Link(zduInstOld, false))
	}
	m := mcManager(ls...)
	for _, l := range ls {
		m.zduNoteInfo(l.mtr.peerInfo.Load())
	}
	if m.l559HasLink() {
		t.Fatal("old exit only: l559HasLink")
	}
	nw := []*mcLink{l559Link(zduInstNew, true), l559Link(zduInstNew, true)}
	zduAddLinks(m, nw...)
	if !m.l559HasLink() {
		t.Fatal("new exit with the bit: no l559HasLink")
	}
	for i := 0; i < 12; i++ {
		e := &mconnEdge{ctx: context.Background(), lm: m, port: l559Port, id: uint64(700 + i)}
		if _, l, err := e.open(planeLight, nil); err != nil || !linkL559(l.(Link)) {
			t.Fatalf("probe first sub: %v", err)
		}
		if _, l, err := e.open(planeLight, nil); err != nil || !linkL559(l.(Link)) {
			t.Fatalf("probe hedge/join: %v", err)
		}
		e.end()
	}
	if n := l559Streams(ls, false); n != 0 {
		t.Fatalf("%d probe streams reached the old exit", n)
	}
	// rollback: the newest instance announces no bit
	m2 := mcManager(l559Link(zduInstOld, true), l559Link(zduInstNew, false))
	for _, ml := range m2.links {
		m2.zduNoteInfo(linkMeterOf(ml.link).peerInfo.Load())
	}
	if m2.l559HasLink() {
		t.Fatal("rollback window: the newest exit has no bit, the probe must skip")
	}
}

func TestL559ExitProbeCount(t *testing.T) {
	a := l559Responder()
	if a == "" {
		t.Skip("no responder")
	}
	if !l559ExitProbe(l559Port, a) || l559ExitProbe(443, a) || l559ExitProbe(l559Port, "127.0.0.1:1") {
		t.Fatal("l559ExitProbe")
	}
}
