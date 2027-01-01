package engine

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_L102_UPGMOVE: a connection whose first link freezes in the middle of its
// upgrade (raw bytes -> records, 1.3 to 1.8 s after its start) moves to another
// link, on every kind of link. Before, every rescue refused it ("handshaking")
// and it ended with the link, 12 to 22 s later (steps 97 and 97b).
//
// The move itself is that of split links (mconn_splithalf.go): RESCUE on a sub
// of another link, both ends resend from their raw rings by offset. An older
// exit would call that RESCUE a protocol error, so an exit that takes it says
// so (capExtUpgMove) and Iran asks only such an exit. The exit decides nothing.
//
// A connection that is still raw leaves a frozen link too, with the ordinary
// RESCUE (l102MoveRaw): held back from its upgrade it came into the same state.
//
// Iran finds the frozen link on its own socket, l102Tick apart, and looks only
// at links that owe an answer for l102Nudge: bytes out, two timeouts in a row, no ack at all for
// 1 s (4 round trips). When either direction of a link drops everything no ack
// comes back, so this side sees both. With nothing out it asks the exit for a
// stats record, so that there is something to ack (l102Nudge).
//
// A path that pauses and comes back looks the same for a while, and after it
// a link waits for its next retransmission, up to as long as the pause was,
// while others hear already. So the last retransmission counts only when
// another link had heard shortly before it and one heard after it.
//
// The link is not closed and keeps its place in the pool; its connections of
// records have their own rules.
var l102On atomic.Bool

func init() { l102On.Store(envBoolDefault("HS2_L102_UPGMOVE", false)) }

// capExtUpgMove: ext bit 22 (owner table: caps_ext.go).
const capExtUpgMove uint32 = 1 << 22

const (
	l102Tick  = 100 * time.Millisecond
	l102Heard = 600 * time.Millisecond // another link had heard this long before the retransmission
	l102Nudge = 300 * time.Millisecond // nothing out and nothing heard for this long: ask for something
	l102Sweep = 300 * time.Millisecond // between two looks at every raw connection while a link is frozen
	l102Keep  = 4 * time.Second        // a raw ring after its last byte, once records are written
)

var l102Stat struct {
	ups, frozen, held, nudge          atomic.Uint64 // upgrades watched, links found frozen, verdicts held back, nudges
	sec, lines                        atomic.Int64
	asked, old, limited, dataOut, raw atomic.Uint64 // moves begun, not: older exit, not now: rate bound; moves with our raw bytes unread; still raw
}

func l102LogPart() string {
	s := &l102Stat
	if !l102On.Load() {
		return ""
	}
	h := &splitHalfStat
	return fmt.Sprintf(" · l102 upgmove on: upgrades %d frozen links %d held %d nudged %d · moved %d (up tail %d) raw %d oldexit %d limited %d · done %d fresh %d not %d served %d nak %d writer %d",
		s.ups.Load(), s.frozen.Load(), s.held.Load(), s.nudge.Load(), s.asked.Load(), s.dataOut.Load(), s.raw.Load(), s.old.Load(), s.limited.Load(),
		h.hs.Load(), h.hsOpen.Load(), h.hsNo.Load(), h.served.Load(), h.servedNak.Load(), h.servedRe.Load()) + l102HoldLogPart() + l102RstLogPart()
}

func l102InfoExt() uint32 {
	if l102On.Load() && mconnOn.Load() && mconnLite.Load() && rescueOn.Load() {
		return capExtUpgMove
	}
	return 0
}

var l102PeerHook atomic.Pointer[func(*msub) bool] // tests

// l102PeerOK: s's link's peer announced capExtUpgMove.
func l102PeerOK(s *msub) bool {
	if h := l102PeerHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	pi := mtr.peerInfo.Load()
	return pi != nil && pi.Ext&capExtUpgMove != 0
}

