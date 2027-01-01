package tou

import (
	"math"
	"os"
	"slices"
	"time"
)

// Which way of split.go loses (HS2_GRE_WAYLOSS, default on, 0: as before stage
// 113). Its pings alone moved a way in use at more than 8 % of the last 24 or so,
// never by what the users' packets lost there, and a way that was left for its
// loss was taken again as soon as its pings looked well. So packets of TCP's form
// stayed in use on a route that is bad for just those.
//
// Now a way in use is left when it loses more than another one beyond chance: by
// its pings (they go the same way back, so a bad way back blames nobody), or by
// the peer's count of all it got, before repair (a filter that acts on volume shows
// there only). The other ways are asked often while that is open. A way
// left for its loss rests, longer each time.
var wayLoss = os.Getenv("HS2_GRE_WAYLOSS") != "0"

const (
	waySkip    = 6 * time.Second // the peer's counts this soon after a move are of before
	wayKeep    = 5 * time.Minute
	wayRest    = time.Minute
	wayRestMax = 30 * time.Minute
	wayForget  = 2 * time.Hour
	wayOpen    = 12 * time.Second // open this long without a break: good enough to leave a bad one for
	wayGain    = 1.0              // points
	wayShare   = 1.0 / 3
	wayOdd     = 0.002
	wayOddData = 0.02 // the peer's count of many packets is sure by itself
	wayLive    = 15 * time.Second
)

var waySpans = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute}

type wayObs struct {
	at     time.Duration
	n, bad float64
}

type wayLog []wayObs // lumps of a second

func (l *wayLog) add(now time.Duration, n, bad float64) {
	s := *l
	if k := len(s) - 1; k >= 0 && now-s[k].at < time.Second {
		s[k].n, s[k].bad = s[k].n+n, s[k].bad+bad
		return
	}
	i := 0
	for i < len(s) && now-s[i].at > wayKeep {
		i++
	}
	*l = append(s[:copy(s, s[i:])], wayObs{now, n, bad})
}

func (l wayLog) sum(from time.Duration) (x wayObs) {
	for i := len(l) - 1; i >= 0 && l[i].at >= from; i-- {
		x.n, x.bad = x.n+l[i].n, x.bad+l[i].bad
	}
	return
}

func (x wayObs) pct() float64 { return 100 * x.bad / max(x.n, 1) }

// data: the peer counted n more of what this side sent, bad of them lost.
func (w *ways) data(now time.Duration, n, bad uint64) {
	if !wayLoss || n == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if now-w.at > waySkip {
		w.l[w.cur].data.add(now, float64(n), float64(bad))
	}
}

// doubt: the way in use may be losing.
func (w *ways) doubt(now time.Duration) bool {
	if !wayLoss {
		return false
	}
	p, d := w.l[w.cur].pings.sum(now-waySpans[0]), w.l[w.cur].data.sum(now-waySpans[0])
	return p.bad >= 2 && p.pct() >= 3 || d.n >= 100 && d.bad >= 3 && d.pct() >= wayGain
}

// clearly: the way in use loses more than x beyond chance.
func (w *ways) clearly(x *way, now time.Duration) bool {
	y, z := x.pings.sum(max(now-wayKeep, x.since)), x.pings.sum(max(now-wayLive, x.since))
	if y.n < 12 || z.n < 4 {
		return false
	}
	for i, d := range waySpans {
		if i > 0 && now-w.at < d {
			break
		}
		for k, l := range []wayLog{w.l[w.cur].pings, w.l[w.cur].data} {
			c := l.sum(max(now-d, w.at))
			if c.n < 8 || c.bad < 3 {
				continue
			}
			least := c.pct() - 1.65*100*math.Sqrt(c.bad+1)/c.n
			if p := max(y.pct(), z.pct()); p > wayShare*c.pct() || c.pct()-p < wayGain || least <= y.pct() {
				continue
			}
			if poisson(y.bad, y.n*least/100) < []float64{wayOdd, wayOddData}[k] {
				return true
			}
		}
	}
	return false
}

// rests: left for its loss not long ago.
func (x *way) rests(now time.Duration) bool { return now < x.till }

// leaveLossy: the way in use is given up for its loss.
func (x *way) leaveLossy(now time.Duration) {
	if !wayLoss {
		return
	}
	if x.lefts > 0 && now-x.till > wayForget {
		x.lefts = 0
	}
	x.till = now + min(wayRest<<min(x.lefts, 5), wayRestMax)
	x.lefts++
	x.data = nil
}

// noWorse: nothing known speaks against taking x, which is only liked better.
func (w *ways) noWorse(x *way, now time.Duration) bool {
	return !wayLoss || !x.rests(now) && x.pings.sum(max(now-wayKeep, x.since)).pct() <= w.l[w.cur].pings.sum(now-wayKeep).pct()+wayGain
}

// instead is the way to use when the one in use is no more: the best open one.
func (w *ways) instead(now time.Duration) int {
	b := 0
	if !wayLoss || w.l[0].open() {
		return b
	}
	for i, x := range w.l {
		if x.open() && x.unans == 0 && (b == 0 || w.score(x, now) < w.score(w.l[b], now)) {
			b = i
		}
	}
	return b
}

// peer: of this side's packets up to top the peer has got so many by now, before
// repair; else: pings lost on other ways since the last call.
func (w *ways) peer(now time.Duration, top, got, els uint64) {
	w.mu.Lock()
	o := &w.heard
	if top < o.top || got < o.got || o.top == 0 { // another session
		*o = wayHeard{top: top, got: got, at: now}
		w.mu.Unlock()
		return
	}
	if o.els += els; now-o.at < time.Second || top == o.top {
		w.mu.Unlock()
		return
	}
	n, bad := top-o.top, uint64(0)
	if g := got - o.got + o.els; g < n {
		bad = n - g
	}
	*o = wayHeard{top: top, got: got, at: now}
	w.mu.Unlock()
	w.data(now, n, bad)
}

type wayHeard struct {
	top, got, els uint64
	at            time.Duration
}

// forget: no way answered for a while, which says nothing of one of them.
func (w *ways) forget(now time.Duration) {
	for _, x := range w.l {
		x.pings = slices.DeleteFunc(x.pings, func(o wayObs) bool { return now-o.at < waySpans[1] })
	}
}
