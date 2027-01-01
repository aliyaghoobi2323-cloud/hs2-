package tou

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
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

	portOwnN    = 60  // packets of the traffic: of fewer its loss says nothing
	portOdd     = 4.0 // so many deviations more lost than on the other port: not chance
	portShut    = 4.5 // the same for a port without any answer, looked at all the time
	portOwnWin  = 3 * time.Second
	portOwnSoon = 5 * time.Second  // after a test that could not say: again; doubles
	portOwnSee  = 5 * time.Second  // the traffic on a port taken for it is watched this long
	portOwnTry  = 3                // so many ports in turn lost as much:
	portOwnRest = 10 * time.Minute // own loss does not count for this long; doubles with each more
	portOwnMax  = 2 * time.Hour

	// A rest after a test holds against what that test knew (base), not
	// against clearly more loss on the port in use.
	portLiveWin = 10 * time.Second // pings alone are some 40 packets each way in it
	portLiveN   = 12               // packets one way: of fewer nothing is said
	portLiveX   = 5                // lost packets, at least
	portWorseIn = 10 * time.Second // from a test's end to one for more loss
	portForget  = 2 * time.Minute  // base, when the loss has been less than half of it for so long
)

// portOwnOn (HS2_L108_PORTJUDGE, default on, 0: by the test packets alone, and
// rests that nothing breaks): in a test the port in use is judged by the packets
// of its own traffic too, those since portOwnWin before it. With little traffic
// a limited port lets the even test packets through and drops the bursts of a
// page or a download. Such loss can be the route's as well, where a burst meets
// a queue and the test packets do not: so if the traffic loses as much on
// portOwnTry ports in turn, it is not the port, and own loss does not count for
// a while.
var portOwnOn = os.Getenv("HS2_L108_PORTJUDGE") != "0"

// tally: packets of the traffic one way since the session began, and how many
// of them did not come by themselves (before repair).
type tally struct{ n, lost uint64 }

type tallyAt struct {
	at time.Duration
	t  [2]tally // sent, received
}

// share is lost packets of n.
type share struct{ lost, n float64 }

func (s share) pct() float64 { return 100 * s.lost / max(s.n, 1) }

// sure is the loss in percent without what chance may have added.
func (s share) sure() float64 { return max(0, 100*(s.lost-1.6*math.Sqrt(s.lost))/max(s.n, 1)) }

// over: by how many deviations s lost more than o.
func (s share) over(o share) float64 {
	if s.n == 0 || o.n == 0 {
		return 0
	}
	p := (s.lost + o.lost) / (s.n + o.n)
	return (s.lost/s.n - o.lost/o.n) / math.Sqrt(max(p*(1-p), 1e-9)*(1/s.n+1/o.n))
}

// lostWays is what was lost from a to b, sent and received; nothing for a way with
// less than least packets, or when b is of another session.
func lostWays(a, b [2]tally, least uint64) (out [2]share) {
	for i := range a {
		if b[i].n >= a[i].n+least && b[i].lost >= a[i].lost {
			n := b[i].n - a[i].n
			out[i] = share{float64(min(b[i].lost-a[i].lost, n)), float64(n)}
		}
	}
	return
}

// ownLoss is the worse way from a to b; n is 0 when there was too little.
func ownLoss(a, b [2]tally) share {
	w := lostWays(a, b, portOwnN)
	if w[1].sure() > w[0].sure() || w[0].n == 0 {
		return w[1]
	}
	return w[0]
}

// worse: one way loses clearly more now than the last test knew of.
func (w *ports) worse() bool {
	for i, s := range w.live {
		b := w.base[i] / 100
		if s.lost >= portLiveX && s.pct() >= 1.25*w.base[i]+portLeave && s.lost-s.n*b >= portOdd*math.Sqrt(s.n*b*(1-b)+1) {
			return true
		}
	}
	return false
}

