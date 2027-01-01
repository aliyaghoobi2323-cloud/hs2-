package engine

// l80 HS2_L80_SLOWPROBE (default on, =0 off; log only, no frame change).
//
// The l559 line says that one probe in ~70 takes 110..390 ms on a busy tunnel
// and nothing says where: the minute's events (stall marks, cuts, retires)
// are as frequent in good minutes. l80 takes a slow probe apart, one line for
// it, at most l80PerMin a minute:
//
//	l80 slow id=.. ms=.. at=up|down|write|exit|open|? | first raw|rec link=7 a>b tcp |
//	  open=.. wait=.. write=.. ms | copy no(budget)|open|failed|link=9 a>b +3ms |
//	  exit role=.. up=+.. down=+.. hold=.. dial=.. hop=.. q=..KB probertt=.. |
//	  sent q=.. inflight=.. srtt=.. rto=.. | at 110ms acked=.. retr=+.. .. | end retr=+.. ..
//
//	open/wait/write  accept -> first sub open; request -> its turn at the sub;
//	                 the write into the link (smux queue + TLS + socket): a link
//	                 busy with others' data shows here
//	up/down          one-way times over their median of the last l80Ring fast
//	                 probes (the exit's clock travels in the answer's 16 bytes,
//	                 which nobody ever read; the clocks' offset is in the median)
//	hold/hop         exit: sub came -> request read; request read -> answer
//	dial             exit: the dial to the responder (local; the request is read
//	                 after it)
//	probertt         that link's BBR was in PROBE_RTT (l80_minrtt.go)
//	acked            the peer's kernel had the request at l80After (bytes_acked
//	                 passed the socket's stream position right after the write)
//	retr             segments the link sent again since the write
//
// A line a minute counts raw and hedged probes apart (slow/all), so the cost
// of a probe with no second copy is seen directly:
//
//	l80 probes 60s: one copy n=.. slow=.. (budget ..) | two copies n=.. slow=.. | at up=.. down=.. write=.. exit=.. open=.. ?=.. | probertt=..
//
// The exit logs a probe answer that stood >= l80Wait in the write to its link
// or was unacked after l80After (l80 exit ..), under the same rate.
//
// Mixed versions: an older exit answers the old 16 bytes (Iran prints
// exit=old), an older Iran drops the 16 bytes unread. Cost: a probe is one
// connection in 2 s; three TCP_INFO reads, one timer. Nothing per user conn
// but a compare of its port. No user address is in any line.
import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	l80On     = envBoolDefault("HS2_L80_SLOWPROBE", true)
	l80After  = time.Duration(envIntDef("HS2_L80_SLOW_MS", 110)) * time.Millisecond
	l80PerMin = int64(envIntDef("HS2_L80_PER_MIN", 6))
)

const (
	l80Ring = 31
	l80Min  = 8                     // medians are used from this many samples on
	l80Wait = 25 * time.Millisecond // a stage this long is the one to name
)

// --- rate ---

type l80Rate struct{ min, n atomic.Int64 }

func (r *l80Rate) ok(now time.Time) bool {
	m := now.Unix() / 60
	if o := r.min.Load(); o != m && r.min.CompareAndSwap(o, m) {
		r.n.Store(0)
	}
	return r.n.Add(1) <= l80PerMin
}

var l80IranRate, l80ExitRate l80Rate

// --- a link's socket at one moment ---

type l80Snap struct {
	ok   bool
	st   tcpStat
	outq uint64 // unacked + unsent
	prtt bool   // BBR is in PROBE_RTT: 4 segments in flight for 200 ms (l80_minrtt.go)
}

func l80Read(tc *net.TCPConn) (s l80Snap) {
	if tc == nil {
		return
	}
	// outq first: an ack between the two reads only raises the position
	q, ok := tcpOutq(tc)
	if !ok {
		return
	}
	s.outq = q
	s.st, s.ok = tcpStats(tc)
	s.prtt = l80ProbeRTT(tc)
	return
}

// l80ProbeRTT: pacing and cwnd gain 1, as ccIdleTick reads it.
func l80ProbeRTT(tc *net.TCPConn) bool {
	ci, ok := tcpCCInfo(tc)
	return ok && ci.bbr && ci.gain == ccBBRUnit && ci.cwndGain == ccBBRUnit
}

