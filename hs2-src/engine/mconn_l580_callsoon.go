package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l580 HS2_L580_CALLSOON (default on since rc15p18; Iran only, no wire change).
//
// A call whose upgrade the duplication budget refused rides one raw sub. When
// its Iran IP goes dark nothing but the er92 watch looks at it, and that one
// judges whole paths: a link counts as silent only after rescueSilence and
// rescuePend (1.5 s each, from the last read and the first write after it),
// 80 % of the path's links must be silent at one 250 ms tick, a quiet link
// counting as alive. Lab l577 D6/D7: RESCUE 2.4 s after the cut, the call
// silent until then.
//
// With the key such a connection is watched by its own link: call-like bytes
// both ways in two samples running (rawTick, one a second) register it; every
// l580Poll its link is judged, once for all calls on it. RESCUE goes when the
// link read nothing for max(l580After, 3 x srtt) with a write of this call
// pending for as long, and a link of another Iran IP read within l580Alt (a
// jump of the whole network, or a stall of this process, moves nothing). The
// rate bound is l573Take's.
var l580On atomic.Bool

var l580After = 500 * time.Millisecond // HS2_L580_MS

const (
	l580Poll = 50 * time.Millisecond
	l580Max  = 1500 * time.Millisecond // 3 x srtt at most: the er92 watch acts there
	l580Alt  = 250 * time.Millisecond
	l580Hold = 5 * time.Second // a call stays one this long after its last call-like sample
	l580Back = time.Second     // the left link read again this soon: the rescue was needless
)

func init() {
	l580After = time.Duration(envIntDef("HS2_L580_MS", 500)) * time.Millisecond
	l580On.Store(envBoolDefault("HS2_L580_CALLSOON", true))
	if l580On.Load() {
		log.Printf("l580 callsoon: on, after %v", l580After)
	}
}

var l580Stat struct {
	seen     atomic.Uint64 // calls registered
	rescued  atomic.Uint64
	needless atomic.Uint64 // of them: the old link read again within l580Back
	noAlt    atomic.Uint64 // looks held: no other Iran IP was heard just now
	heard    atomic.Uint64 // looks held: the kernel still gets packets on the link (l589)
	stall    atomic.Uint64 // ticks skipped: the process itself was late
}

// l580State is embedded in mConn (under m.mu).
type l580State struct {
	l580T          time.Time
	l580Tx, l580Rx uint64
	l580Prev       float64
	l580Streak     int
	l580At         time.Time // last call-like sample
}

var (
	l580Calls sync.Map // *mConn: raw calls
	l580Once  sync.Once
	// l580Hook: tests replace the link check.
	l580Hook atomic.Pointer[func(*msub) bool]
)

// l580NoteLocked (rawTick, m.sendOff fresh): one sample.
func (m *mConn) l580NoteLocked(now time.Time, rx uint64) {
	if !l580On.Load() || !m.rscCap {
		return
	}
	t, tx0, rx0 := m.l580T, m.l580Tx, m.l580Rx
	m.l580T, m.l580Tx, m.l580Rx = now, m.sendOff, rx
	if t.IsZero() || !callLikeSample(m.sendOff-tx0, rx-rx0, now.Sub(t), &m.l580Prev, &m.l580Streak) {
		return
	}
	m.l580At = now
	if _, ok := l580Calls.LoadOrStore(m, struct{}{}); !ok {
		l580Stat.seen.Add(1)
		l580Once.Do(func() { go l580Watch() })
	}
}

