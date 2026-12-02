package engine

import (
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// l499 wait skip (HS2_L499_WAITMS=<ms>, default 1000 since rc15p5, 0 = off; Iran only, no wire
// change). Lab l496c/l499 (lab3, ordinary fault: a quarter of the links
// blackholed for 5 s every 15 s): light samples of 200-372 ms came ~8-10 s
// after a blackhole began, both arms, every key set. The l499 traces
// (HS2_MCONN_TRACE on the probe port) showed the slow probe's first sub AND
// its hedge placed on two of the blackholed links (port>>1 %4 == k) that had
// just come back: their TCP was still flushing the backlog queued during the
// blackhole (notsent 47 KB, unacked 15, the Kharej side saw the opens
// 113/145 ms late instead of ~40). Such a link looks like the best choice to
// the pool's order — dark detection moved its users away, so it carries the
// fewest — and it is not degraded yet: the stuck rule needs stuckWait plus a
// streak (8-9 s), suspect needs 12 s of silence. Its oldest control ping
// (ctrlWaitOf), which travels behind the link's own traffic, has waited
// seconds, though: that is exactly how long a new user waits there.
//
// With the key, a light/call sub (any plane but bulk) is not placed on a link
// whose oldest control ping has waited WAITMS or more while another link can
// take it; with no such link the old choice stands. Covers the first sub
// (pickWait's pool order, then a re-pick leaving the waiting links out) and
// every pickPlane placement (hedge, joins, calls).

var l499WaitNs atomic.Int64

// p5abl: HS2_L499_WAITMS=0 must turn the key off (the documented rollback); envIntDef ignored
// values <= 0, so "=0" kept the 1000 ms default.
func init() { l499SetWait(time.Duration(envIntDefZero("HS2_L499_WAITMS", 1000)) * time.Millisecond) }

// envIntDefZero: like envIntDef, but an explicit 0 (or a negative value) is
// returned as 0 (off) instead of falling back to def.
func envIntDefZero(k string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k)))
	if err != nil {
		return def
	}
	return max(v, 0)
}

func l499SetWait(d time.Duration) { l499WaitNs.Store(int64(d)) }

var l499Stat struct {
	firstMoved atomic.Uint64 // a first sub moved off a waiting link
	firstSame  atomic.Uint64 // ... no other link could take it
	planeMoved atomic.Uint64 // a pickPlane placement that left a waiting link out
	planeSame  atomic.Uint64 // ... every candidate was waiting: old choice
}

// l499Waiting: the key is on and ml's oldest control ping has waited the
// threshold or more.
func l499Waiting(ml *managedLink) bool {
	w := l499WaitNs.Load()
	return w > 0 && ml != nil && ctrlWaitOf(ml.mtr) >= time.Duration(w)
}

// l499LinkWaiting is l499Waiting for a Link.
func l499LinkWaiting(l Link) bool {
	w := l499WaitNs.Load()
	if w <= 0 {
		return false
	}
	mtr := linkMeterOf(l)
	return mtr != nil && ctrlWaitOf(mtr) >= time.Duration(w)
}

// l499WaitingLinks lists the pool's waiting links.
func (m *LinkManager) l499WaitingLinks() []Link {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Link
	for _, ml := range m.links {
		if l499Waiting(ml) {
			out = append(out, ml.link)
		}
	}
	return out
}

// l499AnyWaitingLocked: some link of the pool is waiting (starts the log).
// Caller holds m.mu (read or write).
func (m *LinkManager) l499AnyWaitingLocked() bool {
	for _, ml := range m.links {
		if l499Waiting(ml) {
			l499LogStart()
			return true
		}
	}
	return false
}

// l499FirstPick: the first sub's link l (with release rel) is kept unless it
// is waiting and a link that is not can take the connection.
func (e *mconnEdge) l499FirstPick(l Link, rel func()) (Link, func()) {
	if !l499LinkWaiting(l) {
		return l, rel
	}
	l499LogStart()
	skip := append(e.lm.l499WaitingLinks(), e.failed...)
	if ol, orel, ok := e.lm.pickSkip(skip); ok {
		if !l499LinkWaiting(ol) {
			rel()
			l499Stat.firstMoved.Add(1)
			return ol, orel
		}
		orel()
	}
	l499Stat.firstSame.Add(1)
	return l, rel
}

// l499PlaneOK narrows ok to the links that are not waiting (nil: key off or
// a bulk placement).
func l499PlaneOK(p mPlane, ok func(*managedLink) bool) func(*managedLink) bool {
	if p == planeBulk || l499WaitNs.Load() <= 0 {
		return nil
	}
	return func(ml *managedLink) bool { return !l499Waiting(ml) && (ok == nil || ok(ml)) }
}

var l499LogOnce sync.Once

// l499LogStart starts the counters' log line (every 30 s while they move).
func l499LogStart() {
	l499LogOnce.Do(func() {
		go func() {
			var last [5]uint64
			for range time.Tick(30 * time.Second) {
				c := [5]uint64{l499Stat.firstMoved.Load(), l499Stat.firstSame.Load(), l499Stat.planeMoved.Load(), l499Stat.planeSame.Load(), l499FirstRescueN.Load()}
				if c != last {
					last = c
					log.Printf("l499 waitskip (HS2_L499_WAITMS=%d): first moved=%d same=%d · plane moved=%d same=%d · firstrescue=%d",
						time.Duration(l499WaitNs.Load()).Milliseconds(), c[0], c[1], c[2], c[3], c[4])
				}
			}
		}()
	})
}
