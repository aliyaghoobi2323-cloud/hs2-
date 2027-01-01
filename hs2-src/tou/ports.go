package tou

import (
	"encoding/binary"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Several UDP ports for one carrier. Some networks limit UDP by destination
// port: a few ports pass, all others share a small rate. The listening side
// (Kharej) then opens alt_ports beside the port of "local", on the same
// address; the initiating side (Iran) chooses. All of them belong to the one
// session and the one interface: taking another port changes where the next
// datagram goes and nothing else, so no connection inside notices.
//
// The listening side answers a packet from the port it came to, and sends from
// the port the newest packet of the session came to: a port is used both ways
// and is measured both ways. A packet that no key of a path opens gets no
// answer on any of them.
//
// A limited port looks healthy while little is sent. So the ports are tested
// with a few seconds of packets of ordinary sizes (tProbe, answered in the same
// size), always together with the port in use: when that one loses, all are
// under the same conditions and the numbers can be compared. Tests run when
// the session begins, when the traffic itself shows loss, when the peer stops
// answering, and now and then. They have numbers of their own and say nothing
// of the session's loss. HS2_L100_PORTS=0 (either side): one port, as before.
var PortsOn = os.Getenv("HS2_L100_PORTS") != "0"

const (
	tProbe  = 8 // port index(1) time sent(7), ns since the sender's start
	tProbed = 9 // the same, back in the same size

	// MaxPorts: the first one included.
	MaxPorts = 8

	portRate   = 30 // test packets a second on a port
	portTest   = 3 * time.Second
	portBatch  = 3 // ports tested at a time beside the one in use
	portSizeLo = 200
	portSizeHi = 1200

	portLossy  = 3.0 // %, of the traffic: asks for a test
	portLeave  = 5.0 // %, in the test: the port may be left
	portClear  = 15.0
	portHold   = 15 * time.Second // on a port before its loss can ask again
	portRest   = 20 * time.Second // after a test that found nothing better; doubles
	portRestX  = 5 * time.Minute
	portBad    = 10 * time.Minute // a port left for its loss is not taken again for this long; doubles
	portBadX   = 2 * time.Hour
	portFirst  = 2 * time.Second
	portSettle = 8 * time.Second  // after a change of the list: the other side opens them about now
	portAgain  = 10 * time.Minute // between two tests without a reason
)

// udpPort is one of the ports as the initiating side knows it.
type udpPort struct {
	n          uint16
	gone       bool
	sent, back int
	loss       float64       // of the last whole test, %
	tested     time.Duration // its end; 0: never
	strikes    int
	bad        time.Duration // not to be taken before
}

type ports struct {
	mu    sync.Mutex
	l     []*udpPort // 0 is the one of "remote"
	cur   int
	at    time.Duration // cur since
	moves uint64
	why   string

	batch       []int // under test, cur first
	todo        []int
	start, last time.Duration
	hot         bool // the round has a reason
	again       int  // the port a narrow result is checked once more for, 0: none
	next        time.Duration
	rest, gap   time.Duration
	deadRest    time.Duration
	deadGap     time.Duration
	say         int // helloTo's turn
}

func newPorts(first uint16) *ports { return &ports{l: []*udpPort{{n: first}}, next: portFirst} }

// set makes alts the other ports; known ones keep what is known of them.
func (w *ports) set(alts []uint16, now time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, x := range w.l[1:] {
		if x.gone = !slices.Contains(alts, x.n); x.gone && w.cur == i+1 {
			w.cur, w.at, w.why = 0, now, "the port was taken out"
			w.moves++
		}
	}
	for _, n := range alts {
		if slices.ContainsFunc(w.l, func(x *udpPort) bool { return x.n == n }) {
			continue
		}
		p := &udpPort{n: n}
		if i := slices.IndexFunc(w.l, func(x *udpPort) bool { return x.gone }); i > 0 {
			w.l[i] = p
		} else if len(w.l) < 255 {
			w.l = append(w.l, p)
		}
	}
	w.batch, w.todo, w.again = nil, nil, 0
	w.next = now + portSettle
}

func (w *ports) port() uint16 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.l[w.cur].n
}

// came: the session was made on this port.
func (w *ports) came(n uint16, now time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i := slices.IndexFunc(w.l, func(x *udpPort) bool { return x.n == n && !x.gone }); i >= 0 && i != w.cur {
		w.move(i, now, "it answered first")
		w.at, w.next = now-portHold, now+portFirst // not chosen for its loss: look soon
	}
}

// helloTo: a port to say hello to beside the one in use, in turn; 0: none.
func (w *ports) helloTo() uint16 {
	w.mu.Lock()
	defer w.mu.Unlock()
	for range w.l {
		w.say = (w.say + 1) % len(w.l)
		if x := w.l[w.say]; w.say != w.cur && !x.gone {
			return x.n
		}
	}
	return 0
}

func (w *ports) answered(i int, at time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i < len(w.l) && at >= w.start && slices.Contains(w.batch, i) {
		w.l[i].back++
	}
}

