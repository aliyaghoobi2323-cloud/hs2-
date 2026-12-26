package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l511 HS2_L511_IDLEMOVE (edge = Iran; rc15p7 default on, =0 off; no wire change).
//
// Lab l509b/l511 (lab3, 3 Iran IPs x 2 Kharej, full load + 150 idle conns,
// Iran IP .3 blackholed 30-45 s): ~30-46 of the 150 idle conns were reset
// every run ("every sub died", "no fresh target (lost N survived 0)"). Trace
// (HS2_MCONN_TRACE_PORT on the idle port): such a conn is opened with a
// hedge sub, the hedge closes after mLiteIdle (idle second sub), and from
// then on lite's upgrade is "refused (duplication cap)" every second: an
// idle conn takes no part of the 5% budget. The rescue past the budget
// (lb_rescue.go) needs its link marked lowered/cut, and the marks are gone
// once the path's links leave the steering set (census "single" stopped
// growing a few seconds into the cut). b449's dark open looks only at a
// conn that received recently, and rr156 (every sub died) only at conns
// holding a records ring. So the sub sits on the dead link until the link's
// keepalive ends it (~17-22 s into the cut, both sides at once) and the conn
// ends with it, although it had nothing in flight.
//
// With the key, the lite tick of a light conn whose every live sub's link has
// had a write unanswered and read nothing for l511Sil (pending silence, the
// link's own meter: control pings keep every link pending; an idle link is
// not silent) opens one light sub on another live link (avoid the dark subs'
// links, l480 LIVEPICK) past the duplication budget, and makes it the
// primary: the dark sub becomes the idle second sub and goes by lite's own
// rule (CLOSE-REQ), or dies with its link while the conn lives on the fresh
// sub. Bytes the dark sub held are handled by the existing sub resend (it now
// finds a fresh target). Bounds: l511PerSec opens a second over the process
// (HS2_L511_PER_SEC, default 500: thousands of idle conns on one cut IP are
// moved over seconds, never as one burst), one open per conn per l511Gap.
var (
	l511On     atomic.Bool
	l511Sil    = 3 * time.Second
	l511Gap    = 5 * time.Second
	l511PerSec = int64(500)
	l511Sec    atomic.Int64
	l511N      atomic.Int64
)

var l511Stat struct {
	opens   atomic.Uint64 // replacement subs asked for
	done    atomic.Uint64 // ... added to the conn
	failed  atomic.Uint64 // ... the open failed
	refused atomic.Uint64 // refused by the per-second bound
}

func init() {
	l511On.Store(envBoolDefault("HS2_L511_IDLEMOVE", true)) // rc15p7: default on (=0 off)
	if v := envIntDefault("HS2_L511_SIL_MS", 0); v > 0 {
		l511Sil = time.Duration(v) * time.Millisecond
	}
	if v := envIntDefault("HS2_L511_PER_SEC", 0); v > 0 {
		l511PerSec = int64(v)
	}
}

func l511Allow(now time.Time) bool {
	sec := now.Unix()
	if old := l511Sec.Load(); old != sec && l511Sec.CompareAndSwap(old, sec) {
		l511N.Store(0)
	}
	if l511N.Add(1) > l511PerSec {
		l511Stat.refused.Add(1)
		return false
	}
	return true
}

// l511SilentHook: tests replace the link silence check.
var l511SilentHook atomic.Pointer[func(*msub, int64) bool]

// l511Silent: s's link has had a write unanswered and read nothing for l511Sil.
func l511Silent(s *msub, nowc int64) bool {
	if h := l511SilentHook.Load(); h != nil {
		return (*h)(s, nowc)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	rd, wr, ps := mtr.marks()
	return rd != 0 && wr > rd && time.Duration(nowc-rd) >= l511Sil && time.Duration(nowc-ps) >= l511Sil
}

// l511TickLocked (Iran lite tick, under m.mu): live are the conn's live subs.
// Returns when to look again (0: the tick's own poll is enough).
func (m *mConn) l511TickLocked(live []*msub, now time.Time) time.Duration {
	if !l511On.Load() || !m.iran || !m.lite || m.mode != planeLight || m.ended || m.closing || m.handshaking ||
		m.rawW.Load() || m.peerFin || m.wclosed || m.wantBulk || m.stN > 0 || len(live) == 0 || len(live) > 2 ||
		m.lightOpening && m.l663Up == nil || m.stOpening || now.Before(m.lightRetryAt) {
		return 0
	}
	if !m.l511At.IsZero() && now.Sub(m.l511At) < l511Gap {
		return 0
	}
	nowc := ctrlNow()
	for _, s := range live {
		if s.dead || s.bulk.Load() || !l511Silent(s, nowc) {
			return 0
		}
	}
	if m.lightOpening { // l674: ارتقای در صف جایش را به این نجات می‌دهد (mconn_l663_pickprio.go)
		m.l663LeaveLocked(now, func() bool { return l511Allow(now) }, func(ok bool) {
			if live := m.l674Live(); ok && !m.ended && !m.closing && !m.peerFin && !m.wclosed && len(live) > 0 {
				m.l511StartLocked(live, time.Now())
			}
		})
		return mLitePoll
	}
	if !l511Allow(now) {
		return mLitePoll
	}
	m.l511StartLocked(live, now)
	return 0
}

// l511StartLocked: سهم ثانیه گرفته شده است.
func (m *mConn) l511StartLocked(live []*msub, now time.Time) {
	m.l511At = now
	m.lightOpening = true
	l511Stat.opens.Add(1)
	m.tr.ev("l511: every sub's link silent >= %v: open a replacement sub", l511Sil)
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+1)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	avoid = l480WithLiveAlways(avoid)
	go m.l511Open(avoid)
}

// l511Open: openLight, then the fresh sub is the preferred primary.
func (m *mConn) l511Open(avoid []any) {
	m.mu.Lock()
	n0 := len(m.subs)
	avoid = m.l641MarkLocked(avoid) // HS2_L641_FIRSTJOIN (mconn_l641_firstjoin.go)
	m.mu.Unlock()
	defer m.l663Rescue()()
	m.openLight(avoid)
	m.mu.Lock()
	if len(m.subs) > n0 {
		s := m.subs[len(m.subs)-1]
		if !s.retired && !s.bulk.Load() {
			m.prefPrimary = s
			m.setPrimaryLocked()
			m.refreshLiteDualLocked()
			l511Stat.done.Add(1)
			m.tr.ev("l511: sub %d added, primary now", s.idx)
		}
	} else {
		l511Stat.failed.Add(1)
	}
	m.mu.Unlock()
	m.kickMgr()
}

func l511Line() string {
	if !l511On.Load() {
		return ""
	}
	return fmt.Sprintf(" · l511 idlemove sil %v opens %d done %d failed %d refused %d", l511Sil,
		l511Stat.opens.Load(), l511Stat.done.Load(), l511Stat.failed.Load(), l511Stat.refused.Load())
}
