package tou

import (
	"fmt"
	"os"
	"time"
)

// A path set to auto that has both carriers: TCP while it is well, else the
// better of UDP and GRE. Only this file knows of a second carrier; a path with
// one is decided by Switch.Tick as ever.
//
// A carrier that is merely open proves nothing (a filter may let the first
// packets of a flow through): it is taken only after it ran without a break
// and both sides counted enough packets. TCP is well only while data is seen
// to arrive over it, never because nothing is known.

const (
	deadUp     = 15 * time.Second // TCP dead, or the carrier in use: the other one needs this long without a break ...
	deadPkts   = 40               // ... and this many packets counted a side
	deadProbe  = 2                // so many probes in a row got nothing through ...
	deadFor    = 10 * time.Second // ... over this long at least: TCP is dead, not lossy
	deathsFor  = 30 * time.Minute // a death in use makes its next turn take longer, for this long
	greLead    = 2.0              // GRE costs twice the CPU: it must lose this much less than UDP, in points
	countsWait = 30 * time.Second // the counts of a new carrier come this late
	freshSegs  = 40               // TCP is well: so many segments a side arrived within two windows
	sideEven   = 1.0              // a side this little worse, in points, is no worse (oneSided)
	leftFor    = 2 * time.Hour    // a carrier left for one bad side is taken again ever later, for this long
)

// viaSide: HS2_VIA_SIDE=0: between UDP and GRE too only the weighed loss counts.
var viaSide = os.Getenv("HS2_VIA_SIDE") != "0"

// Probed notes a probe of plain TCP begun at start: ok, its data arrived.
func (s *Switch) Probed(start time.Time, ok bool) {
	if !ok {
		s.probeAt = maxTime(s.probeAt, start)
	}
	switch {
	case ok:
		s.TCPAlive()
	case s.fails == 0:
		s.fails, s.failAt = 1, start
	default:
		s.fails++
	}
}

// TCPAlive: something arrived over plain TCP.
func (s *Switch) TCPAlive() { s.fails, s.failAt, s.quietAt = 0, time.Time{}, time.Time{} }

func (s *Switch) tcpDead(now time.Time) bool {
	return s.fails >= deadProbe && now.Sub(s.failAt) >= deadFor || s.quietDead(now)
}

// tcpFresh: enough of what each side sent over TCP lately arrived.
func (s *Switch) tcpFresh(now time.Time, d time.Duration) bool {
	for i := range s.tw {
		var n float64
		for _, x := range s.tw[i].s {
			if now.Sub(x.at) <= 2*d {
				n += x.segs - x.bad
			}
		}
		if n < freshSegs {
			return false
		}
	}
	return true
}

// carried is the carrier's loss as weighed from need packets a side, -1 unknown.
func (s *Switch) carried(now time.Time, d time.Duration, need float64) float64 {
	return s.weighed(s.carriedBy(now, d, need))
}

// carriedBy is carried by side, unweighed.
func (s *Switch) carriedBy(now time.Time, d time.Duration, need float64) [2]float64 {
	p := [2]float64{-1, -1}
	for i := range p {
		if x, n := s.uw[i].Loss(now, d, need); n >= need {
			p[i] = x
		}
	}
	return p
}

// oneSided: a loses limit percent or more one way and b, no worse either way,
// at most the share better of that. Weighed by bytes a bad upload hardly shows
// (its requests and acks are few bytes), yet every user waits for it. Against
// TCP the weighed loss is right, a bad way there is bad in the carrier too; of
// two carriers the one without the bad way is simply the better one.
func oneSided(a, b [2]float64, limit, better float64) bool {
	if min(a[0], a[1], b[0], b[1]) < 0 {
		return false
	}
	x, y := max(a[0], a[1]), max(b[0], b[1])
	return x >= limit && y <= x*better && x-y > greLead && b[0] <= a[0]+sideEven && b[1] <= a[1]+sideEven
}

// Take: this carrier is in use from now on, whatever was measured.
func (s *Switch) Take(now time.Time, why string) { s.set(now, true, why) }

