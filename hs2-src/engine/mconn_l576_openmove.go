package engine

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// l576 HS2_L576_OPENMOVE (default off; Iran only, no wire change).
//
// Gate rc15p17, seven of eight Iran IPs cut: up to 2200 joins a run hung for
// 5 to 19 s and failed. A join's SYN waits for the link's writer
// (smux OpenStream, 30 s; the header write behind it has no limit at all). On
// a link gone dark with a full socket buffer the writer never returns, so the
// open ends only with the link's own death. Nothing looks at the link
// meanwhile, and the connection's lightOpening stays set: l511, the lite
// upgrade and the rescues all wait for it. b449e opens one more after 1 s,
// once, picked by the same rules.
// The dark link is picked although the open asks for a link heard lately
// (l480LiveMark): l517Pick first leaves out the Iran IP of the connection's
// live sub. With all others cut no heard link is left outside it, and
// l480LiveAvoid then drops its filter instead of refusing, so the step
// "succeeds" on a dark link and l517's last step never runs.
//
// With the key a join runs in its own goroutine and openNoLock watches the
// link. Once it is silent (l576Stuck: l478's bar) the open is given up and
// done again on a link heard within l480LiveFor on another Iran IP, at most
// l576Moves times. Rules:
//   - the new link is picked first; with none the open waits on, as today;
//   - while the connection has a live sub on a heard link, that sub's Iran IP
//     is left out too for the first l576Spare: another IP is better (l568). After
//     that, or once that sub's link is silent as well, another link of it
//     will do: a copy on a silent link is no copy. 31 of the 40 connections
//     that ended by their last sub's death in gate run BW6 had such an open
//     hanging for 15 s when the good IP's link closed, not silent before;
//   - an open still at its SYN has sent no header: given up, it closes its
//     stream without one and Kharej never hears of the connection. One already
//     writing its header is given up only as a plain join; if that comes
//     through after all it is added as a spare (l576Late): closing it would
//     drop what Kharej had put on it. So no destination is dialled twice;
//   - l576PerSec moves a second for the process; each replaces an open already
//     asked for, so the number of joins does not grow.
var l576On atomic.Bool

var l576Dbg = envBoolDefault("HS2_L576_DBG", false) // lab: a line per slow, failed or moved join

const (
	l576Moves = 2
	l576First = 100 * time.Millisecond // a healthy open takes microseconds
	l576Look  = 50 * time.Millisecond
	l576Spare = 2 * time.Second
	l576Again = 250 * time.Millisecond // no link to move to, or the bound: look again
	l576Rate  = 500
	l576Div   = 13 // or one for each l576Div open connections, when more (as l573PerSec)
)

func init() { l576On.Store(envBoolDefault("HS2_L576_OPENMOVE", false)) }

var l576Stat struct {
	stuck  atomic.Uint64 // opens found on a silent link
	moved  atomic.Uint64 // moves
	noLink atomic.Uint64 // looks without a link to move to
	held   atomic.Uint64 // looks refused by the rate bound
	won    atomic.Uint64 // moved opens that joined
	late   atomic.Uint64 // given-up joins that came through, added as spares
}

var l576Sec, l576N atomic.Int64

func l576LogPart() string {
	s := &l576Stat
	return fmt.Sprintf(" | l576 openmove %v stuck %d moved %d won %d nolink %d held %d late %d", l576On.Load(),
		s.stuck.Load(), s.moved.Load(), s.won.Load(), s.noLink.Load(), s.held.Load(), s.late.Load()) + l76LogPart()
}

func l576Take(sec int64) bool {
	if o := l576Sec.Load(); o != sec && l576Sec.CompareAndSwap(o, sec) {
		l576N.Store(0)
	}
	if l576N.Add(1) > max(l576Rate, mconnStat.open.Load()/l576Div) {
		l576Stat.held.Add(1)
		return false
	}
	return true
}

// l576Stuck: an open pending for pend waits on a silent link: nothing read for
// max(l478SilMin, 3 srtt) while a write went unanswered as long, or the open
// itself has waited as long (a blocked writer stamps no lastWr).
func l576Stuck(mtr *linkMeter, nowc int64, pend time.Duration) bool {
	if mtr == nil {
		return false
	}
	if l655Stuck(mtr) && pend >= l576First { // HS2_L655_TXSTUCK: it hears, but sends nothing
		l655Stat.open.Add(1)
		return true
	}
	th := max(l590StuckMin(), 3*time.Duration(mtr.rttMicros.Load())*time.Microsecond)
	rd, wr, ps := mtr.marks()
	if rd == 0 || time.Duration(nowc-rd) < th {
		return false
	}
	return pend >= th || wr > rd && time.Duration(nowc-ps) >= th
}

