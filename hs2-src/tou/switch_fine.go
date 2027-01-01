package tou

import (
	"fmt"
	"math"
	"os"
	"time"
)

// The fine rule (HS2_VIA_FINE, default on, 0: as before stage 106), beside the
// coarse one of switch3.go, for a path with both carriers.
//
// The coarse rule moves at 3 to 5 %. The load balancer takes users off a path
// from about 1 % on, so a GRE that loses 1.7 % for hours beside a UDP that loses
// nothing costs the path, and its light users wait for what is lost. Here a path
// leaves what it uses (TCP, UDP, GRE) from fineLow on, when it loses steadily and
// another one is better beyond chance:
//
//   - Steadily: each fifth of the time looked at shows it. A burst is no reason
//     (switch_burst.go). Big differences are looked at over 30 s, small ones over
//     as much as 5 min.
//   - Beyond chance: an unused carrier sends about 4 packets a second, 0.5 % and
//     1.5 % of a minute's are 1 and 4 packets. So up to 25 minutes of it count,
//     and were it as bad as the one in use, so few losses must come once in
//     10000 times. Loss in lumps counts as fewer packets.
//   - Better for the user: after repair, one way alone is enough but the other
//     way must be no worse, and a longer round trip weighs against it.
//
// An unused carrier loses nothing that only load would lose. What one in use
// lost when it was left is remembered (floor) and it is never taken for better
// than that, unless it goes on losing unused: then its loss does not come from
// load and its own counts can be trusted. After a move the one in use is judged
// without the hold time, so a wrong move lasts about a minute, and the floor
// keeps it from being made again.
var viaFine = os.Getenv("HS2_VIA_FINE") != "0"

// ViaFine is for the carriers' manager.
func ViaFine() bool { return viaFine }

const (
	fineLow   = 0.9 // percent: less is no reason to move
	fineGain  = 0.6 // points the other one must be better, at the least
	fineShare = 0.6 // ... and it loses at most this share
	fineEven  = 0.5 // points the other way may be worse
	fineSigma = 4.0 // ... and this many standard deviations of both counts (not for bursts: there are few)
	fineSure  = 1.0 // ... and so many standard deviations more
	fineRTT   = 0.05
	fineRTTOf = 3.0  // a round trip longer by more than these ms costs fineRTT points for each
	fineOdd   = 1e-4 // how likely the difference may be chance
	fineLump  = 4 * time.Second
	fineRun   = 2.5              // a burst fills this many lumps
	fineLive  = 25 * time.Second // TCP is probed every 15 s
	fineKeep  = 25 * time.Minute
	finePkts  = 200.0
	fineSkip  = 6 * time.Second  // counts that come this soon after a move are of before
	fineTrial = 30 * time.Minute // a carrier left this soon after its turn was a wrong move
	fineTrust = 5 * time.Minute
	floorFor  = 6 * time.Hour
	floorBad  = 24 * time.Hour // ... after a wrong move; both double each time
	floorMax  = 96 * time.Hour
	fineBack  = 0.3 // healthy TCP takes the path back when it loses at most this much more, in points
	deadQuiet = 6 * time.Second
)

// fineSpans: looked at over this long, for a difference of that many points.
var fineSpans = []struct {
	d                time.Duration
	gain, low, share float64
	odd              float64 // only for loss this lumpy
	spare            int     // fifths without a burst
}{
	{30 * time.Second, 3, fineLow, fineShare, 0, 0},
	{40 * time.Second, 1.2, fineLow, fineShare, 0, 0},
	{100 * time.Second, 0.9, fineLow, fineShare, 0, 0},
	{5 * time.Minute, fineGain, fineLow, fineShare, 0, 0},
	{12 * time.Minute, 0.3, 0.5, 0.25, 3, 1}, // bursts again and again: little on the whole, much for who is in one
}

// fineRec is what one of TCP, UDP, GRE lost, by side.
type fineRec struct {
	side   [2][]lossSample // lumps of about 5 s, at: their start
	floor  [2]float64
	till   time.Time
	leftAt time.Time // the floor is from here and not judged yet
	n      int       // floors that held, in a row
}

func (f *fineRec) add(now time.Time, side int, n, bad float64) {
	if n <= 0 || !viaFine {
		return
	}
	bad = min(max(bad, 0), n)
	s := f.side[side]
	if k := len(s) - 1; k >= 0 && now.Sub(s[k].at) < fineLump {
		s[k].segs, s[k].bad = s[k].segs+n, s[k].bad+bad
		return
	}
	i := 0
	for i < len(s) && now.Sub(s[i].at) > fineKeep {
		i++
	}
	f.side[side] = append(s[:copy(s, s[i:])], lossSample{now, n, bad})
}

func (f *fineRec) drop() { f.side = [2][]lossSample{} }

type fineSum struct{ n, bad, odd float64 } // odd: how lumpy, 1: by chance

func (x fineSum) pct() float64 { return 100 * x.bad / max(x.n, 1) }