// know: a test found nothing better while so much was lost on all its ports,
// there and back. One way that is the half of it, or what the traffic surely
// lost if that is more.
func (w *ports) know(now time.Duration, both float64) {
	half := 100 * (1 - math.Sqrt(1-both/100))
	for i, s := range w.live {
		w.base[i], w.baseAt[i] = max(half, s.sure()), now
	}
	w.ended = now
}

// settled: what was lost on the port before this one has been counted.
func (w *ports) settled(at time.Duration) bool { return w.moves == 0 || at >= w.at+portOwnWin }

// hold: so long on a port before its loss can ask for a test. One taken for own
// loss is not proven: its test packets passed, as they did on the one before.
func (w *ports) hold() time.Duration {
	if w.ownBad > 0 {
		return portOwnWin + portOwnSee
	}
	return portHold
}

// look notes the traffic and returns its loss of late.
func (w *ports) look(now time.Duration, t [2]tally) float64 {
	if k := len(w.hist); k > 0 && (!w.settled(now) || t[0].n < w.hist[k-1].t[0].n || t[1].n < w.hist[k-1].t[1].n) {
		w.hist = w.hist[:0] // another port or session
	}
	if k := len(w.hist); k == 0 || now-w.hist[k-1].at >= portLiveWin/20 {
		if w.hist = append(w.hist, tallyAt{now, t}); k > 20 {
			w.hist = w.hist[1:]
		}
	}
	w.live = lostWays(w.hist[0].t, t, portLiveN)
	for i, s := range w.live {
		if s.pct() >= w.base[i]/2 {
			w.baseAt[i] = now
		} else if now-w.baseAt[i] >= portForget {
			w.base[i] = 0
		}
	}
	if !w.settled(now) {
		w.seen = append(w.seen[:0], tallyAt{now, t})
		w.ownMark = w.seen[0]
		return 0
	}
	if k := len(w.seen); k == 0 || now-w.seen[k-1].at >= portOwnWin/6 {
		if w.seen = append(w.seen, tallyAt{now, t}); k >= 7 {
			w.seen = w.seen[1:]
		}
	}
	if w.ownBad > 0 && now-w.ownMark.at >= portOwnSee { // did the port taken for it help?
		if p := ownLoss(w.ownMark.t, t).sure(); p >= portLossy && p >= w.ownBad/3 {
			if w.ownFails++; w.ownFails >= portOwnTry {
				w.ownOff = now + min(portOwnRest<<min(w.ownFails-portOwnTry, 8), portOwnMax)
			}
		} else {
			w.ownFails = 0
		}
		w.ownBad = 0
	}
	if !portOwnOn || now < w.ownOff {
		return 0
	}
	return ownLoss(w.seen[0].t, t).sure()
}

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
	hot         bool     // the round has a reason
	enough      bool     // its traffic in the test was enough to be judged
	found       share    // lost in the batch of this round that lost most
	bursts      bool     // the second test for the traffic's loss runs
	again       int      // the port a narrow result is checked once more for, 0: none
	was         [2]share // then: the port in use and that one
	next        time.Duration
	rest, gap   time.Duration
	deadRest    time.Duration
	deadGap     time.Duration
	say         int // helloTo's turn

	seen     []tallyAt        // the traffic of the last portOwnWin
	own0     [2]tally         // where its count for the running test begins
	own1     [2]tally         // the count when the running test began
	hist     []tallyAt        // of the last portLiveWin, on this port
	live     [2]share         // lost in it, sent and received
	base     [2]float64       // what was lost when the last test found nothing better, %, sent and received
	baseAt   [2]time.Duration // when about as much was lost last
	ended    time.Duration    // the last test
	heard    bool             // the other side has answered a test
	ownBad   float64          // the own loss a port was left for that the test did not show; 0: none to be looked after
	ownMark  tallyAt          // then
	ownOff   time.Duration
	ownFails int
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
	w.batch, w.todo, w.again, w.found = nil, nil, 0, share{}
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
	w.rest, w.gap, w.deadRest, w.deadGap, w.base, w.found = 0, 0, 0, 0, [2]float64{}, share{}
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
	own  [2]tally
}