func l576Heard(mtr *linkMeter, nowc int64) bool {
	if mtr == nil || l655Stuck(mtr) {
		return false
	}
	rd := mtr.lastRd.Load()
	return rd != 0 && nowc-rd < l480LiveFor
}

// l576Try is one open on one link.
type l576Try struct {
	mu        sync.Mutex
	l         Link
	rel       func()
	t0        time.Time
	hdr       bool // the SYN is out, the header is being written
	done      bool // the result is in ch
	gone      bool // given up
	ch        chan struct{}
	st        stream // nil: failed
	plainJoin bool
	acked0    uint64 // تنها با ردپا (l627Try)
	role      byte   // the role its header carried (valid once ch is closed)
	h6        bool   // l76Role
}

// l576Start: OpenStream and the header in a goroutine of their own.
// hdr (nil: role) gives the role to write, once the stream is there (l76Role).
func (e *mconnEdge) l576Start(p mPlane, l Link, rel func(), role byte, hdr l76Role) *l576Try {
	t := &l576Try{l: l, rel: rel, t0: time.Now(), ch: make(chan struct{}), plainJoin: role == mconnRoleJoin, role: role}
	if role == mconnRoleFirst && mtraceOn && mtracePorts[int(e.port)] {
		st, _ := linkTCPStatsOf(l)
		t.acked0 = st.bytesAcked
		e.l627Cur.Store(t)
	}
	go func() {
		st, err := l.OpenStream()
		if err == nil {
			autoWinOffForStripe(e.lm, st) // HS2_SMUX_AUTOWIN (smux_autowin.go)
			dl76Mark(st)
			t.mu.Lock()
			gone := t.gone
			t.hdr = true
			t.mu.Unlock()
			if gone { // no header went out
				l590Stat.linger.Add(-1)
				st.Close()
				rel()
				return
			}
			if hdr != nil {
				t.role, t.h6 = hdr(l, st)
			}
			if _, err = st.Write(mconnHeader(e.port, e.id, t.role)); err == nil {
				if cs, ok := st.(*countedStream); ok && p == planeLight && role != mconnRoleFirst {
					cs.markCopy()
				}
			} else {
				st.Close()
			}
		}
		if err != nil {
			st = nil
		}
		t.mu.Lock()
		gone := t.gone
		if gone {
			l590Stat.linger.Add(-1)
		}
		t.st, t.done = st, true
		t.mu.Unlock()
		switch {
		case !gone:
			close(t.ch)
		case st == nil:
			rel()
		default:
			e.l576Late(p, st, l, rel)
		}
	}()
	return t
}

// giveUp: false: the open finished, or its header may be out and it is no
// plain join: keep waiting.
func (t *l576Try) giveUp() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done || t.hdr && !t.plainJoin {
		return false
	}
	t.gone = true
	l590Stat.linger.Add(1)
	return true
}

func (e *mconnEdge) l576Sub(p mPlane, st stream, l Link, rel func()) *mconnSub {
	return &mconnSub{stream: st, plane: p, release: rel, closeHS: l550CloseHSAtOpen(e.lm, l), hsLink: l, edge: e}
}

// l576Late: a given-up join whose header went out after all.
func (e *mconnEdge) l576Late(p mPlane, st stream, l Link, rel func()) {
	s := e.l576Sub(p, st, l, rel)
	s.plainJoin = true // a first or hedge open is never given up after its header
	m := e.b458MC.Load()
	if m == nil || !e.install(s) {
		st.Close()
		rel()
		return
	}
	m.mu.Lock()
	if m.ended || m.closing || m.mode != planeLight || m.wantBulk || m.handshaking || m.rawW.Load() {
		m.mu.Unlock()
		s.Close()
		return
	}
	l576Stat.late.Add(1)
	x := m.addSubLocked(s, l, false)
	m.sendCond.Broadcast()
	m.mu.Unlock()
	m.startSub(x)
}