func (s l80Snap) pos() uint64 { return s.st.bytesAcked + s.outq }

func (s l80Snap) since(a l80Snap) string {
	if !s.ok || !a.ok {
		return "-"
	}
	return fmt.Sprintf("acked=%v retr=+%d probertt=%v backoff=%d ca=%d q=%dB lastack=%dms",
		s.st.bytesAcked >= a.pos(), s.st.retrans-a.st.retrans, s.prtt, s.st.backoff, s.st.caState, s.outq, s.st.lastAck.Milliseconds())
}

// --- Iran ---

// l80Rec is one probe's record, in its p33User.
type l80Rec struct {
	mu   sync.Mutex
	m    *mConn
	t    *l525T
	tc   *net.TCPConn
	link string // link=id path carrier
	kind string
	why  string // no second copy: why ("": one was asked for)
	lm   *LinkManager
	wr   l80Snap // right after the request's write
	mid  l80Snap // at l80After
	join int64   // the first sub joined (monoNano)
	done bool
	tm   *time.Timer
}

func l80LinkName(lm *LinkManager, key any, s *msub) string {
	id := -1
	if l, ok := key.(Link); ok && lm != nil {
		lm.mu.RLock()
		for _, ml := range lm.links {
			if ml.link == l {
				id = ml.id
				break
			}
		}
		lm.mu.RUnlock()
	}
	path, c := "-", "tcp"
	if mtr := dcMeterOf(s); mtr != nil {
		if mtr.path != "" {
			path = mtr.path
		}
		if mtr.udp {
			c = "udp"
		}
	}
	return fmt.Sprintf("link=%d %s %s", id, path, c)
}

// l80Edge (serveUserMConn, the first sub is open, nothing is written yet).
func (m *mConn) l80Edge(user any, e *mconnEdge, t0 time.Time) {
	u, ok := user.(*p33User)
	if !ok || !l80On || u.l80 == nil {
		return
	}
	m.mu.Lock()
	if len(m.subs) == 0 {
		m.mu.Unlock()
		return
	}
	s, raw, h3 := m.subs[0], m.raw1 != nil, m.h3
	key, tc, join := s.key, subTCP(s), s.l485Join
	m.mu.Unlock()
	r := u.l80
	t := &l525T{id: m.id, iran: true, l80: r}
	t.a.Store(t0.UnixNano())
	t.o.Store(l525Now())
	link := l80LinkName(e.lm, key, s)
	r.mu.Lock()
	r.m, r.t, r.tc, r.lm, r.link, r.kind, r.join = m, t, tc, e.lm, link, "rec", join
	if raw {
		r.kind = "raw"
	}
	switch {
	case !liteHedge:
		r.why = "off"
	case !hedgeKeyOK(key):
		r.why = "oldexit"
	case raw, !h3: // firstRole / hedgeStartLocked read the same budget just now
		r.why = "budget"
	}
	r.mu.Unlock()
	m.l5.Store(t)
}

// sent (l525Wire): the request is in the link.
func (r *l80Rec) sent() {
	w := l80Read(r.tc)
	r.mu.Lock()
	r.wr = w
	r.mu.Unlock()
}

// arm (l559Once, before the request): the look at l80After.
func (r *l80Rec) arm() {
	r.mu.Lock()
	r.tm = time.AfterFunc(l80After, func() {
		r.mu.Lock()
		tc, done := r.tc, r.done
		r.mu.Unlock()
		if done || tc == nil {
			return
		}
		s := l80Read(tc)
		r.mu.Lock()
		r.mid = s
		r.mu.Unlock()
	})
	r.mu.Unlock()
}

var l80Stat struct {
	one, oneSlow, budget, two, twoSlow atomic.Uint64
	prtt                               atomic.Uint64 // slow ones with either end's link in PROBE_RTT
	at                                 [l80AtN]atomic.Uint64
}

const (
	l80Up = iota
	l80Down
	l80Write
	l80Exit
	l80Open
	l80None
	l80AtN
)

