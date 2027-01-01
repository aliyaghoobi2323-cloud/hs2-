package engine

import (
	"context"
	"sync"
	"time"
)

// l90 HS2_L90_ADVRETRY (default on, =0 off; edge only, no wire change): the
// address list gets to the other server although a path is dead one way.
//
// The fault (production 2027-01-01): Kharej restarted knowing one Iran
// address, and that path let nothing through Kharej -> Iran after the first
// few KB of each connection. Iran announces its list only on a link whose exit
// answered kindInfo, and that answer was what got lost: the list was never
// even sent, although Iran -> Kharej worked and Kharej takes the list before
// it answers. And where several such links had answered, runEdge asked them
// one after the other, infoTimeout (5 s) each.
//
//   - early: on a new link the list goes out at once, together with kindInfo
//     and not after its answer (later is too late: with the ACKs lost, TCP
//     sends nothing new after its first resend). Only to an exit that took one
//     before, and at most once per l90EarlyEvery and path.
//   - exchangeAny: no answer within l90Gap starts the same exchange on a link
//     of another path, at most l90Flight at a time; the first answer wins.
var l90AdvRetry = envBoolDefault("HS2_L90_ADVRETRY", true)

var (
	l90EarlyEvery = 5 * time.Second
	l90Gap        = time.Second
	l90Again      = 2 * time.Second
)

const (
	l90Flight = 8
	l90Round  = 16 // links asked in one round; the next one starts after l90Again
)

// l90Path is the link's path ("" unknown).
func l90Path(l Link) string {
	if m := linkMeterOf(l); m != nil {
		return m.path
	}
	return ""
}

// early announces on the new link l at once when the other server took an
// announcement before in this run. (Not LinkManager.exitInfo: that is forgotten
// with the last link, so a cold restart of Kharej would wait again. Should the
// next exit be too old, it closes the stream, as with any unknown kind.)
func (a *LBAdvert) early(l Link) {
	if a == nil || !l90AdvRetry || zduDraining.Load() {
		return
	}
	ro, ok := l.(rawStreamOpener)
	if !ok {
		return
	}
	k, now := l90Path(l), time.Now()
	a.mu.Lock()
	if !a.peerHas || now.Sub(a.earlyAt[k]) < l90EarlyEvery {
		a.mu.Unlock()
		return
	}
	for x, t := range a.earlyAt { // a gone path is forgotten
		if now.Sub(t) >= l90EarlyEvery {
			delete(a.earlyAt, x)
		}
	}
	if a.earlyAt == nil {
		a.earlyAt = map[string]time.Time{}
	}
	a.earlyAt[k] = now
	a.mu.Unlock()
	go a.exchange(ro)
}

// l90Order puts one link of each path first, then the others; the links of the
// current instance (the first n of ls) stay before the rest.
func l90Order(ls []Link, n int) []Link {
	out := make([]Link, 0, len(ls))
	for _, g := range [][]Link{ls[:n], ls[n:]} {
		seen := map[string]bool{}
		var rest []Link
		for _, l := range g {
			if k := l90Path(l); !seen[k] {
				seen[k] = true
				out = append(out, l)
			} else {
				rest = append(rest, l)
			}
		}
		out = append(out, rest...)
	}
	return out
}

// exchangeAny runs the exchange on ls until one link answers.
func (a *LBAdvert) exchangeAny(ctx context.Context, ls []Link, cur func() zduInst) bool {
	n := len(ls)
	if cur != nil && zduOn.Load() {
		if c := cur(); c.known() {
			i := 0
			for i < len(ls) && linkZDUInst(ls[i]) == c {
				i++
			}
			if i > 0 {
				n = i
			}
		}
	}
	ls = l90Order(ls, n)
	ls = ls[:min(len(ls), l90Round)]
	var mu sync.Mutex
	won := false
	first := func() bool { // one answer is taken: a late one may be older
		mu.Lock()
		defer mu.Unlock()
		w := won
		won = true
		return !w
	}
	done := make(chan error, len(ls))
	t := time.NewTimer(0)
	defer t.Stop()
	<-t.C
	flight := 0
	for i := 0; i < len(ls) || flight > 0; {
		var next <-chan time.Time
		if i < len(ls) && flight < l90Flight {
			ro, ok := ls[i].(rawStreamOpener)
			i++
			if !ok {
				continue
			}
			flight++
			go func() { done <- a.exchangeIf(ro, first) }()
			t.Reset(l90Gap)
			next = t.C
		}
		select {
		case <-ctx.Done():
			return false
		case err := <-done:
			if err == nil {
				return true
			}
			flight--
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		case <-next:
		}
	}
	return false
}

// SetOnNone (dialing side, before the tunnel starts): f runs when the other
// server turns out to announce nothing, neither now nor earlier in this run.
func (a *LBAdvert) SetOnNone(f func()) {
	a.mu.Lock()
	a.onNone = f
	a.mu.Unlock()
}

func (a *LBAdvert) peerNone() {
	if a == nil {
		return
	}
	a.mu.Lock()
	f := a.onNone
	if len(a.peer) > 0 {
		f = nil
	}
	a.mu.Unlock()
	if f != nil {
		f()
	}
}

// DirectOnly is the paths ("exitIP>iranIP") the Iran side wants to dial
// itself, always ("dir": "direct"), or to have split.
func (h *DirectHub) DirectOnly() map[string]bool {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	m := map[string]bool{}
	for k, p := range h.m {
		if p.want == DirDirect || p.want == DirSplit {
			m[k] = true
		}
	}
	return m
}