// l576Pick: a link to move the open on dark to: heard lately, on another Iran
// IP, off the links of the connection's heard subs and, with apart, off their
// Iran IPs. held: there was one, but the rate bound refused.
func (e *mconnEdge) l576Pick(p mPlane, avoid []any, dark Link, apart, ack bool) (l Link, rel func(), ok, held bool) {
	off := map[string]bool{l508HostOf(dark): true}
	nowc := ctrlNow()
	var own []any
	if m := e.b458MC.Load(); m != nil {
		m.mu.Lock()
		for _, s := range m.subs {
			var mtr *linkMeter
			if sl, ok := s.key.(Link); ok {
				mtr = linkMeterOf(sl)
			}
			if mtr != nil && !s.dead && !s.retired && !l480LinkSilent(mtr, nowc) {
				own = append(own, avoidKey(s.key))
				if apart {
					off[pathHost(mtr.path)] = true
				}
			}
		}
		m.mu.Unlock()
	}
	var ackRef int64
	if ack {
		ackRef = l627AckRef(linkMeterOf(dark), nowc)
	}
	// HS2_L627_ACKDST: لینکی که می‌شنود ولی تأیید تازه ندارد
	skip := false
	live, same := false, false // same: l590, no other IP is heard: a link of the dark one read just now
	heard := func(ml *managedLink) bool { return ml.aliveCheap() && l576Heard(ml.mtr, nowc) }
	e.lm.mu.RLock()
	if l590Join.Load() && !slices.ContainsFunc(e.lm.links, func(ml *managedLink) bool {
		return heard(ml) && pathHost(mlPath(ml)) != l508HostOf(dark)
	}) {
		same = true
		off = map[string]bool{}
		heard = func(ml *managedLink) bool { return ml.aliveCheap() && ml.link != dark && l590Heard(ml.mtr, nowc) }
	}
	for _, ml := range e.lm.links {
		if heard(ml) && !off[pathHost(mlPath(ml))] && !slices.Contains(own, avoidKey(ml.link)) {
			if !l627AckOK(ml.mtr, ackRef) {
				skip = true
				continue
			}
			live = true
			break
		}
	}
	e.lm.mu.RUnlock()
	if skip && !live {
		l627Stat.ackSkip.Add(1)
	}
	if !live {
		return nil, nil, false, false
	}
	if !l576Take(time.Now().Unix()) {
		return nil, nil, false, true
	}
	av := slices.DeleteFunc(slices.Clone(avoid), func(a any) bool {
		switch a.(type) {
		case callStuckMark, rescueJoinMark: // "an unmarked link or none"
			return true
		}
		return false
	})
	av, _ = takeL517DivMark(av) // off holds the IPs that matter
	av = append(append(av, avoidKey(dark)), own...)
	e.lm.mu.RLock()
	for _, ml := range e.lm.links {
		if off[pathHost(mlPath(ml))] || same && !heard(ml) || !l627AckOK(ml.mtr, ackRef) {
			av = append(av, avoidKey(ml.link))
		}
	}
	e.lm.mu.RUnlock()
	l, rel, ok = e.lm.pickPlaneCall(p, l480WithLiveAlways(av))
	if !ok && l590Join.Load() { // a wish ("off that IP, unmarked, or none") is no reason to stay on a silent link
		l, rel, ok = e.lm.pickPlaneCall(p, l480WithLiveAlways(l590NoWish(av)))
	}
	if ok && !e.first && !l627MConnOK(l) { // l627: the first sub needs an exit that reads kindMConn
		rel()
		ok = false
	}
	if !ok {
		return nil, nil, false, false
	}
	if mtr := linkMeterOf(l); !l576Heard(mtr, ctrlNow()) || off[pathHost(mtr.path)] || !l627AckOK(mtr, ackRef) {
		rel()
		return nil, nil, false, false
	}
	if same {
		l590Stat.same.Add(1)
	}
	return l, rel, true, false
}

func l508HostOf(l Link) string {
	if mtr := linkMeterOf(l); mtr != nil {
		return pathHost(mtr.path)
	}
	return ""
}

// l576Open (openNoLock, key on): the open on l, moved when l goes silent.
// The sub is not installed yet. st nil: failed, every rel has run or will.
func (e *mconnEdge) l576Open(p mPlane, avoid []any, l Link, rel func(), roleOf func(Link) byte) (stream, Link, func()) {
	t := e.l576OpenTry(p, avoid, l, rel, roleOf, nil)
	if t == nil {
		return nil, nil, nil
	}
	return t.st, t.l, t.rel
}

