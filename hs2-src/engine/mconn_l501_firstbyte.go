package engine

import (
	"log"
	"slices"
	"sync/atomic"
	"time"
)

// l501 HS2_L501_FIRSTBYTE (rc15p6 default on, =0 off; both sides, no wire change): a light
// connection whose first response byte has not arrived HS2_L501_MS (default
// 400) after it opened gets one rescue sub, with the hedge role, on a link
// that is not slow, and both ends replay their first bytes on it.
//
// Lab l501 (lab1 netns, THR=16kb/s policing of a quarter of the links in the
// exit->Iran direction plus the blackhole quarter, probe on port 2090
// traced): the > 2 s light samples are probes whose first sub AND hedge sub
// both rode policed links (slow, not dead: reads trickle in, so neither
// b449's dark open nor l480's silent-link avoid fires; the probe has no
// backup copy, so no b449 move). t1A conn ..206415: hedge reached the exit
// at +0.97 s, the first sub at +1.86 s, the 1024 B reply arrived at +2.33 s.
//
// Now (key on):
//   - Iran, tick: a lite light-plane non-call conn with h3 (exit is
//     first-or-join capable) that sent its request, received nothing, and is
//     HS2_L501_MS old opens one sub with hedgeMark (the exit creates the conn
//     from it if the slow subs have not arrived, else it joins) and
//     l501FastMark (the pick leaves out links pending without a read for
//     l501SlowFor, plus the conn's own subs' links).
//   - Both sides: the early buffer (hedge replay at join, <= hedge3Bytes)
//     stays open HS2_L501_WIN_MS (default 800; l501b: 1500 in the first A/B) instead of hedge3Dur, so
//     the rescue sub carries the request (Iran) and the reply (exit) from
//     byte 0. The receiver drops bytes it already has by offset.
var (
	l501On    atomic.Bool
	l501After = 400 * time.Millisecond
	l501Win   = 800 * time.Millisecond
)

const l501SlowFor = 200 * time.Millisecond

func init() {
	// rc15p6 (l504): default on; HS2_L501_MS=0 or HS2_L501_WIN_MS=0 also turns it off
	l501After = time.Duration(envIntDefZero("HS2_L501_MS", 400)) * time.Millisecond
	l501Win = time.Duration(envIntDefZero("HS2_L501_WIN_MS", 800)) * time.Millisecond
	l501On.Store(envBoolDefault("HS2_L501_FIRSTBYTE", true) && l501After > 0 && l501Win > l501After)
	if l501On.Load() {
		log.Printf("l501 firstbyte: on, after %v, early window %v", l501After, l501Win)
	}
}

var l501Stat struct {
	opens, slowAvoided, noFast atomic.Uint64
}

var l501LogAt atomic.Int64

func l501Log() {
	now := time.Now().Unix()
	if o := l501LogAt.Load(); now-o < 10 || !l501LogAt.CompareAndSwap(o, now) {
		return
	}
	log.Printf("l501 firstbyte: opens %d slow-avoided %d no-fast %d", l501Stat.opens.Load(), l501Stat.slowAvoided.Load(), l501Stat.noFast.Load())
}

// l501EarlyDur: the early buffer's window with the key on.
func l501EarlyDur(d time.Duration) time.Duration {
	if l501On.Load() && l501Win > d {
		return l501Win
	}
	return d
}

// l501FastMark in an avoid list: pickPlaneCallSkip leaves out slow links.
type l501FastMark struct{}

// l501TickLocked (Iran, manager tick, under m.mu): live are the conn's live
// subs. It returns when to look again (0: never).
func (m *mConn) l501TickLocked(live []*msub, now time.Time) time.Duration {
	if !l501On.Load() || m.l501Done || !m.iran || !m.lite || !m.h3 || m.mode != planeLight || m.ended || m.closing ||
		m.handshaking || m.peerFin || m.wclosed || m.sendOff == 0 || len(live) == 0 || len(live) > 3 || !m.callLikeAt.IsZero() {
		return 0
	}
	r := &m.r
	r.mu.Lock()
	recvd := r.next
	r.mu.Unlock()
	if recvd != 0 || m.l502Opened { // l504: one rescue per conn (l502 EARLY opened one)
		m.l501Done = true
		return 0
	}
	age := now.Sub(m.zsBorn)
	if age < l501After {
		return l501After - age
	}
	if age > l501Win {
		m.l501Done = true // past the early window: the replay would be refused
		return 0
	}
	if m.lightOpening || m.stOpening {
		return 50 * time.Millisecond
	}
	m.l501Done = true
	m.l502Done = true // l504: one rescue per conn (no l502 EARLY open after this one)
	m.lightOpening = true
	l501Stat.opens.Add(1)
	l501Log()
	m.tr.ev("l501: nothing received %v after open: rescue sub (hedge role, fast link)", age.Round(time.Millisecond))
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+2)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	avoid = append(avoid, hedgeMark{}, l501FastMark{})
	go m.openLight(avoid)
	return 0
}

// l501Slow: the link has a write pending with nothing read for l501SlowFor.
func l501Slow(mtr *linkMeter, nowc int64) bool {
	if mtr == nil {
		return false
	}
	rd, wr, ps := mtr.lastRd.Load(), mtr.lastWr.Load(), mtr.pendSince.Load()
	return rd != 0 && wr > rd && time.Duration(nowc-rd) >= l501SlowFor && time.Duration(nowc-ps) >= l501SlowFor
}

// l501FastAvoid (pickPlaneCallSkip): with the mark, avoid plus every alive
// link that is slow (l501Slow) or l488Avoid, unless none would be left.
func (m *LinkManager) l501FastAvoid(avoid []any) []any {
	i := slices.IndexFunc(avoid, func(a any) bool { _, ok := a.(l501FastMark); return ok })
	if i < 0 {
		return avoid
	}
	avoid = slices.Delete(slices.Clone(avoid), i, i+1)
	nowc := ctrlNow()
	skip := l480SkipSet(avoid)
	var add []any
	other := 0
	m.mu.RLock()
	for _, ml := range m.links {
		if !ml.aliveCheap() {
			continue
		}
		k := avoidKey(ml.link)
		if skip[k] {
			continue
		}
		if l501Slow(ml.mtr, nowc) || l488Avoid(ml.mtr, nowc) {
			add = append(add, k)
		} else {
			other++
		}
	}
	m.mu.RUnlock()
	if other == 0 {
		l501Stat.noFast.Add(1)
		return avoid
	}
	l501Stat.slowAvoided.Add(uint64(len(add)))
	return append(avoid, add...)
}
