package tou

import (
	"math"
	mrand "math/rand/v2"
	"testing"
	"time"
)

// burstPath is a path of pps packets a second as the decision sees it: a pong
// for every ping, with the loss at(t) and the round trip rtt(t).
type burstPath struct {
	c     *fecCtl
	rnd   *mrand.Rand
	now   time.Time
	t     time.Duration
	pps   float64
	top   uint64
	raw   uint64
	got   uint64
	ping  time.Duration
	at    func(time.Duration) float64
	rtt   func(time.Duration) time.Duration
	lossy float64 // packets sent while the loss was 2 % or more
	cover float64 // of them, with repair set for it
	least float64 // ... or at least ready
	calm  float64 // all others
	extra float64 // of them, with repair as for a loss
}

func newBurstPath(seed uint64, pps float64, at func(time.Duration) float64) *burstPath {
	p := &burstPath{c: &fecCtl{}, rnd: mrand.New(mrand.NewPCG(seed, 89)), now: time.Now(), pps: pps, at: at,
		rtt: func(time.Duration) time.Duration { return 80 * time.Millisecond }}
	p.c.meet(p.now)
	return p
}

// lost of n at p, by chance.
func (p *burstPath) lost(n int, q float64) (k int) {
	if q <= 0 {
		return 0
	}
	for i := 0; ; k++ { // the gaps are geometric
		i += 1 + int(math.Log(1-p.rnd.Float64())/math.Log(1-q))
		if i > n {
			return
		}
	}
}

func (p *burstPath) run(d time.Duration) {
	const step = 45 * time.Millisecond
	for end := p.t + d; p.t < end; p.t += step {
		n, q := int(p.pps*step.Seconds()+p.rnd.Float64()), p.at(p.t)
		p.top += uint64(n)
		p.raw += uint64(n - p.lost(n, q))
		switch r := p.c.rate(); {
		case q >= 0.02:
			p.lossy += float64(n)
			if r >= fecOnAt {
				p.cover += float64(n)
			}
			if r > 0 {
				p.least += float64(n)
			}
		default:
			p.calm += float64(n)
			if r >= fecOnAt {
				p.extra += float64(n)
			}
		}
		now := p.now.Add(p.t)
		if p.t >= p.ping || p.c.look(now) {
			if p.t >= p.ping {
				p.ping = p.t + 300*time.Millisecond + time.Duration(p.rnd.IntN(300))*time.Millisecond
			}
			if p.top++; p.rnd.Float64() >= q { // the peer's ping comes; its answer is not lost here
				p.raw++
				got := p.raw
				if p.c.rate() > 0 || p.got > 0 { // it brings back all but a few
					p.got = p.top - (p.top-p.raw)/20
					got = p.got
				}
				p.c.heard(now.Add(p.rtt(p.t)), p.rtt(p.t), p.top, p.raw, got)
			}
		}
	}
}

// bursts as seen in production: every one to four minutes, 5 to 20 s, 3 to 11 %.
func bursts(seed uint64, for_ time.Duration, gapLo, gapHi int) (func(time.Duration) float64, int) {
	rnd := mrand.New(mrand.NewPCG(seed, 1))
	type one struct {
		a, b time.Duration
		p    float64
	}
	var all []one
	for t := time.Duration(0); ; {
		t += time.Duration(gapLo+rnd.IntN(gapHi-gapLo+1)) * time.Second
		e := t + time.Duration(5+rnd.IntN(16))*time.Second
		if e > for_ {
			break
		}
		all = append(all, one{t, e, 0.03 + 0.08*rnd.Float64()})
		t = e
	}
	return func(t time.Duration) float64 {
		for _, x := range all {
			if t >= x.a && t < x.b {
				return x.p
			}
		}
		return 0
	}, len(all)
}

func TestBurstCover(t *testing.T) {
	defer func(v bool) { fecBurstOn = v }(fecBurstOn)
	for _, pps := range []float64{300, 1000, 5000} {
		for _, on := range []bool{false, true} {
			fecBurstOn = on
			var p0 burstPath
			for seed := range uint64(5) {
				at, _ := bursts(seed, time.Hour, 60, 240)
				p := newBurstPath(seed, pps, at)
				p.run(time.Hour)
				p0.lossy, p0.cover, p0.least, p0.calm, p0.extra = p0.lossy+p.lossy, p0.cover+p.cover, p0.least+p.least, p0.calm+p.calm, p0.extra+p.extra
				p.at = func(time.Duration) float64 { return 0 }
				if p.run(12 * time.Second); on && p.c.rate() != fecReady {
					t.Errorf("%v pps, seed %d: %v at the end", pps, seed, p.c.rate())
				}
				if on && seed == 0 { // quiet again: off a quarter of an hour later
					p.at = func(time.Duration) float64 { return 0.002 }
					if p.run(fecReadyFor + time.Minute); p.c.rate() != 0 {
						t.Error("still ready", p.c.rate())
					}
				}
			}
			cover := p0.cover / p0.lossy
			t.Logf("%v pps, bursts %v: of the lossy packets %.0f%% with full repair, %.0f%% with some; of the others %.1f%% with full repair", pps, on, 100*cover, 100*p0.least/p0.lossy, 100*p0.extra/p0.calm)
			if on && (cover < 0.85 || p0.least/p0.lossy < 0.97 || p0.extra/p0.calm > 0.12) {
				t.Error("not good enough")
			}
		}
	}
}

