package engine

import (
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l587 HS2_L587_IDLECLOSE (default on since rc15p19, both sides).
//
// The exit's LB rebalance closed an idle reverse link on its own word: users
// == 0 there, while Iran, half a round trip away, was placing a new user on
// that link. The open went into a closed socket and the user's connection
// ended (gate l585 C2: exit slot 184 closed at 09:17:04.077, Iran's open at
// 04.110, the link gone at 04.117). Every other close of an idle link is
// Iran's own (retire, degraded drain, slots back): Iran takes the link out of
// the pool under the lock its picks hold, so nothing can land on it.
//
// Exit half: the rebalance asks first. The question is a stats record nobody
// polled for with statsFlagGoing set, on the kindStats stream Iran keeps open
// on every link. Iran, under the pool's lock, takes the link out of every
// pick and answers l587Ack in place of a poll's sequence number, or l587Nack
// when a user is on it or it is one of the last. The answer is Iran's own
// count under the lock, so it needs no quiet time after it: no user is on the
// link and none can come. No answer in l587AckWait, or a user on the exit's
// side: the link stays, and Iran takes it back after l587GoFor. The question
// is asked only of an Iran that announced capExtIdleGo; an older one never
// sees it and the link closes as before (telling it nothing and waiting would
// change nothing: it would go on placing users there).
//
// Iran half (any exit, also for a link that dies by itself): a raw connection
// at most l587Age old that read nothing and whose link ended is sent again
// through RESCUE at once (role 4), when the ring holds every byte it wrote.
// The exit opens it only when it does not know the id; an id that ended there
// is refused by its tombstone (l502, l577), so the destination is dialled
// once. The link's end is told from the destination's: a stream's FIN is
// io.EOF, a session's end never is (smux fx170).
var l587On atomic.Bool

const (
	capExtIdleGo   uint32 = 1 << 20
	statsFlagGoing        = 1 << 3 // exit -> edge: may I close this link?

	l587Ack  uint32 = 0xffffffff // edge -> exit, in place of a poll's seq
	l587Nack uint32 = 0xfffffffe
)

var (
	l587AckWait = 3 * time.Second
	l587GoFor   = 10 * time.Second // Iran takes a link back that did not close; > l587AckWait
	l587Age     = 2 * time.Second
)

func init() {
	l587On.Store(envBoolDefault("HS2_L587_IDLECLOSE", true))
	l587Age = time.Duration(envIntDef("HS2_L587_AGE_MS", 2000)) * time.Millisecond
	if l587On.Load() {
		log.Printf("l587 idleclose: on")
	}
}

func l587InfoExt() uint32 {
	if l587On.Load() {
		return capExtIdleGo
	}
	return 0
}

var l587Stat struct {
	asked, closed, nack, silent, late, old atomic.Uint64 // exit
	acks, nacks                            atomic.Uint64 // Iran: answers given
	dead, reopened, failed, held           atomic.Uint64 // Iran: new connections whose link ended
	logAt                                  atomic.Int64
}

func l587Log() {
	n, s := monoNano(time.Now()), &l587Stat
	at := s.logAt.Load()
	if at != 0 && n-at < int64(10*time.Second) || !s.logAt.CompareAndSwap(at, n) {
		return
	}
	log.Printf("l587 idleclose: exit asked %d closed %d refused %d unanswered %d user-came %d old-peer %d | iran yes %d no %d | new conns on a dead link %d reopened %d failed %d rate-held %d",
		s.asked.Load(), s.closed.Load(), s.nack.Load(), s.silent.Load(), s.late.Load(), s.old.Load(),
		s.acks.Load(), s.nacks.Load(), s.dead.Load(), s.reopened.Load(), s.failed.Load(), s.held.Load())
}

// l587Link is a link meter's part.
type l587Link struct {
	goingAt atomic.Int64                // Iran: ctrlNow of the yes; 0: none
	ask     atomic.Pointer[func() bool] // Iran: the pool's answer (newManaged)

	mu   sync.Mutex
	send func() error // exit: writes the question on the live stats stream
	ans  chan bool    // exit: Iran's answer, while one is awaited
	gen  int          // exit: which stats stream send writes on
	owed int          // exit: answers on it that nobody waits for any more
}

// l587Going: Iran agreed to this link's close: no pick takes it.
func (l *l587Link) l587Going() bool {
	at := l.goingAt.Load()
	return at != 0 && time.Duration(ctrlNow()-at) < l587GoFor
}

// ---- exit ----

func (l *l587Link) l587SetSend(f func() error) {
	l.mu.Lock()
	l.send = f
	l.gen++
	l.owed = 0
	l.mu.Unlock()
}

// l587Answer: v came in place of a poll. true: it was an answer.
func (l *l587Link) l587Answer(v uint32) bool {
	if v != l587Ack && v != l587Nack {
		return false
	}
	l.mu.Lock()
	if l.owed > 0 {
		l.owed-- // to a question given up on: Iran may have taken the link back
	} else if l.ans != nil {
		l.ans <- v == l587Ack // room for one, taken away with it
		l.ans = nil
	}
	l.mu.Unlock()
	return true
}

// l587Shut (the rebalance's retire hook, the link is idle here): shut, asked
// for first when Iran can answer.
func l587Shut(mtr *linkMeter, shut func()) bool {
	if l587On.Load() {
		pi := mtr.peerInfo.Load()
		if pi == nil { // a link just up: not known yet whether Iran can be asked
			return false
		}
		if pi.idleGo() {
			return l587Retire(mtr, shut)
		}
		l587Stat.old.Add(1)
		l587Log()
	}
	shut()
	return true
}

// l587Retire asks Iran and closes the link on its yes. false: not possible
// now (a question is open, or no stats stream): the rebalance tries another.
func l587Retire(mtr *linkMeter, shut func()) bool {
	l := &mtr.l587
	ch := make(chan bool, 1)
	l.mu.Lock()
	send := l.send
	if send == nil || l.ans != nil {
		l.mu.Unlock()
		return false
	}
	l.ans = ch
	gen := l.gen
	l.mu.Unlock()
	l587Stat.asked.Add(1)
	go func() {
		defer l587Log()
		drop := func() {
			l.mu.Lock()
			if l.ans == ch {
				l.ans = nil
				if l.gen == gen {
					l.owed++
				}
			}
			l.mu.Unlock()
			l587Stat.silent.Add(1)
		}
		if send() != nil {
			drop()
			return
		}
		t := time.NewTimer(l587AckWait)
		defer t.Stop()
		select {
		case yes := <-ch:
			switch {
			case !yes:
				l587Stat.nack.Add(1)
			case !lbRetirable(mtr) || retireSafeOn && retireSafeCheck(mtr, ctrlNow()) == "young":
				l587Stat.late.Add(1)
			default:
				l587Stat.closed.Add(1)
				shut()
			}
		case <-t.C:
			drop()
		}
	}()
	return true
}

func (pi *peerInfo) idleGo() bool { return pi != nil && pi.V2 && pi.Ext&capExtIdleGo != 0 }

// ---- Iran: the pool's answer ----

// l587Ask: may the exit close mtr's link? Yes takes it out of every pick;
// a pick counts its user under the same lock.
// A link only set aside for a stripe (stripeRes) has no user: yes.
func (m *LinkManager) l587Ask(mtr *linkMeter) bool {
	defer l587Log()
	m.mu.Lock()
	defer m.mu.Unlock()
	var it *managedLink
	others := 0
	for _, ml := range m.links {
		if ml.mtr == mtr {
			it = ml
		} else if ml.up() && m.infoReadyLocked(ml) {
			others++
		}
	}
	if !l587On.Load() || it == nil || it.users.Load() != 0 || it.link.Active() != 0 || others == 0 {
		l587Stat.nacks.Add(1)
		return false
	}
	mtr.l587.goingAt.Store(ctrlNow())
	m.b327Bump()
	l587Stat.acks.Add(1)
	return true
}

// ---- Iran: a new connection whose link ended ----

// l587Reopen (readRaw with rmu held: reader true; writeRaw with no lock): the
// raw stream failed with err. true: the connection went on as records on
// another link. false: the old end.
func (m *mConn) l587Reopen(err error, reader bool) bool {
	if !l587On.Load() || !m.iran || err == nil || err == io.EOF || isTimeout(err) || m.rawRecvd.Load() != 0 {
		return false
	}
	now := time.Now()
	// a rescue or an upgrade of this connection may be opening its sub
	for end := now.Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		m.mu.Lock()
		if m.l587Done != nil || !m.lightOpening || m.ended || m.closing || m.rscCut.Load() && !m.rawR.Load() || time.Now().After(end) {
			break
		}
		m.mu.Unlock()
	}
	done := m.l587Done
	if done == nil {
		ok := rescueOn.Load() && m.rscCap && m.rscPhase == 0 && m.raw1 != nil && !m.ended && !m.closing &&
			m.rawW.Load() && m.rawR.Load() && !m.handshaking && !m.lightOpening && !m.stOpening && !m.wclosed && !m.peerFin &&
			now.Sub(m.rawBorn) <= l587Age
		if !ok {
			cut := m.rscCut.Load()
			m.mu.Unlock()
			return cut && !m.rawR.Load() && l587Wait(m.rscDone, reader, m)
		}
		l587Stat.dead.Add(1)
		if !rescueAllowKind(now, l578New) {
			l587Stat.held.Add(1)
			m.mu.Unlock()
			return false
		}
		done = make(chan struct{})
		m.l587Done, m.lightOpening = done, true
		m.tr.ev("l587: link ended (%v) %v after open, nothing received: again on another link", err, now.Sub(m.rawBorn).Round(time.Millisecond))
		go func() {
			defer close(done)
			m.wmu.Lock()
			whole := m.ring.on && int64(m.ring.n) >= m.rawSent.Load()
			m.wmu.Unlock()
			if !whole {
				m.mu.Lock()
				m.lightOpening = false
				m.mu.Unlock()
			} else {
				m.rescueStart()
			}
			if m.rscCut.Load() {
				l587Stat.reopened.Add(1)
			} else {
				l587Stat.failed.Add(1)
			}
			l587Log()
		}()
	}
	m.mu.Unlock()
	l587Wait(done, reader, m)
	return m.rscCut.Load() && (!reader || !m.rawR.Load()) // rawR on: a NAK gave the raw stream back
}