func (w *ports) move(to int, now time.Duration, why string) {
	w.cur, w.at, w.why = to, now, why
	w.moves++
	w.batch, w.todo, w.again = nil, nil, 0
	w.rest, w.gap, w.deadRest, w.deadGap = 0, 0, 0, 0
	w.next = now + between(portAgain*4/5, portAgain*6/5)
}

// leave is move for the port's loss: it is not taken again soon.
func (w *ports) leave(to int, now time.Duration, why string) {
	x := w.l[w.cur]
	x.strikes++
	x.bad = now + min(portBad<<min(x.strikes-1, 8), portBadX)
	w.move(to, now, why)
}

// trouble: what the session says of the port in use.
type trouble struct {
	loss float64 // of the traffic before repair, the worse direction, %
	late bool    // an answer is overdue
	dead bool    // ten pings went unanswered
	rtt  time.Duration
}

// tend returns the ports (by index, one may come more than once) that get a
// test packet now, and whether another port is in use from now on.
func (w *ports) tend(now time.Duration, t trouble) (out []int, moved bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.batch) == 0 && len(w.todo) == 0 {
		switch {
		case t.dead && now >= w.deadRest, (t.late || t.loss >= portLossy && now-w.at >= portHold) && now >= w.rest:
			w.hot = true
		case now >= w.next:
			w.hot = false
		default:
			return nil, false
		}
		for i, x := range w.l {
			if i != w.cur && !x.gone {
				w.todo = append(w.todo, i)
			}
		}
		if len(w.todo) == 0 {
			w.next, w.rest, w.deadRest = now+portAgain, now+portRest, now+portRest
			return nil, false
		}
		slices.SortStableFunc(w.todo, func(a, b int) int { return int(w.order(a, now) - w.order(b, now)) })
	}
	if len(w.batch) == 0 {
		n := min(portBatch, len(w.todo))
		w.batch = append([]int{w.cur}, w.todo[:n]...)
		w.todo = w.todo[n:]
		for _, i := range w.batch {
			w.l[i].sent, w.l[i].back = 0, 0
		}
		w.start = now
	}
	c := w.l[w.cur]
	if d := now - w.start; d < portTest {
		for _, i := range w.batch {
			for x := w.l[i]; x.sent <= int(d.Seconds()*portRate); x.sent++ {
				out = append(out, i)
			}
		}
		w.last = now
		// whoever goes first in a tick finds more room in a shared limit
		mrand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		if c.back == 0 && c.sent >= 10 { // it does not pass at all: no need to wait for the rest
			b := 0
			for _, i := range w.batch[1:] {
				if w.l[i].back >= 5 && (b == 0 || w.l[i].back > w.l[b].back) {
					b = i
				}
			}
			if b > 0 {
				c.loss, c.tested = 100, now
				w.leave(b, now, "no answer")
				return nil, true
			}
		}
		return out, false
	}
	if now-w.last < max(time.Second, 3*t.rtt) {
		return nil, false
	}
	heard := 0
	for _, i := range w.batch {
		heard += w.l[i].back
	}
	if heard == 0 && !t.late { // the session is well and no test is answered: an older process there
		w.batch, w.todo, w.again = nil, nil, 0
		w.next, w.rest, w.deadRest = now+portAgain, now+portAgain, now+portRest
		return nil, false
	}
	for _, i := range w.batch {
		x := w.l[i]
		x.loss, x.tested = 100*(1-float64(min(x.back, x.sent))/float64(max(x.sent, 1))), now
	}
	b := 0
	for _, i := range w.batch[1:] {
		if x := w.l[i]; (now >= x.bad || c.loss >= 2*portClear) && (b == 0 || x.loss < w.l[b].loss) {
			b = i
		}
	}
	w.batch = nil
	sure := c.loss >= portClear || w.again == b
	w.again = 0
	if b > 0 && c.loss >= portLeave && w.l[b].loss <= c.loss/3 {
		if sure {
			w.leave(b, now, fmt.Sprintf("it lost %.0f%%, the new one %.0f%%", c.loss, w.l[b].loss))
			return nil, true
		}
		w.again = b // a few packets may be chance
		w.todo = slices.Insert(slices.DeleteFunc(w.todo, func(i int) bool { return i == b }), 0, b)
	}
	if len(w.todo) > 0 {
		return nil, false
	}
	w.next = now + between(portAgain*4/5, portAgain*6/5)
	if w.hot {
		w.gap = min(max(portRest, 2*w.gap), portRestX)
		w.deadGap = min(max(3*time.Second, 2*w.deadGap), portRest)
		w.rest, w.deadRest = now+w.gap, now+w.deadGap
	} else {
		w.gap, w.deadGap = 0, 0
	}
	return nil, false
}

// order: which port is tested first.
func (w *ports) order(i int, now time.Duration) int64 {
	x := w.l[i]
	s := int64(x.loss*10) + int64(i)
	if now < x.bad {
		s += 1 << 20
	}
	return s
}