var l80AtName = [l80AtN]string{"up", "down", "write", "exit", "open", "?"}

// l80Base: the one-way times of the last fast probes (µs, clock offset in).
var l80Base struct {
	mu       sync.Mutex
	up, down []int64
}

func l80Med(v []int64) (int64, bool) {
	if len(v) < l80Min {
		return 0, false
	}
	c := slices.Clone(v)
	slices.Sort(c)
	return c[len(c)/2], true
}

func l80Push(v []int64, x int64) []int64 {
	if len(v) >= l80Ring {
		copy(v, v[1:])
		v = v[:l80Ring-1]
	}
	return append(v, x)
}

// l80Ans is the exit's part, from the answer's 16 bytes.
type l80Ans struct {
	ok        bool
	role, hop byte  // the sub that made the conn; request read -> answer, ms (255: more)
	at        int64 // request read, the exit's clock, µs
	hold      int64 // the sub came -> request read, µs
	dial      int   // of it the dial to the responder, ms (255: more)
	q         int   // KB in the link's socket at the answer (255: more)
	prtt      bool  // that link's BBR was in PROBE_RTT
}

const l80Magic = "L8"

func (a l80Ans) encode() []byte {
	b := make([]byte, len(l559Answer))
	copy(b, l80Magic)
	b[2], b[3] = a.role&0x7f, a.hop
	if a.prtt {
		b[2] |= 0x80
	}
	binary.BigEndian.PutUint64(b[4:], uint64(a.at))
	binary.BigEndian.PutUint16(b[12:], uint16(min(max(a.hold, 0)/10, 65535)))
	b[14], b[15] = byte(min(max(a.dial, 0), 255)), byte(min(a.q, 255))
	return b
}

func l80Decode(b []byte) (a l80Ans) {
	if len(b) != len(l559Answer) || string(b[:2]) != l80Magic {
		return
	}
	return l80Ans{ok: true, role: b[2] & 0x7f, hop: b[3], at: int64(binary.BigEndian.Uint64(b[4:])),
		hold: int64(binary.BigEndian.Uint16(b[12:])) * 10, dial: int(b[14]), q: int(b[15]), prtt: b[2]&0x80 != 0}
}