// Tick3 decides for the carriers u (UDP, which also holds what is known of
// TCP) and g (GRE) of one path set to auto, both with Score. It reports a change.
func Tick3(now time.Time, c AutoConf, u, g *Switch, uOK bool, uLoss float64, gOK bool, gLoss float64) bool {
	win := time.Duration(c.WindowS) * time.Second
	uOK, loss, full := u.health(now, "auto", c, uOK, uLoss)
	gOK, _, _ = g.health(now, "auto", c, gOK, gLoss)
	if viaFull {
		u.line.note(now, u, g)
	}
	dead := u.tcpDead(now)
	if dead {
		loss, full = 100, true
	}
	bursty := u.Bursty(now) || g.Bursty(now)
	if dead || bursty || !u.tcpFresh(now, win) {
		u.good = time.Time{}
	}
	ok := func(x *Switch) bool { return x == u && uOK || x == g && gOK }
	for _, x := range []*Switch{u, g} {
		if x.deaths > 0 && now.Sub(x.diedAt) > deathsFor {
			x.deaths = 0
		}
	}
	// lossOf is a carrier's loss when it may be taken, else -1.
	lossOf := func(x *Switch, urgent bool) float64 {
		up, pkts := max(win<<min(x.deaths, 3), x.backoff(win)), float64(switchMinSegs)
		if urgent {
			up, pkts = x.backoff(deadUp), deadPkts
		}
		if !ok(x) || now.Sub(x.upSince) < up {
			return -1
		}
		p := x.carriedBy(now, win, pkts)
		if f := x.fine.floorNow(now); !urgent && min(p[0], p[1]) >= 0 {
			p[0], p[1] = max(p[0], f[0]), max(p[1], f[1])
		}
		return x.weighed(p)
	}
	// soon: UDP works but has not run long enough to be judged. GRE does not
	// overtake it by the seconds it came up earlier.
	soon := func() bool {
		return uOK && u.deaths == 0 && (now.Sub(u.upSince) < win || now.Sub(u.upSince) < win+countsWait && u.carried(now, win, switchMinSegs) < 0)
	}
	// best is the carrier to take among xs, at most limit lost.
	best := func(limit float64, urgent bool, xs ...*Switch) (to *Switch, l float64) {
		for _, x := range xs {
			p := lossOf(x, urgent)
			if p < 0 || p > limit {
				continue
			}
			if x == g && to == nil && !urgent && len(xs) > 1 && (soon()) {
				continue
			}
			if to == nil || p <= l*c.Better && l-p > greLead {
				to, l = x, p
			}
		}
		return
	}
	for _, x := range []*Switch{u, g} {
		if u.On || g.On {
			x.heal.byDial, x.heal.proved = false, false // the path has another carrier now
		} else if x.dialBack(ok(x)) {
			return x.set(now, true, x.backWhy(x.word()))
		}
	}
	tcp := "TCP does not get through"
	if !dead {
		tcp = fmt.Sprintf("TCP loses %.1f%%", loss)
	}
	last := u.Since
	if g.Since.After(last) {
		last = g.Since
	}
	held := !last.IsZero() && now.Sub(last) < time.Duration(c.HoldS)*time.Second

	cur, other := u, g
	switch {
	case g.On && !u.On:
		cur, other = g, u
	case !u.On:
		if to := u.leaveShelter(now, c, loss, false, u, g); to != nil {
			return to.set(now, true, fmt.Sprintf(shelterWhy, to.word()))
		}
		if held && !dead {
			return false
		}
		if viaFull && !dead && u.line.full(now) {
			return false
		}
		var xs, ys []*Switch
		for _, x := range []*Switch{u, g} {
			if full && loss >= x.asks(c) {
				xs = append(xs, x)
			}
			if bursty && x.burstTakes(now, last, burstWait(now, u, g), win) {
				ys = append(ys, x)
			}
		}
		if to, l := best(loss*c.Better, dead, xs...); to != nil {
			return to.set(now, true, fmt.Sprintf("%s, %s %.1f%%", tcp, to.word(), l))
		}
		if to, l := best(c.LossPct, false, ys...); to != nil {
			return to.set(now, true, fmt.Sprintf("%s, %s %.1f%%", burstWhy, to.word(), l))
		}
		if dead {
			return false
		}
		to, why, yes := fineMove(now, last, nil, u, g, ok, soon(), win, time.Duration(c.HoldS)*time.Second)
		if yes {
			to.set(now, true, why)
			to.trial = true
		}
		return yes
	case g.On: // never both
		g.set(now, false, "UDP is in use")
	}
	move := func(why string, to *Switch) bool {
		cur.set(now, false, why)
		if to != nil {
			to.set(now, true, why)
		}
		u.shelter = to == nil && !ok(cur)
		return true
	}
	fine := func() bool {
		to, why, yes := fineMove(now, last, cur, u, g, ok, false, win, time.Duration(c.HoldS)*time.Second)
		if yes {
			if move(why, to); to != nil {
				to.trial = true
			}
		}
		return yes
	}
	if !ok(cur) {
		why := cur.word() + " does not get through"
		if cur.offByDial(now) {
			why = "hs2 does not answer inside " + cur.word()
		} else {
			cur.died, cur.deaths, cur.diedAt = true, cur.deaths+1, now
		}
		if loss >= 0 && loss < c.LossPct && u.tcpFresh(now, win) {
			if viaFine && (loss >= fineLow || u.fails > 0) { // the other one may be better than such a TCP
				if to, l := best(c.LossPct, true, other); to != nil && (u.fails > 0 || l <= loss-fineGain) {
					return move(fmt.Sprintf("%s, %s %.1f%%", why, to.word(), l), to)
				}
			}
			return move(why, nil)
		}
		limit := c.LossPct // TCP not known: the other one must be well by itself
		if loss >= 0 {
			limit = max(limit, loss*c.Better)
		}
		to, l := best(limit, true, other)
		if to != nil {
			why = fmt.Sprintf("%s, %s %.1f%%", why, to.word(), l)
		} else if u.shelter = true; viaShelter { // not by way of a bad TCP when the other one would leave it at once
			if to = u.leaveShelter(now, c, loss, true, other); to != nil {
				why = fmt.Sprintf("%s and TCP is bad, %s is open", why, to.word())
			}
		}
		return move(why, to)
	}
	if held {
		return fine()
	}
	if !u.good.IsZero() && now.Sub(u.good) >= time.Duration(c.BackS)*time.Second && cur.tcpNoWorse(now, u) {
		return move(fmt.Sprintf("TCP healthy for %ds (loss %.1f%%)", c.BackS, loss), nil)
	}
	l := cur.carried(now, win, switchMinSegs)
	if cur.burstLeaves(now, win) {
		return move(fmt.Sprintf("%s loses more than TCP (%.1f%%)", cur.word(), l), nil)
	}
	if l < c.LossPct {
		// An idle carrier loses nothing that only load would lose: going back to
		// one left for this waits twice as long each time.
		if other.left > 0 && now.Sub(other.leftAt) > leftFor {
			other.left = 0
		}
		if !viaSide || !u.good.IsZero() || lossOf(other, false) < 0 ||
			other.left > 0 && now.Sub(other.leftAt) < time.Duration(c.HoldS)*time.Second<<min(other.left, 3) {
			return fine()
		}
		a, b := cur.carriedBy(now, win, switchMinSegs), other.carriedBy(now, win, switchMinSegs)
		if f := other.fine.floorNow(now); min(b[0], b[1]) >= 0 {
			b[0], b[1] = max(b[0], f[0]), max(b[1], f[1])
		}
		if !oneSided(a, b, c.LossPct, c.Better) {
			return fine()
		}
		cur.left, cur.leftAt = cur.left+1, now
		cur.fine.left(now, now.Add(-win), false)
		return move(fmt.Sprintf("%s loses %.1f%% one way, %s %.1f%%", cur.word(), max(a[0], a[1]), other.word(), max(b[0], b[1])), other)
	}
	tcpOK := full && loss >= 0 && loss <= l*c.Better
	if to, p := best(l*c.Better, false, other); to != nil && !(tcpOK && loss < c.LossPct) {
		return move(fmt.Sprintf("%s loses %.1f%%, %s %.1f%%", cur.word(), l, to.word(), p), to)
	}
	if tcpOK {
		return move(fmt.Sprintf("%s loses %.1f%%, TCP %.1f%%", cur.word(), l, loss), nil)
	}
	return fine()
}