// Scattered single losses never turn it on, whatever the rate.
func TestBurstSound(t *testing.T) {
	defer func(v bool) { fecBurstOn = v }(fecBurstOn)
	for _, loss := range []float64{0.001, 0.003, 0.005} {
		for _, pps := range []float64{20, 100, 400, 2000} {
			turns, before, hours := uint64(0), uint64(0), 0
			for seed := range uint64(6) {
				fecBurstOn = false
				q := newBurstPath(seed, pps, func(time.Duration) float64 { return loss })
				q.run(4 * time.Hour)
				before += q.c.Turns
				fecBurstOn = true
				p := newBurstPath(seed, pps, func(time.Duration) float64 { return loss })
				p.run(4 * time.Hour)
				hours += 4
				turns += p.c.Turns
				if p.c.burst.ready(p.now.Add(p.t)) {
					t.Errorf("%v at %v pps: ready", loss, pps)
				}
			}
			if t.Logf("%v at %v pps: on %d times in %d h, %d without bursts", loss, pps, turns, hours, before); turns > before+3 {
				t.Error("too often")
			}
		}
	}
}

// The same bursts from a full queue (the round trip grows) are no bursts, and
// a ready path stops being ready while a queue stands.
func TestBurstQueue(t *testing.T) {
	at, _ := bursts(1, 30*time.Minute, 60, 240)
	p := newBurstPath(1, 2000, at)
	p.rtt = func(t time.Duration) time.Duration {
		if at(t) > 0 {
			return 130 * time.Millisecond
		}
		return 80 * time.Millisecond
	}
	if p.run(30 * time.Minute); p.c.burst.N != 0 || p.c.rate() != 0 {
		t.Error("a queue's loss taken for bursts:", p.c.burst.N)
	}
	p = newBurstPath(1, 2000, at)
	for p.run(time.Minute); p.c.rate() != fecReady; p.run(time.Second) {
		if p.t > 30*time.Minute {
			t.Fatal("never ready")
		}
	}
	p.at, p.rtt = func(time.Duration) float64 { return 0 }, func(time.Duration) time.Duration { return 130 * time.Millisecond }
	if p.run(5 * time.Second); p.c.rate() != 0 {
		t.Error("ready in front of a queue")
	}
	p.rtt = func(time.Duration) time.Duration { return 80 * time.Millisecond }
	if p.run(5 * time.Second); p.c.rate() != fecReady {
		t.Error("not ready again")
	}
	// a new session of the same peer starts ready
	p.c.reset()
	if p.c.rate() != 0 {
		t.Error("before the peer said anything")
	}
	if p.c.meet(p.now.Add(p.t)); p.c.rate() != fecReady {
		t.Error("forgotten with the session")
	}
}

// Found useless: neither ready nor turned on by a burst until that is over.
func TestBurstUseless(t *testing.T) {
	c := &fecCtl{}
	now := time.Now()
	c.meet(now)
	c.burst.till, c.sulkTo = now.Add(time.Hour), now.Add(time.Minute)
	for k := range uint64(20) {
		now = now.Add(400 * time.Millisecond)
		if c.heard(now, 80*time.Millisecond, 1000*k, 900*k, 900*k); c.rate() != 0 {
			t.Fatal("on")
		}
	}
}

// What ready costs: under a tenth of the bytes of a mix like production's.
func TestBurstReadyCost(t *testing.T) {
	for _, pps := range []int{200, 1000, 5000} {
		i, _, tx, now := fecPair(t, fecReady)
		rnd := mrand.New(mrand.NewPCG(3, 4))
		data, extra, par := 0, 0, 0
		for range 60 * pps {
			size := []int{52, 120, 600, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU}[rnd.IntN(10)]
			now = now.Add(time.Second / time.Duration(pps))
			ms := fecSend(tx, ipSum(tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, size)), now)
			data += len(ms[0])
			for _, m := range ms[1:] {
				extra += len(m)
				par++
			}
		}
		x := float64(extra) / float64(data)
		t.Logf("%d pps: %.1f%% more bytes, %d packets", pps, 100*x, par)
		if extra > data/10+60*fecReadyFloor+fecBurst {
			t.Error("over its budget")
		}
	}
}