func l580Watch() {
	last, logAt, logN := time.Now(), time.Now(), uint64(0)
	for now := range time.Tick(l580Poll) {
		now = time.Now()
		late := now.Sub(last) > 3*l580Poll
		last = now
		if late { // our own readers may be as late as this tick
			l580Stat.stall.Add(1)
			continue
		}
		l580Tick(now)
		s := &l580Stat
		if n := s.rescued.Load() + s.noAlt.Load() + s.heard.Load(); n != logN && now.Sub(logAt) >= 10*time.Second {
			logAt, logN = now, n
			log.Printf("l580 callsoon: calls watched %d, rescued %d, needless %d (old link read again within %v), held with no other IP heard %d, held while packets still come %d, late ticks %d",
				s.seen.Load(), s.rescued.Load(), s.needless.Load(), l580Back, s.noAlt.Load(), s.heard.Load(), s.stall.Load())
		}
	}
}

// l580Tick looks at every registered call.
func l580Tick(now time.Time) {
	nowc := ctrlNow()
	dark := map[any]bool{} // links judged this tick
	l580Calls.Range(func(k, _ any) bool {
		m := k.(*mConn)
		m.mu.Lock()
		if m.ended || m.closing || m.raw1 == nil || !m.rawW.Load() || now.Sub(m.l580At) > l580Hold {
			m.mu.Unlock()
			l580Calls.Delete(m)
			return true
		}
		s := m.raw1
		m.mu.Unlock() // the link's look takes the LinkManager's lock
		d, ok := dark[s.key]
		if !ok {
			d = l580Dark(s, nowc)
			dark[s.key] = d
		}
		if !d {
			return true
		}
		m.mu.Lock()
		if !m.rescueEligibleLocked(now) || !m.l580WroteLocked(s) || !l573Take(now) {
			m.mu.Unlock()
			return true
		}
		m.lightOpening = true
		m.tr.ev("l580: call, link silent with writes pending: RESCUE now")
		m.mu.Unlock()
		l580Stat.rescued.Add(1)
		if mtr := dcMeterOf(s); mtr != nil {
			m.l589Trace(s, mtr)
			rd := mtr.lastRd.Load()
			time.AfterFunc(l580Back, func() {
				if mtr.lastRd.Load() != rd {
					l580Stat.needless.Add(1)
				}
			})
		}
		go m.rescueStart()
		return true
	})
}

// l580WroteLocked: the call itself waits for an answer: it wrote after the
// link's last read.
func (m *mConn) l580WroteLocked(s *msub) bool {
	mtr := dcMeterOf(s)
	return mtr == nil || m.ring.last.Load() > monoNano(time.Now())-(ctrlNow()-mtr.lastRd.Load())
}

// l580Dark: s's link is silent for this call's purpose.
func l580Dark(s *msub, nowc int64) bool {
	if h := l580Hook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	quiet := l580Quiet(mtr, nowc)
	if quiet < l580After {
		return false
	}
	ms, ok := s.rw.(*mconnSub)
	l, okl := s.key.(Link)
	if !ok || !okl || ms.edge == nil || ms.edge.lm == nil {
		return false
	}
	if ts, ok := linkTCPStatsOf(l); ok && (quiet < min(3*time.Duration(ts.rttUs)*time.Microsecond, l580Max) || l589Hold(ts, quiet)) {
		return false
	}
	if !ms.edge.lm.l580Alt(pathHost(mtr.path), nowc) {
		l580Stat.noAlt.Add(1)
		return false
	}
	return true
}

// l580Quiet: how long the link has read nothing with a write pending (0: it
// owes no answer).
func l580Quiet(mtr *linkMeter, nowc int64) time.Duration {
	rd, wr, ps := mtr.lastRd.Load(), mtr.lastWr.Load(), mtr.pendSince.Load()
	if rd == 0 || wr <= rd {
		return 0
	}
	return time.Duration(min(nowc-rd, nowc-ps))
}

// l580Alt: a link of another Iran IP read just now.
func (m *LinkManager) l580Alt(host string, nowc int64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if ml.mtr != nil && ml.link.Alive() && pathHost(mlPath(ml)) != host {
			if rd := ml.mtr.lastRd.Load(); rd != 0 && time.Duration(nowc-rd) <= l580Alt {
				return true
			}
		}
	}
	return false
}