// finish (l559Once): us the first byte's time (the probe's own), ans the
// answer's bytes (nil: it failed). It returns the line ("": not slow).
func (r *l80Rec) finish(us uint64, ans []byte) string {
	r.mu.Lock()
	r.done = true
	if r.tm != nil {
		r.tm.Stop()
	}
	m, t, tc, wr, mid, link, kind, why := r.m, r.t, r.tc, r.wr, r.mid, r.link, r.kind, r.why
	r.mu.Unlock()
	if m == nil || t == nil { // nothing could be opened
		return ""
	}
	slow := ans == nil || time.Duration(us)*time.Microsecond > l80After

	// the second copy
	cp := "no(" + why + ")"
	if why == "" {
		m.mu.Lock()
		h := m.hedgeSub.Load()
		opening := m.lightOpening
		var hj int64
		if h != nil {
			hj = h.l485Join
		}
		m.mu.Unlock()
		switch {
		case h != nil:
			cp = ""
			if slow {
				cp = l80LinkName(r.lm, h.key, h) + fmt.Sprintf(" +%.1fms", float64(hj-r.join)/1e6)
			}
		case opening:
			cp = "opening"
		default:
			cp = "no(noslot)" // openHedge failed: no free pick slot or no other link
		}
	}
	if strings.HasPrefix(cp, "no(") || cp == "opening" {
		l80Stat.one.Add(1)
		if why == "budget" {
			l80Stat.budget.Add(1)
		}
		if slow {
			l80Stat.oneSlow.Add(1)
		}
	} else {
		l80Stat.two.Add(1)
		if slow {
			l80Stat.twoSlow.Add(1)
		}
	}

	w, x0, x1, rx := t.w.Load(), t.x0.Load(), t.x1.Load(), t.r.Load()
	a := l80Decode(ans)
	var up, down int64
	known := false
	if a.ok && x1 != 0 && rx != 0 {
		ansAt := a.at + int64(a.hop)*1000
		u, d := a.at-int64(a.dial)*1000-x1/1000, rx/1000-ansAt // the exit reads the request only once it dialed
		l80Base.mu.Lock()
		mu, ok1 := l80Med(l80Base.up)
		md, ok2 := l80Med(l80Base.down)
		if !slow {
			l80Base.up, l80Base.down = l80Push(l80Base.up, u), l80Push(l80Base.down, d)
		}
		l80Base.mu.Unlock()
		known = ok1 && ok2
		up, down = u-mu, d-md
	}
	if !slow {
		return ""
	}
	ms := func(from, to int64) float64 {
		if from == 0 || to == 0 {
			return 0
		}
		return float64(to-from) / 1e6
	}
	open, wait, write := ms(t.a.Load(), t.o.Load()), ms(w, x0), ms(x0, x1)
	at, top := l80None, float64(l80Wait)/1e6
	pick := func(k int, v float64) {
		if v >= top {
			at, top = k, v
		}
	}
	pick(l80Open, open)
	pick(l80Write, wait+write)
	if a.ok {
		pick(l80Exit, float64(int(a.hop)+a.dial)) // the rest of hold is the request's own way, in up
	}
	if known {
		pick(l80Up, float64(up)/1000)
		pick(l80Down, float64(down)/1000)
	}
	l80Stat.at[at].Add(1)
	if wr.prtt || mid.prtt || a.prtt {
		l80Stat.prtt.Add(1)
	}
	if !l80IranRate.ok(time.Now()) {
		return ""
	}
	end := l80Read(tc)
	ex := "old"
	if ans == nil {
		ex = "no answer"
	} else if a.ok {
		ud := "up=? down=?"
		if known {
			ud = fmt.Sprintf("up=%+.1f down=%+.1f", float64(up)/1000, float64(down)/1000)
		}
		ex = fmt.Sprintf("role=%d %s hold=%.1f dial=%d hop=%d q=%dKB probertt=%v", a.role, ud, float64(a.hold)/1000, a.dial, a.hop, a.q, a.prtt)
	}
	sent := "-"
	if wr.ok {
		sent = fmt.Sprintf("q=%dB unsent=%d inflight=%d srtt=%.1f rto=%d lastack=%dms probertt=%v", wr.outq, wr.st.notsent, wr.st.unacked,
			float64(wr.st.rttUs)/1000, wr.st.rtoUs/1000, wr.st.lastAck.Milliseconds(), wr.prtt)
	}
	resc := ""
	if kind == "raw" && !m.rawW.Load() {
		resc = " (rescued)"
	}
	return fmt.Sprintf("l80 slow id=%x ms=%.1f at=%s | first %s%s %s open=%.1f wait=%.1f write=%.1f | copy %s | exit %s | sent %s | at %dms %s | end %s",
		m.id, float64(us)/1000, l80AtName[at], kind, resc, link, open, wait, write, cp, ex, sent, l80After.Milliseconds(), mid.since(wr), end.since(wr))
}

var l80Last [6 + l80AtN]uint64 // l559Loop only

// l80Line: the minute's counts ("": no probe).
func l80Line() string {
	s := &l80Stat
	c := [len(l80Last)]uint64{s.one.Load(), s.oneSlow.Load(), s.budget.Load(), s.two.Load(), s.twoSlow.Load(), s.prtt.Load()}
	for i := range s.at {
		c[6+i] = s.at[i].Load()
	}
	d := c
	for i := range d {
		d[i] -= l80Last[i]
	}
	l80Last = c
	if d[0]+d[3] == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "l80 probes %ds: one copy n=%d slow=%d (budget %d) | two copies n=%d slow=%d | at", int(l559LogEvery/time.Second), d[0], d[1], d[2], d[3], d[4])
	for i, n := range l80AtName {
		fmt.Fprintf(&b, " %s=%d", n, d[6+i])
	}
	fmt.Fprintf(&b, " | probertt=%d", d[5])
	return b.String()
}

// --- exit ---

// l80Conn is a probe between the exit's dial and its responder.
type l80Conn struct {
	t    *l525T
	mtr  *linkMeter
	role byte
	// wrote: the link's socket right after the answer went in (nil: not yet,
	// or another sub's link took it)
	wrote atomic.Pointer[l80Snap]
}

