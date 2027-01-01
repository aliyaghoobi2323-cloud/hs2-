package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l82 HS2_L82_OPENSHARE (default on, =0 off; both sides, no wire change): a second copy of a new
// connection's first bytes while the duplication budget is full.
//
// Production (tunnel 1, p80 probes): about 13 % of the new connections got a
// hedge. Connections hedged earlier keep doubling up to 32 KB/s as long as
// they live and fill liteBud's 5 %, so a new one starts on a raw first sub:
// one copy, and one PROBE_RTT or one lost segment on that link is 110-390 ms
// for its user. "b455 hedge: capped" never showed it: a raw connection does
// not reach hedgeStartLocked.
//
// With the key a new connection that liteBud refuses may take a grant from a
// share of its own. It then opens as an uncapped one does (records first sub
// and a hedge sub), but only its first l82Conn bytes each way are doubled.
// Past them it sends one copy and Iran closes the sub that is not the primary
// (CLOSE-REQ), which ends the exit's copies too.
//
// Bounds, each of them hard:
//   - a connection: l82Conn each way, and what the exit sends until it reads
//     the CLOSE-REQ;
//   - the process: a grant charges 2 x l82Conn in advance, used or not, and
//     copies past it are charged as they come. The charges of the last
//     mLiteCapWindow seconds stay within l82Permille of all bytes, those of a
//     second within l82KBps. More connections get a smaller part of them, not
//     more bytes.
//
// Past its bound the connection has one records sub, and unlike a raw one it
// lives through the death of that sub's link only by HS2_MCONN_RESCUE_RST
// (TestL82LinkDeath: 12 of 100 lost without it, 0 with it, 0 raw): no grant
// where that key is off on either side.
//
// The copies are not counted in liteBud, so old connections lose nothing.
// The exit has the same share for one thing: the replay of a response's first
// bytes on a hedge sub that came late, when its own liteBud is full.
var (
	l82On       atomic.Bool
	l82Conn     = uint64(envIntDefault("HS2_L82_CONN_KB", 4)) << 10
	l82Permille = int64(envIntDefault("HS2_L82_PERMILLE", 15))
	l82KBps     = int64(envIntDefault("HS2_L82_KBPS", 1024))
)

func init() {
	l82On.Store(envBoolDefault("HS2_L82_OPENSHARE", true))
	go func() {
		for range time.Tick(time.Minute) {
			l82Log()
		}
	}()
}

// l82Stat: the first subs of light connections by the copy they start with,
// and the share's own bytes.
var l82Stat struct {
	normal  atomic.Uint64 // liteBud open: hedged as before
	granted atomic.Uint64 // hedged from the share
	offKey  atomic.Uint64 // one copy: liteBud full, the key is off
	pct     atomic.Uint64 // one copy: the share's part of all bytes is used up
	rate    atomic.Uint64 // one copy: the share's bytes of this second are used up
	peer    atomic.Uint64 // one copy: the exit reads no hedge or no RESCUE_RST, or that key is off here
	failed  atomic.Uint64 // granted, but no hedge sub opened (no pick slot, no other link)
	up      atomic.Uint64 // copies sent by granted connections
	down    atomic.Uint64 // copies received by them
	replay  atomic.Uint64 // the exit's replays from the share
	noRep   atomic.Uint64 // exit: replays the share refused too
	closed  atomic.Uint64 // second subs closed at the connection's bound
	call    atomic.Uint64 // granted connections that became calls: call rules from there
}

// l82Share: what was charged, by unix second (mu: grants are a few hundred a
// second at most, and two at once must not both take the last one).
type l82Share struct {
	mu    sync.Mutex
	slots [8]struct{ sec, n int64 }
}

var l82Bud l82Share

func (b *l82Share) addLocked(now, n int64) {
	s := &b.slots[now&7]
	if s.sec != now {
		s.sec, s.n = now, 0
	}
	s.n += n
}

// take charges n if both bounds allow it; else the counter to blame.
func (b *l82Share) take(now, n int64) *atomic.Uint64 {
	all := liteBud.total(now)
	b.mu.Lock()
	defer b.mu.Unlock()
	var sum, sec int64
	for i := range b.slots {
		s := &b.slots[i]
		if s.sec > now-mLiteCapWindow && s.sec <= now {
			sum += s.n
		}
		if s.sec == now {
			sec = s.n
		}
	}
	if (sum+n)*1000 > max(int64(all)*l82Permille, l98Floor*1000) {
		return &l82Stat.pct
	}
	if sec+n > l82KBps<<10 {
		return &l82Stat.rate
	}
	b.addLocked(now, n)
	return nil
}

// total: all bytes of the last mLiteCapWindow seconds.
func (b *liteBudget) total(now int64) (all uint64) {
	for i := range b.slots {
		s := &b.slots[i]
		if sec := s.sec.Load(); sec > now-int64(mLiteCapWindow) && sec <= now {
			all += s.all.Load()
		}
	}
	return all
}

// l82FirstRole: firstRole, and a grant for a connection that liteBud leaves
// with one raw copy.
func (e *mconnEdge) l82FirstRole(raw bool, l Link, st stream) (byte, bool) {
	role, h6 := firstRole(raw, l, st)
	if !liteHedge || h6 {
		return role, h6
	}
	if role == mconnRoleFirst {
		l82Stat.normal.Add(1)
		return role, h6
	}
	why := &l82Stat.offKey
	switch {
	case e.l82.Load(): // the open moved to another link: one grant
		why = nil
	case !l82On.Load():
	case !rescueRstOn.Load() || !rstLinkOK(l) || !hedgeLinkOK(l):
		why = &l82Stat.peer
	default:
		why = l82Bud.take(time.Now().Unix(), int64(2*l82Conn))
	}
	if why != nil {
		why.Add(1)
		return role, h6
	}
	if !e.l82.Swap(true) {
		l82Stat.granted.Add(1)
	}
	return mconnRoleFirst, false
}

