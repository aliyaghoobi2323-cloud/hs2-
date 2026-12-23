package engine

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l578 HS2_L578_UPGRESCUE (default off; Iran only, no wire change).
//
// A raw connection without an answer whose budget is open starts the upgrade
// at its first or second raw tick (1.3 to 1.5 s). From then on RESCUE is
// refused (handshaking), and when its request died with a dark link the exit
// never heard of the connection: every join of the handshake (l562's early
// repeats too) is reset after 5 s. All 11 failed probes of l576 ended so.
// HS2_L573_NEWRESCUE looks at such a connection only until l573Until, and
// only once: a request sent later than that, a link that went dark later, or
// a rescue whose open failed still ends in that upgrade (or, budget capped,
// in nothing).
//
// With the key every raw tick looks before the upgrade rule: nothing received,
// a request in the ring and the link silent with a write pending (l573Silent)
// goes through RESCUE. It is role 4 while the ring holds every byte written:
// the exit joins it to the connection it knows or opens it, once (l502's
// tombstone and l577's second look stand for the late first sub). Over the
// rate bound it stays raw and looks again; it does not upgrade on a dark link.
// A failed rescue goes back to the raw ticks. A slow origin behind a link that
// reads upgrades as before.
var l578On atomic.Bool

// l578KeepFor (HS2_L578_KEEPCUT_MS; 0: no bound, as l573 before l578): how
// long l573KeepCutLocked keeps the sub on the cut path for want of a first
// byte. A user that only sends to a destination that answers late or never
// kept it, as the primary, for as long as the path stayed cut (nothing else
// moves the primary: l568PrimaryLocked runs after). What the wait is for, a
// fresh sub whose own link is dark and not marked yet, shows in l573Slow.
var l578KeepFor = time.Second

func init() {
	l578KeepFor = time.Duration(envIntDef("HS2_L578_KEEPCUT_MS", 1000)) * time.Millisecond
	l578On.Store(envBoolDefault("HS2_L578_UPGRESCUE", false))
	if l578On.Load() {
		log.Printf("l578 upgrescue: on")
	}
}

var l578Stat struct {
	rescued atomic.Uint64 // raw ticks that took RESCUE instead of the upgrade
	again   atomic.Uint64 // failed rescues that went back to the raw ticks
	upg     atomic.Uint64 // upgrades begun with nothing received
	noBk    atomic.Uint64 // of them without the exit's answer at l562's first repeat
	keepOff atomic.Uint64 // cut subs no longer kept: nothing received, but the good sub is old enough
}

func l578LogPart() string {
	s := &l578Stat
	return fmt.Sprintf(" | l578 upgrescue %v rescued %d again %d upgrades unanswered %d nobk %d keepoff %d", l578On.Load(),
		s.rescued.Load(), s.again.Load(), s.upg.Load(), s.noBk.Load(), s.keepOff.Load())
}

// l578TickLocked (rawTick, still raw, no open running): rescue: the caller
// starts it. wait: the rate bound refused, look again in l573Poll.
func (m *mConn) l578TickLocked(now time.Time) (rescue, wait bool) {
	if !l578On.Load() || m.rawRecvd.Load() != 0 || m.raw1 == nil || now.Before(m.lightRetryAt) ||
		now.Sub(m.rawBorn) < max(l573After, min(3*m.raw1.subSrtt, l573Until)) ||
		!m.rescueEligibleLocked(now) || !l573Silent(m.raw1, ctrlNow()) {
		return false, false
	}
	if !l573Take(now) {
		return false, true
	}
	return true, false
}

// l578Rescue (rawTick's goroutine, lightOpening set): RESCUE, and the raw
// ticks go on when it did not switch.
func (m *mConn) l578Rescue() {
	l578Stat.rescued.Add(1)
	m.rescueStart()
	m.mu.Lock()
	if !m.ended && !m.closing && m.rawW.Load() && m.rawTimer != nil {
		l578Stat.again.Add(1)
		m.rawTimer.Reset(mLitePoll)
	}
	m.mu.Unlock()
}

// l578KeepOver: the good sub has been there long enough and its link is not
// silent: the cut one waits no longer for the first byte.
func l578KeepOver(good *msub, nowc int64) bool {
	if l578KeepFor <= 0 || time.Duration(monoNano(time.Now())-good.l485Join) < l578KeepFor || l573Silent(good, nowc) {
		return false
	}
	l578Stat.keepOff.Add(1)
	return true
}

// One process bound for every RESCUE while l573 or l578 is on. l573 had a
// second bound of its own beside er92's, so a second of a dark IP could open
// twice as many. Together they now stay within one (l573PerSec of er92's).
// er92's sweep of all connections takes thousands of looks a second and would
// leave nothing for a new user: it leaves l578Reserve of the bound free, or
// what the new ones took. A call's rescue takes any part that is left.
// l576's moves replace an open already asked for and keep their own bound.
const (
	l578Old  = iota // er92/er97's sweep: connections that were served before
	l578New         // l573, l578: nothing received yet
	l578Call        // darkcall
)

const l578Reserve = 6 // one part in l578Reserve

var l578Bound struct {
	mu       sync.Mutex
	sec      int64
	old, new int64
}

func l578Take(now time.Time, kind int) bool {
	lim := l573PerSec(rescMaxPerSec)
	b := &l578Bound
	b.mu.Lock()
	defer b.mu.Unlock()
	if sec := now.Unix(); l587NewSec(b.sec, sec) {
		b.sec, b.old, b.new = sec, 0, 0
	}
	free := b.new
	if kind == l578Old {
		free = max(b.new, lim/l578Reserve)
	}
	if b.old+free >= lim {
		return false
	}
	if kind == l578New {
		b.new++
	} else {
		b.old++
	}
	return true
}

// l587NewSec: sec starts a new second of a per-second bound counted at old.
// Callers take their time before a lock or a wait, so one can come a second
// late: it counts in the running second. Before, it set the count back to 0,
// and so did the next one in time. A clock set back by more than
// l587SecBack starts over.
func l587NewSec(old, sec int64) bool { return sec > old || sec < old-l587SecBack }

const l587SecBack = 5