// l102Link: s is the first sub of a connection that may move in its upgrade.
func l102Link(s *msub) bool { return l102On.Load() && s != nil && l102PeerOK(s) }

var (
	l102Ups    sync.Map // *mConn (Iran) -> struct{}: the upgrades under way
	l102UpsN   atomic.Int64
	l102Frozen atomic.Pointer[map[any]bool] // the links found frozen at the last look (nil: none)
)

func l102FrozenHas(k any) bool {
	p := l102Frozen.Load()
	return p != nil && (*p)[k]
}

// l102Avoid: avoid and the frozen links.
func l102Avoid(avoid []any) []any {
	if p := l102Frozen.Load(); p != nil {
		for k := range *p {
			avoid = append(avoid, avoidKey(k))
		}
	}
	return avoid
}

// l102Add (Iran, upgradeRawPlane, m.mu held).
func (m *mConn) l102Add() {
	if !l102On.Load() || !m.rscCap {
		return
	}
	if _, was := l102Ups.LoadOrStore(m, struct{}{}); !was {
		l102UpsN.Add(1)
		l102Stat.ups.Add(1)
	}
}

func l102Del(m *mConn) {
	if _, ok := l102Ups.LoadAndDelete(m); ok {
		l102UpsN.Add(-1)
	}
}

// l102KeepLocked (the sweeper, wmu held): the raw ring may still be asked for.
// The reader of an Iran that has all of the exit's raw bytes is off raw while
// its own last ones may be lost, so both ends keep it the same time.
func (m *mConn) l102RingKeep(now time.Time) bool {
	last := m.ring.last.Load() // first: raw1 was set before anything was written on it
	return last != 0 && monoNano(now)-last <= int64(l102Keep) && !m.rawW.Load() && m.raw1 != nil && l102Link(m.raw1)
}

// l102OverLocked: nothing of the upgrade is left that a move could save.
func (m *mConn) l102OverLocked(now time.Time) bool {
	if m.ended || m.closing || m.raw1 == nil || m.raw1.dead || m.rscPhase == 2 {
		return true
	}
	return m.rscPhase == 0 && !m.splitHs && !m.handshaking && !m.rawR.Load() && monoNano(now)-m.ring.last.Load() > int64(l102Keep)
}

// l102LinkSt is one link between two looks.
type l102LinkSt struct {
	half   splitHalfSt
	back   uint8
	retx   int64 // when its backoff last rose
	fair   bool  // ... and another link had heard just before
	frozen bool
	held   bool
	nudged int64
	seen   int64
}

// look: true while the link is frozen. other: when another link last heard.
func (s *l102LinkSt) look(st tcpStat, other, now int64) bool {
	since := s.half.step(st, now)
	if st.backoff > s.back {
		s.retx, s.fair = now, time.Duration(now-other) <= l102Heard
	}
	s.back = st.backoff
	if since == 0 {
		s.frozen, s.held = false, false
		return false
	}
	rtt := time.Duration(st.rttUs) * time.Microsecond
	if !s.fair || other <= s.retx || time.Duration(now-s.retx) < max(splitHalfWarm, rtt*3/2) {
		if !s.held {
			s.held = true
			l102Stat.held.Add(1)
		}
		return s.frozen // a verdict given stands until an ack comes
	}
	if !s.frozen {
		s.frozen = true
		l102Stat.frozen.Add(1)
	}
	return true
}

// l102Watch runs beside rescueWatch.
func (m *LinkManager) l102Watch(ctx context.Context) {
	if !l102On.Load() {
		return
	}
	t := time.NewTicker(l102Tick)
	defer t.Stop()
	w := l102Watcher{state: map[Link]*l102LinkSt{}, clean: map[Link]int64{}, last: ctrlNow()}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := ctrlNow()
		if time.Duration(now-w.last) > 3*l102Tick { // this process stood still: the looks before say nothing
			clear(w.state)
		}
		w.last = now
		w.look(m, now)
	}
}

