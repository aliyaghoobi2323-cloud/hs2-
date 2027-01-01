package tou

import (
	"math"
	"os"
	"time"
)

// Loss in bursts (HS2_TOU_FEC_BURST, default on, 0: as before stage 89).
//
// Every pong is looked at over the last second and the last three. A burst
// begins when more is lost than a path that always loses fecSound would by
// chance (fecOdd), seen by two pongs, while no ping of that time was
// fecQueued late: a full queue's loss is left to the readings of fec.go. One
// pong with such loss makes the next pings come faster, so a second is known
// soon.
//
// Two bursts within fecReadyFor make the path ready: until fecReadyFor after
// the last one repair does not go off between them but to fecReady, which is
// one parity packet a group and light packets twice. There fewer lost packets
// raise it, at once to what the last burst needed, and it is back at fecReady
// fecCalm after the loss ended. Ready is suspended while a queue stands or
// while repair was found useless.
var fecBurstOn = os.Getenv("HS2_TOU_FEC_BURST") != "0"

const (
	fecReady      = 0.01 // the loss ready is set for: 20+1
	fecReadyShare = 0.08
	fecReadyFloor = 8_000.0 // bytes/s
	fecReadyHold  = 12 * time.Millisecond
	fecReadyPing  = 150 * time.Millisecond
	fecReadyFor   = 15 * time.Minute

	fecSound   = 0.005
	fecSure    = 0.02 // a burst loses at least this
	fecCalm    = 5 * time.Second
	fecCalmN   = 150 // of fewer packets any lost one is no calm
	fecQuick   = time.Second
	fecQuicker = 3 * time.Second
)

// fecOdd: so many lost of n do not come by chance at fecSound (about once in
// days, with two looks a second).
func fecOdd(n float64) float64 {
	m := fecSound * n
	return max(m+5*math.Sqrt(m)+4, fecSure*n)
}

type fecPong struct {
	at        time.Time
	rtt       time.Duration
	top, lost uint64 // since the session began
}

// fecBursts is under the mutex of its fecCtl.
type fecBursts struct {
	seen  []fecPong // of the last fecQuicker, oldest first
	queue bool      // the last reading was of a standing queue
	hot   time.Time // ping faster until
	ping  time.Time // the last one for this

	in    bool // a burst
	lossy time.Time
	last  time.Time // burst began
	till  time.Time // ready
	was   float64   // the loss of the last burst
	peak  float64
	N     uint64
}

func (b *fecBursts) ready(now time.Time) bool { return now.Before(b.till) }

// reset: a new session. What is known of the path stays.
func (b *fecBursts) reset() { b.seen, b.queue, b.in, b.hot = nil, false, false, time.Time{} }

func (b *fecBursts) look(now time.Time, ready bool) bool {
	if !now.Before(b.hot) && !(ready && now.Sub(b.ping) >= fecReadyPing) {
		return false
	}
	b.ping = now
	return true
}

func (b *fecBursts) begins(now time.Time) {
	b.lossy = now
	if b.in || !fecBurstOn {
		return
	}
	if b.in, b.peak = true, 0; b.N > 0 && now.Sub(b.last) < fecReadyFor {
		b.till = now.Add(fecReadyFor)
	}
	b.last = now
	b.N++
}

// over is what was lost of how many since the oldest pong within d, how many
// pongs noticed some, and whether a ping was late.
func (b *fecBursts) over(d time.Duration, late time.Duration) (n, lost float64, by int, queued bool) {
	k := len(b.seen) - 1
	z := b.seen[k]
	queued = z.rtt > late
	for k > 0 && (k == len(b.seen)-1 || z.at.Sub(b.seen[k-1].at) <= d) {
		if b.seen[k].lost > b.seen[k-1].lost {
			by++
		}
		k--
		queued = queued || b.seen[k].rtt > late
	}
	a := b.seen[k]
	return float64(z.top - a.top), float64(z.lost - min(z.lost, a.lost)), by, queued
}

// quick looks at one pong; under mu.
func (c *fecCtl) quick(now time.Time, rtt time.Duration, top, raw uint64) {
	b := &c.burst
	x := fecPong{now, rtt, top, top - min(top, raw+c.awayAll+c.out)}
	if k := len(b.seen); k > 0 && top < b.seen[k-1].top {
		return // overtaken
	}
	b.seen = append(b.seen, x)
	for len(b.seen) > 2 && now.Sub(b.seen[0].at) > fecQuicker {
		b.seen = b.seen[1:]
	}
	if len(b.seen) < 2 {
		return
	}
	late := c.base + fecQueued
	n1, lost1, _, q0 := b.over(0, late)
	n, lost, by, queued := b.over(fecQuick, late)
	n3, lost3, by3, queued3 := b.over(fecQuicker, late)
	if lost3 >= 3 && lost3 >= 0.01*n3 || n3 < fecCalmN && lost3 > 0 {
		b.lossy = now
	}
	calm := now.Sub(b.lossy) >= fecCalm
	if calm && b.in {
		b.in, b.was = false, b.peak
	}
	if b.in {
		b.peak = max(b.peak, c.p)
	}
	if now.Before(c.sulkTo) {
		return
	}
	if lost1 >= 4 && lost1 >= fecSure*n1 && !q0 && !c.up {
		b.hot = now.Add(fecQuick)
	}
	p, odd := lost/max(n, 1), !queued && by >= 2 && lost >= fecOdd(n)
	if !odd && !queued3 && by3 >= 2 && lost3 >= fecOdd(n3) {
		p, odd = lost3/n3, true
	}
	switch {
	case odd:
		b.begins(now)
		if c.p = max(c.p, p); !c.up {
			c.p = max(c.p, b.was)
			c.turnOn()
		}
	case c.up:
		if calm && b.ready(now) {
			c.up, c.high, c.kept = false, 0, 0
		}
	case b.ready(now) && !queued && lost >= 3 && p >= fecSure:
		b.lossy = now
		c.p = max(p, b.was)
		c.turnOn()
	}
}