// l576OpenTry is l576Open returning the try that opened (nil: failed).
func (e *mconnEdge) l576OpenTry(p mPlane, avoid []any, l Link, rel func(), roleOf func(Link) byte, hdr l76Role) *l576Try {
	t := e.l576Start(p, l, rel, roleOf(l), hdr)
	moves, seen, next := 0, false, l576First
	tm := time.NewTimer(next)
	defer tm.Stop()
	for {
		select {
		case <-t.ch:
			if t.st == nil {
				t.rel()
				return nil
			}
			if moves > 0 {
				l576Stat.won.Add(1)
			}
			return t
		case <-tm.C:
		case <-e.ctx.Done():
			if t.giveUp() {
				return nil
			}
			<-t.ch
			continue
		}
		if e.endedA.Load() && t.giveUp() {
			return nil
		}
		next = l576Look
		if mtr := linkMeterOf(t.l); moves < l576Moves && (l576Stuck(mtr, ctrlNow(), time.Since(t.t0)) || roleOf(t.l) == mconnRoleFirst && l98FirstStuck(mtr, ctrlNow(), time.Since(t.t0))) &&
			(l655Stuck(mtr) || l627First.Load() || roleOf(t.l) != mconnRoleFirst) { // l662: بی HS2_L627_FIRSTWAIT نخستین تنها از لینک نشان‌دار
			if !seen {
				seen = true
				l576Stat.stuck.Add(1)
			}
			next = l576Again
			nl, nrel, ok, held := e.l576Pick(p, avoid, t.l, time.Since(t.t0) < l576Spare,
				roleOf(t.l) == mconnRoleFirst && l627First.Load() && l627AckDst.Load())
			switch {
			case held: // counted in l576Take
			case !ok:
				l576Stat.noLink.Add(1)
			case !t.giveUp():
				nrel()
			default:
				if roleOf(t.l) == mconnRoleFirst {
					if l655Stuck(linkMeterOf(t.l)) {
						l655Stat.fMark.Add(1)
					} else {
						l655Stat.fSil.Add(1)
					}
				}
				if roleOf(t.l) == mconnRoleFirst {
					e.l627MoveLine(t, nl)
				}
				l576DbgLine(e, "moved", t.l, nl, time.Since(t.t0), "")
				avoid = append(slices.Clone(avoid), avoidKey(t.l))
				t = e.l576Start(p, nl, nrel, roleOf(nl), hdr)
				moves++
				seen = false
				l576Stat.moved.Add(1)
				next = l576First
			}
		}
		tm.Reset(next)
	}
}

// l576Pre (lab diagnostics): what the pool looked like at the pick.
func l576Pre(e *mconnEdge, l Link, avoid []any) string {
	if !l576Dbg {
		return ""
	}
	nowc := ctrlNow()
	host := l508HostOf(l)
	_, live := l480TakeLive(avoid)
	_, div := takeL517DivMark(avoid)
	heard, other := 0, map[string]int{}
	e.lm.mu.RLock()
	for _, ml := range e.lm.links {
		if ml.aliveCheap() && l576Heard(ml.mtr, nowc) {
			heard++
			other[pathHost(mlPath(ml))]++
		}
	}
	e.lm.mu.RUnlock()
	var subs []string
	if m := e.b458MC.Load(); m != nil {
		m.mu.Lock()
		for _, s := range m.subs {
			if mtr := dcMeterOf(s); mtr != nil {
				subs = append(subs, fmt.Sprintf("%s:%dms", pathHost(mtr.path), (nowc-mtr.lastRd.Load())/1e6))
			}
		}
		m.mu.Unlock()
	}
	rd := int64(-1)
	if mtr := linkMeterOf(l); mtr != nil {
		rd = (nowc - mtr.lastRd.Load()) / 1e6
	}
	return fmt.Sprintf("at pick: link %s read %dms ago, cut %v, live mark %v, div mark %v, heard links %d on %v, subs %v", host, rd, rescueCutKey(l), live, div != nil, heard, other, subs)
}

func l576DbgLine(e *mconnEdge, what string, l, to Link, d time.Duration, pre string) {
	if !l576Dbg {
		return
	}
	log.Printf("l576 dbg %x %s after %dms: %s -> %s %s", e.id&0xffffff, what, d.Milliseconds(), l508HostOf(l), l508HostOf(to), pre)
}