// PortStatus is a UDP port in the status file (the initiating side).
type PortStatus struct {
	Port uint16  `json:"port"`
	Used bool    `json:"used,omitempty"`
	Loss float64 `json:"loss_pct"`          // of the last test, there and back; -1: not tested yet
	Ago  int     `json:"ago_s,omitempty"`   // the test's age
	Left int     `json:"left_s,omitempty"`  // it was left for its loss and is not taken again for this long
	N    int     `json:"packets,omitempty"` // of the test
}

func (w *ports) status(now time.Duration) (out []PortStatus, moves uint64, why string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, x := range w.l {
		if x.gone {
			continue
		}
		s := PortStatus{Port: x.n, Used: i == w.cur, Loss: -1}
		if x.tested > 0 {
			s.Loss, s.Ago, s.N = x.loss, int((now - x.tested).Seconds()), x.sent
		}
		if x.bad > now && i != w.cur {
			s.Left = int((x.bad - now).Seconds())
		}
		out = append(out, s)
	}
	if len(out) < 2 {
		out = nil
	}
	return out, w.moves, w.why
}

// PortsText is the port in use and the loss of the others, for people.
func PortsText(ps []PortStatus) string {
	var l []string
	loss := func(p PortStatus) string {
		if p.Loss < 0 {
			return "not tested yet"
		}
		s := fmt.Sprintf("loss %.0f%%", p.Loss)
		if p.Left > 0 {
			s += fmt.Sprintf(", left for its loss, not again for %d min", p.Left/60+1)
		}
		return s
	}
	for _, p := range ps {
		if p.Used {
			l = append(l, fmt.Sprintf("UDP port %d in use (%s)", p.Port, loss(p)))
		}
	}
	for _, p := range ps {
		if !p.Used {
			l = append(l, fmt.Sprintf("%d (%s)", p.Port, loss(p)))
		}
	}
	return strings.Join(l, ", ")
}

// ---- the link's part

// checkPorts: alt_ports of the config.
func (p *PathConfig) checkPorts() error {
	if len(p.AltPorts) == 0 {
		return nil
	}
	if p.Proto != "" || len(p.AltPorts) >= MaxPorts {
		return fmt.Errorf("alt_ports: over UDP only, at most %d", MaxPorts-1)
	}
	first := p.local.Port()
	if p.Initiate {
		first = p.remote.Port()
	}
	for i, n := range p.AltPorts {
		if n == 0 || n == first || slices.Contains(p.AltPorts[:i], n) {
			return errors.New("alt_ports: other ports than the first one, each once")
		}
	}
	return nil
}

// setAltPorts (the initiating side).
func (l *link) setAltPorts(alts []uint16, now time.Time) {
	if l.ports.Load() == nil {
		if len(alts) == 0 || !PortsOn {
			return
		}
		l.ports.CompareAndSwap(nil, newPorts(l.p.remote.Port()))
	}
	w := l.ports.Load()
	w.set(alts, now.Sub(l.start))
	l.toPort(w.port())
}

func (l *link) toPort(n uint16) {
	l.cand.Store(nil)
	l.setDst(netip.AddrPortFrom(l.p.remote.Addr(), n))
}

func (l *link) probePkt(i int, now time.Time) []byte {
	e := l.cur.Load()
	if e == nil {
		return nil
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i)<<56|uint64(now.Sub(l.start)))
	size := min(portSizeLo+mrand.IntN(portSizeHi-portSizeLo), l.p.innerMTU)
	return l.sealOwn(e.tx, tProbe, b[:], size-len(b), e.txAAD, now)
}

// onProbe takes a test packet or its answer (receive goroutine).
func (l *link) onProbe(f frame, now time.Time, e *epoch) []byte {
	if len(f.body) != 8 || !l.age.ok(l.ms(now), f.ms) || !l.probes.ok(f.ctr) {
		l.c.Replay.Add(1)
		return nil
	}
	l.good++
	if f.typ == tProbe {
		if l.p.Initiate || !PortsOn {
			return nil
		}
		l.c.Probes.Add(1)
		return l.sealOwn(e.tx, tProbed, f.body, len(f.tail), e.txAAD, now)
	}
	if w := l.ports.Load(); w != nil {
		id := binary.BigEndian.Uint64(f.body)
		w.answered(int(id>>56), time.Duration(id&(1<<56-1)))
	}
	return nil
}

// trouble of the port in use.
func (l *link) trouble(now time.Time) (t trouble) {
	l.fec.mu.Lock()
	t.loss = 100 * l.fec.now
	l.fec.mu.Unlock()
	h := &l.h
	h.mu.Lock()
	defer h.mu.Unlock()
	t.loss, t.rtt = max(t.loss, h.txLoss, h.rxLoss, h.rxRaw), h.rtt
	if h.unans > 1 {
		d := now.Sub(h.unansAt)
		t.late, t.dead = d > 2*fastDue+h.rtt, h.unans >= fastPings && d > time.Second
	}
	return
}