// l82Granted: the connection of this first sub has a grant.
func (s *mconnSub) l82Granted() bool { return s.edge != nil && s.edge.l82.Load() && !s.raw }

func l82SubGranted(rw mSub) bool {
	s, ok := rw.(interface{ l82Granted() bool })
	return ok && s.l82Granted()
}

// l82Spend: n copied bytes of a granted connection; past its advance they are
// charged now.
func (m *mConn) l82Spend(n int, c *atomic.Uint64) {
	c.Add(uint64(n))
	used := m.l82Used.Add(int64(n))
	if over := min(used-int64(2*l82Conn), int64(n)); over > 0 {
		now := time.Now().Unix()
		l82Bud.mu.Lock()
		l82Bud.addLocked(now, over)
		l82Bud.mu.Unlock()
	}
}

// l82RxDup (deliver, under m.r.mu): a copy of bytes already read came in;
// past the bound the manager is woken once to close the second sub.
func (m *mConn) l82RxDup(n int) {
	if !m.l82.Load() {
		return
	}
	m.l82Spend(n, &l82Stat.down)
	if m.r.next > l82Conn && !m.l82Kick.Swap(true) {
		m.kickMgr()
	}
}

// l82OverLocked (m.mu held): a granted connection moved its bound.
func (m *mConn) l82OverLocked() bool {
	if m.sendOff > l82Conn {
		return true
	}
	m.r.mu.Lock()
	defer m.r.mu.Unlock()
	return m.r.next > l82Conn
}

func (r *mrecv) total() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next
}

// l82OneCopyLocked (hedge3OneCopyLocked; m.l82): one copy from the bound on,
// on a primary whose link sends.
func (m *mConn) l82OneCopyLocked() bool {
	if m.callOn || m.callUp || !m.l82OverLocked() {
		return false
	}
	if p := m.primary.Load(); p == nil || p.dead || b262DarkLocked(p) {
		return false
	}
	if !m.l82Kick.Swap(true) {
		m.kickMgr()
	}
	return true
}

// l82TickLocked (the Iran lite tick; s a live sub, p the primary): closed: s
// was given up; again: look again after that long.
func (m *mConn) l82TickLocked(s, p *msub, now time.Time) (closed bool, again time.Duration) {
	if !m.l82.Load() || s == p || s.retired {
		return false, 0
	}
	if m.callOn || m.callUp {
		l82Stat.call.Add(1)
		m.l82.Store(false)
		return false, 0
	}
	if !m.l82OverLocked() {
		return false, 0
	}
	const look = 50 * time.Millisecond
	if p == nil || p.dead || b262DarkLocked(p) || len(s.q) > 0 || s.cur != nil || m.handshaking || m.l568ShakyLocked(p, now) {
		return false, look
	}
	if m.r.total() == 0 { // no answer yet: both paths stay
		return false, 4 * look
	}
	if !mconnCloseHS.Load() || !subCloseHS(s.rw) { // the exit's flag is learned after the open
		return false, look
	}
	m.closeReqLocked(s)
	m.l82.Store(false) // from here on an ordinary lite connection with one sub
	m.h3 = false
	l82Stat.closed.Add(1)
	m.tr.ev("l82: second sub %d closed at the share's bound", s.idx)
	return true, 0
}

// l82ReplayOK (earlyReplayLocked, liteBud full): n replayed bytes may still go.
func (m *mConn) l82ReplayOK(now time.Time, n int) bool {
	if m.iran {
		return m.l82.Load()
	}
	if !l82On.Load() {
		return false
	}
	if l82Bud.take(now.Unix(), int64(n)) != nil {
		l82Stat.noRep.Add(1)
		return false
	}
	return true
}

var l82Last [13]uint64 // l82Log only

// l82Log: the last minute, both sides.
func l82Log() {
	s := &l82Stat
	var d [len(l82Last)]uint64
	sum := uint64(0)
	for i, c := range []*atomic.Uint64{&s.normal, &s.granted, &s.offKey, &s.pct, &s.rate, &s.peer, &s.failed, &s.up, &s.down, &s.replay, &s.noRep, &s.closed, &s.call} {
		v := c.Load()
		d[i], l82Last[i] = v-l82Last[i], v
		sum += d[i]
	}
	if sum == 0 {
		return
	}
	all := max(1, liteBud.total(time.Now().Unix())/mLiteCapWindow)
	log.Printf("l82 openshare %v 60s: new conns %d, two copies %d + share %d | one copy: key off %d, share part %d, share rate %d, old exit %d | no hedge sub %d | copies up %dKB down %dKB replay %dKB (refused %d), %.2f%% of %dKB/s | closed at bound %d, calls %d",
		l82On.Load(), d[0]+d[1]+d[2]+d[3]+d[4]+d[5], d[0], d[1], d[2], d[3], d[4], d[5], d[6], d[7]>>10, d[8]>>10, d[9]>>10, d[10],
		float64(d[7]+d[8]+d[9])/60*100/float64(all), all>>10, d[11], d[12])
}