func (f *fineRec) sum(side int, from, to time.Time) (x fineSum) {
	s := f.side[side]
	for len(s) > 0 && !s[len(s)-1].at.Before(to) {
		s = s[:len(s)-1]
	}
	i := len(s)
	for ; i > 0 && !s[i-1].at.Before(from); i-- {
		x.n, x.bad = x.n+s[i-1].segs, x.bad+s[i-1].bad
	}
	s = s[i:]
	x.odd = 1
	if x.bad < 2 {
		return
	}
	p, k, c := x.bad/x.n, 0.0, 0.0
	for _, l := range s {
		d := l.bad - l.segs*p
		c, k = c+d*d/(l.segs*p*max(1-p, 0.05)), k+1
	}
	if k > 1 {
		x.odd = 1 + fineRun*max(0, c/(k-1)-1)
	}
	return
}

// steady: each fifth of the time from from, but for spare ones, shows a good
// part of the loss x, as far as its packets can tell.
func (f *fineRec) steady(side int, from, to time.Time, x fineSum, spare int) bool {
	d := to.Sub(from) / 5
	for i := range 5 {
		a := from.Add(time.Duration(i) * d)
		if y := f.sum(side, a, a.Add(d)); y.n == 0 || y.pct() < 0.4*x.pct() && poisson(y.bad, y.n*x.pct()/100) < 0.1 {
			if spare--; spare < 0 {
				return false
			}
		}
	}
	return true
}

// live: both sides counted packets just now. Without that the long count is a
// word from before: a carrier may lose half by now and still be told as clean.
func (f *fineRec) live(now time.Time) bool {
	for i := range 2 {
		if f.sum(i, now.Add(-fineLive), now.Add(1)).n == 0 {
			return false
		}
	}
	return true
}

// poisson is the chance of k or fewer where m are expected.
func poisson(k, m float64) float64 {
	if m > 300 {
		return 0.5 * math.Erfc((m-k-0.5)/math.Sqrt(2*m))
	}
	t := math.Exp(-m)
	p := t
	for i := 1.0; i <= k; i++ {
		t *= m / i
		p += t
	}
	return p
}

// floorNow judges and ends the floor.
func (f *fineRec) floorNow(now time.Time) [2]float64 {
	if f.floor == [2]float64{} {
		return f.floor
	}
	if !f.leftAt.IsZero() && now.Sub(f.leftAt) >= fineTrust {
		for i, l := range f.floor {
			if x := f.sum(i, f.leftAt.Add(fineSkip), now); l >= fineLow && x.n >= finePkts && x.pct() >= l/2 {
				f.floor, f.n = [2]float64{}, 0 // it loses unused too
				return f.floor
			}
		}
		f.leftAt = time.Time{}
	}
	if !now.Before(f.till) {
		f.floor = [2]float64{}
	}
	return f.floor
}

// left: out of use for what it lost since from.
func (f *fineRec) left(now, from time.Time, wrong bool) {
	for i := range f.floor {
		f.floor[i] = f.sum(i, from, now.Add(1)).pct()
	}
	d := floorFor
	if wrong {
		d = floorBad
	}
	if now.Sub(f.till) > floorMax {
		f.n = 0
	}
	f.till, f.leftAt = now.Add(min(d<<min(f.n, 4), floorMax)), now
	f.n++
}

// fineBetter: b is better than a, in use since from, beyond chance; on which
// side, and both losses there. slow: points b must be better for its round trip.
func fineBetter(now, from time.Time, a, b *fineRec, slow, odd, sure float64) (side int, la, lb float64, ok bool) {
	if !b.live(now) {
		return
	}
	floor := b.floorNow(now)
	old := now.Add(-fineKeep)
	end := now.Add(1)
	// what b loses at the worst of: long, lately, and what it lost in use
	worst := func(i int) (float64, fineSum) {
		x := b.sum(i, old, end)
		y := b.sum(i, now.Add(-2*time.Minute), end)
		p := max(x.pct(), floor[i])
		if m := y.n * x.pct() / 100; y.bad >= 3 && 1-poisson((y.bad-1)/y.odd, m/y.odd) < 0.01 { // it got worse of late
			p = max(p, y.pct())
		}
		return p, x
	}
	for _, sp := range fineSpans {
		start := now.Add(-sp.d)
		if start.Before(from) {
			break
		}
		for i := range 2 {
			x := a.sum(i, start, end)
			if x.n < finePkts || x.pct() < sp.low || x.odd < sp.odd {
				continue
			}
			p, y := worst(i)
			sd := 100 * math.Sqrt((x.bad+1)*x.odd) / x.n
			sb := 100 * math.Sqrt((y.bad+1)*y.odd) / max(y.n, 1)
			if sp.odd == 0 && x.pct()-p < sure*math.Hypot(sd, sb) {
				continue
			}
			need := slow + max(sp.gain, min(sp.gain, fineGain)+fineSure*(sd+sb))
			if y.n < finePkts || p > sp.share*x.pct() || x.pct()-p < need {
				continue
			}
			if x.pct()-3*sd <= floor[i] || poisson(y.bad/y.odd, y.n*(x.pct()-1.5*sd)/100/y.odd) > odd || !a.steady(i, start, end, x, sp.spare) {
				continue
			}
			ao := a.sum(1-i, start, end)
			po, yo := worst(1 - i)
			if ao.n < finePkts || yo.n < finePkts || po > ao.pct()+fineEven {
				continue
			}
			return i, x.pct(), p, true
		}
	}
	return
}

