package tou

import (
	"net/netip"
	"testing"
	"time"
)

// deliver passes a datagram and all answers to it between two links until
// none is left; each side has its own clock.
func deliver(m []byte, from, to *link, nowFrom, nowTo time.Time) {
	for n := 0; m != nil && n < 10; n++ {
		_, m = to.handle(clone(m), from.p.local, nowTo)
		from, to, nowFrom, nowTo = to, from, nowTo, nowFrom
	}
}

// One side's clock stands still for a while (a paused virtual machine): the
// session must come back by itself, whichever side it was.
func TestClockStall(t *testing.T) {
	for _, who := range []string{"initiator", "responder"} {
		i, r := pair(t, false)
		paused, other := i, r
		if who == "responder" {
			paused, other = r, i
		}
		t0 := time.Now()
		run := func(from, to, lag time.Duration) (got uint64) {
			c := other.c.InnerRefuse.Load() + other.h.pongs
			for at := from; at < to; at += 500 * time.Millisecond {
				a, b := t0.Add(at-lag), t0.Add(at)
				deliver(paused.ping(false, a), paused, other, a, b)
				deliver(other.ping(false, b), other, paused, b, a)
			}
			return other.c.InnerRefuse.Load() + other.h.pongs - c
		}
		if run(0, 5*time.Second, 0) == 0 {
			t.Fatal("no pongs before the pause")
		}
		run(20*time.Second, 30*time.Second, 15*time.Second)
		if n := run(30*time.Second, 60*time.Second, 15*time.Second); n < 50 {
			t.Errorf("%s paused for 15 s: %d of 60 pings answered later", who, n)
		}
	}
}

// Packets held back and let go later do not make a live session look dead.
func TestHeldBackNoRenew(t *testing.T) {
	i, r := pair(t, false)
	t0 := time.Now()
	var held [][]byte
	for k := 0; k < 80; k++ {
		now := t0.Add(time.Duration(k) * 500 * time.Millisecond)
		held = append(held, i.ping(false, now))
		deliver(i.ping(false, now), i, r, now, now)
		if k >= 30 {
			r.handle(clone(held[k-30]), i.p.local, now)
		}
	}
	if n := r.c.Sessions.Load(); n != 1 || r.c.Stale.Load()+r.c.Replay.Load() == 0 {
		t.Fatal("sessions", n)
	}
}

// The peer started twice; a hello of the middle start is held back and let go
// once the last one runs. The live peer must get through again.
func TestHeldMiddleSession(t *testing.T) {
	ic, rc := testConf(t, false, true, nil), testConf(t, false, false, nil)
	now := time.Now()
	r := mustLink(t, rc, testKey)
	i1, i2, i3 := mustLink(t, ic, testKey), mustLink(t, ic, testKey), mustLink(t, ic, testKey)
	connect(t, i1, r, now)
	_, ans := r.handle(i2.hello(0, now), ic.local, now)
	_, held := i2.handle(ans, rc.local, now) // echoes r, never delivered
	connect(t, i3, r, now)
	r.handle(clone(held), ic.local, now)
	for k := 1; k <= 20; k++ {
		at := now.Add(time.Duration(k) * 500 * time.Millisecond)
		deliver(i3.hello(i3.cur.Load().peer, at), i3, r, at, at)
	}
	at := now.Add(11 * time.Second)
	c := i3.h.pongs
	deliver(i3.ping(false, at), i3, r, at, at)
	if i3.h.pongs == c {
		t.Fatal("the live peer is shut out")
	}
}

// A copy of a genuine packet that comes first from another port does not take
// the traffic there.
func TestPortCopy(t *testing.T) {
	i, r := pair(t, false)
	now := time.Now()
	r.handle(i.ping(false, now), netip.AddrPortFrom(i.p.local.Addr(), 9999), now)
	if *r.dst.Load() != i.p.local {
		t.Fatal("sends to", r.dst.Load())
	}
}