type l102Watcher struct {
	state map[Link]*l102LinkSt
	clean map[Link]int64 // when nothing was seen unacknowledged on it
	last  int64
	swept int64
}

type l102Cand struct {
	l      Link
	ps     int64 // unanswered since (0: nothing is)
	rd     int64
	wr     int64
	overdu bool // an upgrade waits for the exit's raw bytes on it
}

func (w *l102Watcher) look(m *LinkManager, now int64) {
	wall := time.Now()
	var want map[any]bool // the links of upgrades; true: the exit's raw bytes are overdue
	var ups []*mConn
	if l102UpsN.Load() > 0 {
		want = map[any]bool{}
		l102Ups.Range(func(k, _ any) bool {
			c := k.(*mConn)
			c.mu.Lock()
			over := c.l102OverLocked(wall)
			if !over {
				late := c.rawR.Load() && wall.Sub(c.hsStart) >= l102Nudge
				want[c.raw1.key] = want[c.raw1.key] || late
				if late && c.handshaking { // the answer to the UPGRADE comes on another link
					for _, s := range c.subs {
						if !s.dead && s != c.raw1 {
							want[s.key] = true
						}
					}
				}
			}
			c.mu.Unlock()
			if over {
				l102Del(c)
			} else {
				ups = append(ups, c)
			}
			return true
		})
	}
	// Only a link that owes an answer is asked for its TCP_INFO. top, next: the
	// latest two that heard; "another" is the first that is not the one looked at.
	var top, next int64
	var topL Link
	var cands []l102Cand
	m.mu.RLock()
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.link.Alive() {
			continue
		}
		rd, wr, ps := ml.mtr.marks()
		if rd > top {
			top, next, topL = rd, top, ml.link
		} else if rd > next {
			next = rd
		}
		if wr <= rd || time.Duration(now-ps) < l102Nudge {
			ps = 0
		}
		late, up := want[ml.link]
		// What the other side sent after our last write answers nothing when only
		// our direction (or its acks) is gone: one look after each last write.
		_, frz := w.state[ml.link]
		if ps != 0 || up || frz || wr > w.clean[ml.link] && time.Duration(now-wr) >= l102Nudge {
			cands = append(cands, l102Cand{ml.link, ps, rd, wr, late})
		}
	}
	links := len(m.links)
	m.mu.RUnlock()
	var frozen map[any]bool
	fresh := false
	for i := range cands {
		c := &cands[i]
		st, ok := linkTCPStatsOf(c.l)
		if !ok {
			continue
		}
		if st.unacked == 0 {
			w.clean[c.l] = now
		}
		s := w.state[c.l]
		if s == nil {
			s = &l102LinkSt{}
			if c.ps != 0 && st.unacked > 0 { // what was written at ps is out, and no ack came since
				s.half = splitHalfSt{seen: true, acked: st.bytesAcked, at: max(c.ps, now-int64(st.lastAck))}
			}
			s.back = st.backoff
			w.state[c.l] = s
		}
		if st.unacked > 0 || c.ps != 0 || c.overdu {
			s.seen = now // else it leaves the map below
		}
		other := top
		if c.l == topL {
			other = next
		}
		was := s.frozen
		if s.look(st, other, now) {
			if !was {
				fresh = true
				l102Note(c.l, st, now)
			}
			if frozen == nil {
				frozen = map[any]bool{}
			}
			frozen[c.l] = true
		} else if (c.ps != 0 || c.overdu) && st.unacked == 0 && st.lastAck > l102Nudge && s.nudged != c.rd+1 {
			s.nudged = c.rd + 1 // once until it hears again
			l102Stat.nudge.Add(1)
			pollStats(linkMeterOf(c.l))
		}
	}
	for l, s := range w.state {
		if s.seen != now {
			delete(w.state, l)
		}
	}
	if n := len(w.clean); n > 64 && n > 4*links {
		clear(w.clean) // links long gone; the others are looked at once more
	}
	if frozen == nil {
		l102Frozen.Store(nil)
		return
	}
	l102Frozen.Store(&frozen)
	for _, c := range ups {
		if !l102Move(c, frozen, wall) {
			return
		}
	}
	if !fresh && time.Duration(now-w.swept) < l102Sweep {
		return
	}
	w.swept = now
	rescueConns.Range(func(k, _ any) bool {
		c := k.(*mConn)
		return !c.iran || !c.rawW.Load() || l102MoveRaw(c, frozen, wall)
	})
}