// fineMove is the fine rule: the one of TCP (nil), u and g the path had better
// use than cur (nil: TCP). last: the path's last change. The caller has found
// every other reason to change absent.
func fineMove(now, last time.Time, cur, u, g *Switch, ok func(*Switch) bool, soon bool, win time.Duration, hold time.Duration) (to *Switch, why string, move bool) {
	if !viaFine {
		return
	}
	trial := cur != nil && cur.trial && now.Sub(last) < fineTrial
	if !trial && !last.IsZero() && now.Sub(last) < hold {
		return
	}
	from := last.Add(fineSkip)
	rec := func(x *Switch) *fineRec {
		if x == nil {
			return &u.ftcp
		}
		return &x.fine
	}
	a, name := rec(cur), "TCP"
	if cur != nil {
		name = cur.word()
	}
	odd, sure := fineOdd, fineSigma
	if cur == nil { // TCP needs no carrier to work: more proof, and two are compared with it
		odd, sure = odd/10, sure+1
	}
	gain, side, was, will := 0.0, 0, 0.0, 0.0
	for _, x := range []*Switch{nil, u, g} {
		if x == cur {
			continue
		}
		slow := 0.0
		if x == nil {
			if u.good.IsZero() || u.fails > 0 {
				continue
			}
		} else {
			if !ok(x) || now.Sub(x.upSince) < max(win<<min(x.deaths, 3), x.backoff(win)) || cur == nil && x.burst.queued {
				continue
			}
			if x == g && cur == nil && soon {
				continue // UDP is about to be known too, and costs half the CPU
			}
			if cur != nil {
				slow = fineRTT * max(0, x.rtt-cur.rtt-fineRTTOf)
			}
		}
		i, la, lb, yes := fineBetter(now, from, a, rec(x), slow, odd, sure)
		if yes && (!move || la-lb-slow > gain+0.3) {
			to, move, gain, side, was, will = x, true, la-lb-slow, i, la, lb
		}
	}
	if !move {
		return
	}
	a.left(now, maxTime(from, now.Add(-5*time.Minute)), trial)
	word, way := "TCP", "Kharej to Iran"
	if to != nil {
		word = to.word()
	}
	if side == 1 {
		way = "Iran to Kharej"
	}
	return to, fmt.Sprintf("%s steadily loses %.1f%% %s, %s %.1f%%", name, was, way, word, will), true
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// tcpNoWorse: healthy TCP may take the path back from s: it loses no more than
// s does, either way. u holds what is known of TCP. What is not known of the
// carrier is no reason against it.
func (s *Switch) tcpNoWorse(now time.Time, u *Switch) bool {
	if !viaFine {
		return true
	}
	from, end := now.Add(-5*time.Minute), now.Add(1)
	floor := u.ftcp.floorNow(now)
	for i := range 2 {
		t, c := u.ftcp.sum(i, from, end), s.fine.sum(i, from, end)
		if t.n >= finePkts && c.n >= finePkts && max(t.pct(), floor[i]) > c.pct()+fineBack {
			return false
		}
	}
	return true
}

// PlainQuiet: the plain links of the path, which said something all the time
// before, say nothing since at although this side sends. One failed probe begun
// since then is enough: TCP is closed. Zero: they talk.
func (s *Switch) PlainQuiet(at time.Time) { s.quietAt = at }

// ProbeAnswered: the probe that just failed was answered (refused, reset): hs2 is
// not there for a moment, as in a restart. That is no filter; two such count as
// before.
func (s *Switch) ProbeAnswered() { s.probeAt = time.Time{} }

// PlainIsQuiet: as PlainQuiet said last.
func (s *Switch) PlainIsQuiet() bool { return !s.quietAt.IsZero() }

func (s *Switch) quietDead(now time.Time) bool {
	return viaFine && !s.quietAt.IsZero() && s.fails > 0 && !s.probeAt.Before(s.quietAt) && now.Sub(s.quietAt) >= deadQuiet
}

// Talk finds the moment the plain links of a path fall silent.
type Talk struct {
	last time.Time // heard
	n    int       // seconds heard of late, at most talkMost
	sent int       // seconds this side sent since
}

const (
	talkMost = 20
	talkMin  = 10              // fewer: they are quiet anyway
	talkGap  = 3 * time.Second // silent this long
)

// Note takes in one second: whether the links were heard, and whether this side
// sent on them. It returns since when they are silent, zero: they are not, or
// they never said much.
func (t *Talk) Note(now time.Time, heard, sent bool) time.Time {
	if heard {
		if t.sent > 0 && now.Sub(t.last) > talkGap {
			t.n /= 2
		}
		t.last, t.n, t.sent = now, min(t.n+1, talkMost), 0
		return time.Time{}
	}
	if sent {
		t.sent++
	}
	if t.n < talkMin || now.Sub(t.last) < talkGap || t.sent < 2 {
		return time.Time{}
	}
	return t.last
}