// l587Wait waits for ch; the reader lends its lock to the switch (cutRaw).
func l587Wait(ch <-chan struct{}, reader bool, m *mConn) bool {
	if reader {
		m.rmu.Unlock()
		defer m.rmu.Lock()
	}
	<-ch
	return true
}

// l587LabChurn (HS2_L587_LAB_CHURN_MS, lab only, never in production; 0: off):
// every so often one idle link goes through the rebalance's retire hook, so
// the race comes up often enough to be measured.
func l587LabChurn() (<-chan time.Time, func()) {
	ms := envIntDef("HS2_L587_LAB_CHURN_MS", 0)
	if ms <= 0 {
		return nil, func() {}
	}
	t := time.NewTicker(time.Duration(ms) * time.Millisecond)
	return t.C, t.Stop
}

var l587LabN atomic.Uint64

func (b *LB) l587LabRetire() {
	b.mu.Lock()
	var rs []func() bool
	for k := range b.held { // in map order: any link
		if h, ok := b.hooks[k]; ok && h.retire != nil {
			rs = append(rs, h.retire)
		}
	}
	b.mu.Unlock()
	for _, r := range rs {
		if r() {
			if n := l587LabN.Add(1); n%50 == 0 {
				log.Printf("l587 lab churn: %d", n)
			}
			return
		}
	}
}