// tend returns the ports (by index, one may come more than once) that get a
// test packet now, and whether another port is in use from now on.
func (w *ports) tend(now time.Duration, t trouble) (out []int, moved bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t.loss = max(t.loss, w.look(now, t.own))
	if len(w.batch) == 0 && len(w.todo) == 0 {
		held := now-w.at >= w.hold()
		switch {
		case t.dead && now >= w.deadRest, (t.late || t.loss >= portLossy && held) && now >= w.rest,
			portOwnOn && held && now >= w.ended+portWorseIn && w.worse():
			w.hot = true
		case now >= w.next:
			w.hot = false
		default:
			return nil, false
		}
		w.bursts = false
		if w.others(now); len(w.todo) == 0 {
			w.next, w.rest, w.deadRest = now+portAgain, now+portRest, now+portRest
			return nil, false
		}
	}
	if len(w.batch) == 0 {
		n := min(portBatch, len(w.todo))
		w.batch = append([]int{w.cur}, w.todo[:n]...)
		w.todo = w.todo[n:]
		for _, i := range w.batch {
			w.l[i].sent, w.l[i].back = 0, 0
		}
		if w.again == 0 {
			w.own0 = w.seen[0].t // look put at least one there
		} else { // of a second test: since the first began
			w.own0 = w.own1
		}
		w.start, w.own1 = now, t.own
	}
	c := w.l[w.cur]
	if d := now - w.start; d < portTest {
		for _, i := range w.batch {
			due := int(d.Seconds() * portRate)
			if w.bursts { // as the traffic comes: a second's at once
				due = int(d.Seconds()+1)*portRate - 1
			}
			for x := w.l[i]; x.sent <= due; x.sent++ {
				out = append(out, i)
			}
		}
		w.last = now
		// whoever goes first in a tick finds more room in a shared limit
		mrand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		if c.back == 0 && c.sent >= 10 { // it does not pass at all: no need to wait for the rest
			b := 0
			for _, i := range w.batch[1:] {
				if x := w.l[i]; x.back >= 5 && (!portOwnOn || w.of(w.cur).over(w.of(i)) >= portShut) && (b == 0 || w.l[i].back > w.l[b].back) {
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
	w.heard = w.heard || heard > 0
	if heard == 0 && !t.late && !w.heard { // the session is well and no test is ever answered: an older process there
		w.batch, w.todo, w.again = nil, nil, 0
		w.next, w.rest, w.deadRest = now+portAgain, now+portAgain, now+portRest
		w.know(now, 100)
		return nil, false
	}
	if heard > 0 || t.late { // else the whole route was away and is back: it says nothing of a port
		if w.judge(now, t) {
			return nil, true
		}
	} else {
		w.batch, w.todo, w.again = nil, nil, 0
	}
	if len(w.todo) > 0 {
		return nil, false
	}
	w.next = now + between(portAgain*4/5, portAgain*6/5)
	if w.hot {
		first := portRest
		if !w.enough { // too little traffic in it to say
			first = portOwnSoon
		}
		w.gap = min(max(first, 2*w.gap), portRestX)
		w.deadGap = min(max(3*time.Second, 2*w.deadGap), portRest)
		w.rest, w.deadRest = now+w.gap, now+w.deadGap
	} else {
		w.gap, w.deadGap = 0, 0
	}
	w.know(now, w.found.pct())
	w.found = share{}
	return nil, false
}

// others puts all ports but the one in use in line for a test.
func (w *ports) others(now time.Duration) {
	w.todo = nil
	for i, x := range w.l {
		if i != w.cur && !x.gone {
			w.todo = append(w.todo, i)
		}
	}
	slices.SortStableFunc(w.todo, func(a, b int) int { return int(w.order(a, now) - w.order(b, now)) })
}

// of is what the running test lost on a port so far.
func (w *ports) of(i int) share {
	x := w.l[i]
	return share{float64(x.sent - min(x.back, x.sent)), float64(max(x.sent, 1))}
}

// judge reads the test that ended and says whether the port in use was left.
func (w *ports) judge(now time.Duration, t trouble) bool {
	all := share{}
	of := w.of
	for _, i := range w.batch {
		x := of(i)
		w.l[i].loss, w.l[i].tested = x.pct(), now
		all.lost, all.n = all.lost+x.lost, all.n+x.n
	}
	if all.pct() > w.found.pct() {
		w.found = all
	}
	c, test, own, second := w.l[w.cur], of(w.cur), share{}, w.bursts
	w.enough = true
	if portOwnOn && now >= w.ownOff && w.settled(w.start) {
		if own = ownLoss(w.own1, t.own); !second || own.n == 0 {
			own = ownLoss(w.own0, t.own)
		}
		w.enough = own.n > 0
	}
	loss := max(c.loss, own.sure())
	b := 0
	for _, i := range w.batch[1:] {
		if x := w.l[i]; (now >= x.bad || loss >= 2*portClear) && (b == 0 || x.loss < w.l[b].loss) {
			b = i
		}
	}
	w.batch = nil
	again := b > 0 && w.again == b
	w.again = 0
	if b == 0 {
		return false
	}
	// a third of the loss; of much loss the half, as the route may lose too
	less := func(l float64) bool {
		return l >= portLeave && (w.l[b].loss <= l/3 || portOwnOn && l >= 2*portClear && w.l[b].loss <= l/2)
	}
	if !less(loss) {
		return false
	}
	other := of(b)
	x, y := test, other
	if again { // both tests together
		x, y = share{x.lost + w.was[0].lost, x.n + w.was[0].n}, share{y.lost + w.was[1].lost, y.n + w.was[1].n}
	}
	byTest := less(c.loss) && (c.loss >= portClear || again)
	byOwn := less(own.sure()) && second // what was lost before the first test may have been the route's
	if portOwnOn {                      // may it be chance?
		byTest = byTest && x.over(y) >= portOdd
		byOwn = byOwn && own.over(other) >= portOdd
	}
	if !byTest && !byOwn && !second && less(own.sure()) {
		// The traffic loses, the test packets do not say so. Even test packets get through a limited port,
		// so they would choose another such one: all once more, in bursts.
		w.bursts = true
		w.others(now)
		return false
	}
	if !byTest && !byOwn && again {
		return false
	}
	if !byTest && !byOwn {
		w.again, w.was = b, [2]share{test, other} // a few packets may be chance: once more
		w.todo = slices.Insert(slices.DeleteFunc(w.todo, func(i int) bool { return i == b }), 0, b)
		return false
	}
	w.ownBad = 0
	if !byTest {
		w.ownBad = own.sure()
	}
	w.leave(b, now, fmt.Sprintf("it lost %.0f%%, the new one %.0f%%", loss, w.l[b].loss))
	return true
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
	Loss float64 `json:"loss_pct"`          // of the last test, there and back; -1: not tested yet. Of the one in use: of its traffic in the last 10 s, the worse way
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
		if s.Used { // what its traffic loses now says more than an old test
			for _, v := range w.live {
				if v.n > 0 && (s.Ago > 0 || s.Loss < 0 || v.pct() > s.Loss) {
					s.Loss, s.Ago, s.N = v.pct(), 0, int(v.n)
				}
			}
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
		if p.Used && p.Ago == 0 {
			s += " now"
		} else if p.Ago >= 60 {
			s += fmt.Sprintf(" %d min ago", p.Ago/60)
		}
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
	t.own[0] = h.txTally
	if n, got := h.rxTop, h.rxCount.Load()-h.fixed.Load(); n > 0 {
		t.own[1] = tally{n, n - min(n, got)}
	}
	if h.unans > 1 {
		d := now.Sub(h.unansAt)
		t.late, t.dead = d > 2*fastDue+h.rtt, h.unans >= fastPings && d > time.Second
	}
	return
}