var l80Conns sync.Map // the dialed socket's local address -> *l80Conn

// l80ExitStart (serveMConnSub, before any sub reads); nil for a user conn.
func (m *mConn) l80ExitStart(probe bool, came time.Time, role byte, mtr *linkMeter) *l80Conn {
	if !probe || !l80On {
		return nil
	}
	c := &l80Conn{mtr: mtr, role: role}
	c.t = &l525T{id: m.id, role: role, l80x: c}
	c.t.s.Store(came.UnixNano())
	c.t.h.Store(l525Now())
	m.l5.Store(c.t)
	return c
}

// dialed puts the probe where its responder finds it; the caller runs the
// returned func at the conn's end.
func (c *l80Conn) dialed(up net.Conn) func() {
	if c == nil || up == nil || up.LocalAddr() == nil {
		return func() {}
	}
	k := up.LocalAddr().String()
	l80Conns.Store(k, c)
	return func() { l80Conns.CompareAndDelete(k, c) }
}

// l80Answer (l559Serve): the answer for the conn from addr, and a look at its
// fate (stop it when the conn ends).
func l80Answer(addr net.Addr) (ans []byte, look func() (stop func())) {
	look = func() func() { return func() {} }
	if !l80On || addr == nil {
		return l559Answer, look
	}
	v, ok := l80Conns.Load(addr.String())
	if !ok {
		return l559Answer, look
	}
	c := v.(*l80Conn)
	now := l525Now()
	at := c.t.reqR.Load()
	if at == 0 {
		at = now
	}
	var tc *net.TCPConn
	if c.mtr != nil {
		tc = c.mtr.tcp
	}
	q, prtt := 0, false
	if tc != nil {
		if n, ok := tcpOutq(tc); ok {
			q = int(min(n>>10, 255))
		}
		prtt = l80ProbeRTT(tc)
	}
	dial := 0
	if d := c.t.dial.Load(); d != 0 {
		dial = int((d - c.t.h.Load()) / 1e6)
	}
	a := l80Ans{role: c.role, dial: dial, prtt: prtt, hop: byte(min(max((now-at)/1e6, 0), 255)), at: at / 1000, hold: (at - c.t.s.Load()) / 1000, q: q}
	return a.encode(), func() func() {
		if tc == nil {
			return func() {}
		}
		tm := time.AfterFunc(l80After, func() {
			wr := c.wrote.Load()
			if wr == nil || !wr.ok {
				return
			}
			s := l80Read(tc)
			if !s.ok || s.st.bytesAcked >= wr.pos() && s.st.retrans == wr.st.retrans || !l80ExitRate.ok(time.Now()) {
				return
			}
			log.Printf("l80 exit answer late id=%x role=%d %s: sent q=%dB unsent=%d inflight=%d srtt=%.1f | after %dms %s", c.t.id, c.role, c.mtr.path,
				wr.outq, wr.st.notsent, wr.st.unacked, float64(wr.st.rttUs)/1000, l80After.Milliseconds(), s.since(*wr))
		})
		return func() { tm.Stop() }
	}
}

// sent (l525Wire, exit): the answer is in the link of the sub that took it.
func (c *l80Conn) sent(t *l525T, rw any) {
	if ex, ok := rw.(exitCountedStream); !ok || ex.c == nil || ex.c.mtr != c.mtr || c.mtr == nil {
		// another sub's link took it first: only the wait is known
	} else if s := l80Read(c.mtr.tcp); s.ok {
		c.wrote.Store(&s)
	}
	if d := t.x1.Load() - t.x0.Load(); time.Duration(d) >= l80Wait && l80ExitRate.ok(time.Now()) {
		log.Printf("l80 exit write slow id=%x role=%d: the answer stood %.1f ms in the write to its link", t.id, t.role, float64(d)/1e6)
	}
}

// l80Done ends a probe's record (nil: off).
func l80Done(r *l80Rec, us uint64, ans []byte) {
	if r == nil {
		return
	}
	if s := r.finish(us, ans); s != "" {
		log.Print(s)
	}
}