// l102MoveRaw: m is still raw, both ways: the ordinary RESCUE, which any exit
// knows. The rules before this one (l573, l597) want a link of another address
// that hears, or nothing received yet; l619 then held the upgrade for 3 s and
// let it go over the dead link. false: the rate bound is reached.
func l102MoveRaw(m *mConn, set map[any]bool, now time.Time) bool {
	m.mu.Lock()
	ok := m.raw1 != nil && set[m.raw1.key] && !now.Before(m.lightRetryAt) && m.rescueEligibleLocked(now)
	if !ok {
		m.mu.Unlock()
		return true
	}
	if !l573Take(now) {
		m.mu.Unlock()
		l102Stat.limited.Add(1)
		return false
	}
	m.lightOpening = true
	m.tr.ev("l102: link frozen: RESCUE")
	m.mu.Unlock()
	l102Stat.raw.Add(1)
	go m.rescueStart()
	return true
}

// l102Note: one line for a link found frozen, at most one a second and 8 more.
func l102Note(l Link, st tcpStat, now int64) {
	s := &l102Stat
	if sec := now / int64(time.Second); s.sec.Swap(sec) != sec {
		s.lines.Store(0)
	}
	if s.lines.Add(1) > 8 {
		return
	}
	port, path := 0, ""
	if mtr := linkMeterOf(l); mtr != nil {
		path = mtr.path
		if mtr.l488Tcp != nil {
			if a, ok := mtr.l488Tcp.RemoteAddr().(*net.TCPAddr); ok {
				port = a.Port
			}
		}
	}
	log.Printf("l102: link %s port %d: no ack for %v, %d segments out, backoff %d: its upgrades leave it", path, port,
		st.lastAck.Round(time.Millisecond), st.unacked, st.backoff)
}

// l102JoinFrozenLocked: the first sub is well, but the upgrade was asked (or
// answered) on a link that froze: it would wait for that link's death.
func (m *mConn) l102JoinFrozenLocked(set map[any]bool) bool {
	n := 0
	for _, s := range m.subs {
		if s == m.raw1 || s.dead || s.retired {
			continue
		}
		if !set[s.key] {
			return false
		}
		n++
	}
	return m.handshaking && n > 0
}

// l102Move moves m when its first sub, or the sub its RESCUE went on, is on a
// link of set. false: the rate bound is reached, the next look goes on.
func l102Move(m *mConn, set map[any]bool, now time.Time) bool {
	m.mu.Lock()
	m.rescueRetrySilentLocked(set)
	ok := !m.rawW.Load() && m.rscCap && m.rscPhase == 0 && !m.splitHs && m.raw1 != nil && !m.raw1.dead && !m.ended && !m.closing && (set[m.raw1.key] || m.l102JoinFrozenLocked(set))
	if ok && !l102PeerOK(m.raw1) {
		m.mu.Unlock()
		l102Stat.old.Add(1)
		l102Del(m)
		return true
	}
	if ok && !l573Take(now) {
		m.mu.Unlock()
		l102Stat.limited.Add(1)
		return false
	}
	if ok {
		m.splitHs = true
		if !m.rawR.Load() {
			l102Stat.dataOut.Add(1)
		}
	}
	m.mu.Unlock()
	if ok {
		l102Stat.asked.Add(1)
		go m.splitHsRescue()
	}
	return true
}
