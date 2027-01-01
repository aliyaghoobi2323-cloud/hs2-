package tou

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"hash/fnv"
	"math/bits"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Split GRE. Some routes let GRE through one way only: Kharej to Iran on every
// address, Iran to Kharej from one of Iran's addresses. The initiating side
// (Iran) then sends the same sealed datagrams from another address of its own
// (up_via), to the same Kharej address. The other side (Kharej)
//
//   - always sends to the pair's own address, never to where a packet came from;
//   - takes the pair's packets from the addresses of up_via too, in the kernel's
//     filter, when they carry the pair's tag: the last four nonce bytes are a
//     keyed hash (HalfSipHash, key from the shared key and the inner pair) of the
//     first eight. The tag only says whose packet it is; the session's AEAD and
//     its one replay window decide, whatever way a packet took.
//
// Ways besides the pair's own, in the order they are liked: "rawtcp", packets
// of TCP's form between the same two addresses (raw.go); GRE from another
// address of the same kind; GRE of the other kind (IPv6 for an IPv4 pair), to
// up_to; and, for a route that lets nothing but TCP out, "tcp0" and "tcp1": hs2
// carries the same sealed datagrams over an authenticated TLS connection of a
// path that works (relay_linux.go, cmd/hs2/lb_split.go).
//
// Each way is measured with pings of its own: the answers all come down the
// pair's own leg, so a difference between ways is the way's. HS2_GRE_SPLIT=0
// turns it off (either side).
var SplitOn = os.Getenv("HS2_GRE_SPLIT") != "0"

const (
	maxWays  = 32 // the pair's own way included
	wayShift = 58 // of a ping's id: the way it took

	wayDeadPings = 5
	wayDeadAfter = 600 * time.Millisecond
	wayWait      = time.Second // a ping not answered by then (and 3 round trips) is lost
	wayHold      = 10 * time.Second
	wayLossy     = 0.08
	youngFor     = 2 * time.Second // of a session: answers go every way
)

// wayBack (HS2_GRE_SPLIT_BACK, seconds, default 60): the pair's own way must
// have been open this long without a break to be used again. The routes meant
// here open for a few seconds every few minutes.
var wayBack = func() time.Duration {
	if n, err := strconv.Atoi(os.Getenv("HS2_GRE_SPLIT_BACK")); err == nil && n >= 5 {
		return time.Duration(n) * time.Second
	}
	return time.Minute
}()

const wayBackMax = 30 * time.Minute

type tagKey [2]uint32

func newTagKey(shared []byte, p *PathConfig) (k tagKey, err error) {
	b, err := hkdf.Key(sha256.New, shared, []byte(greSalt), "up way tag "+innerPair(p), 8)
	if err == nil {
		k = tagKey{binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:])}
	}
	return
}

func (k tagKey) start() [4]uint32 { return [4]uint32{k[0], k[1], 0x6c796765 ^ k[0], 0x74656462 ^ k[1]} }

// sum is HalfSipHash-1-3 of two words (no length word: it never varies).
// splitFilter does the same in the kernel.
func (k tagKey) sum(m0, m1 uint32) uint32 {
	v := k.start()
	round := func() {
		v[0] += v[1]
		v[1] = bits.RotateLeft32(v[1], 5) ^ v[0]
		v[0] = bits.RotateLeft32(v[0], 16)
		v[2] += v[3]
		v[3] = bits.RotateLeft32(v[3], 8) ^ v[2]
		v[0] += v[3]
		v[3] = bits.RotateLeft32(v[3], 7) ^ v[0]
		v[2] += v[1]
		v[1] = bits.RotateLeft32(v[1], 13) ^ v[2]
		v[2] = bits.RotateLeft32(v[2], 16)
	}
	for _, m := range [2]uint32{m0, m1} {
		v[3] ^= m
		round()
		v[0] ^= m
	}
	v[2] ^= 0xff
	round()
	round()
	round()
	return v[1] ^ v[3]
}

// put makes a fresh random nonce one of this pair.
func (k *tagKey) put(nonce []byte) {
	if k != nil {
		binary.BigEndian.PutUint32(nonce[nonceLen-4:], k.sum(binary.BigEndian.Uint32(nonce), binary.BigEndian.Uint32(nonce[4:])))
	}
}

func (k *tagKey) has(b []byte) bool {
	return len(b) > nonceLen && binary.BigEndian.Uint32(b[nonceLen-4:]) == k.sum(binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:]))
}

// From names a way: a source address, or a TCP relay.
type From struct {
	A   netip.Addr
	TCP int  // 1, 2: tcp0, tcp1
	Raw bool // rawtcp, from the pair's own address
}

func (f From) String() string {
	if f.Raw {
		return "rawtcp"
	}
	if f.TCP > 0 {
		return "tcp" + strconv.Itoa(f.TCP-1)
	}
	return f.A.String()
}

func parseFrom(s string) (From, error) {
	switch s {
	case "tcp0":
		return From{TCP: 1}, nil
	case "rawtcp":
		return From{Raw: true}, nil
	case "tcp1":
		return From{TCP: 2}, nil
	}
	a, err := netip.ParseAddr(s)
	if a = a.Unmap(); err == nil && (a.Zone() != "" || a.IsUnspecified() || a.IsMulticast()) {
		err = errFrame
	}
	return From{A: a}, err
}

// class: less is liked better.
func (f From) class(own netip.Addr) uint64 {
	switch {
	case f.A == own:
		return 0
	case f.Raw:
		return 1
	case f.TCP > 0:
		return 4
	case f.A.Is4() != own.Is4():
		return 3
	}
	return 2
}

// way is one of the source addresses this side can send from.
type way struct {
	addr  From
	gone  bool
	pend  []time.Duration // pings not answered yet, by when they were sent
	unans int             // since the last answer
	first time.Duration   // the first of them
	pong  time.Duration   // the last answer came; 0: none yet
	since time.Duration   // open without a break since; 0: it is not
	loss  float64         // of the recent pings, there and back
	n     int             // outcomes loss rests on
	rtt   time.Duration
	next  time.Duration
	rank  uint32 // spreads the pairs over equal ways

	// split_loss.go
	pings, data wayLog // outcomes; what the peer counted while it was in use
	till        time.Duration
	lefts       int
}

// ways of a pair; 0 is its own address. Times are since the link's start.
type ways struct {
	mu     sync.Mutex
	l      []*way
	cur    int
	at     time.Duration // cur since
	back   time.Duration
	left   time.Duration // the own way was last taken up again at
	lost   uint64        // pings lost on other ways than the one in use
	Moves  uint64
	reason string
	shut   bool          // no way answers: it is the other leg, or all
	now    time.Duration // of the last due
	look   time.Duration // the next look at who loses (split_loss.go)
	heard  wayHeard
}

func newWays(own netip.Addr) *ways {
	return &ways{l: []*way{{addr: From{A: own}}}, back: wayBack}
}

// set makes alts the other ways; known ones keep what is known of them.
func (w *ways) set(pair string, alts []From) {
	w.mu.Lock()
	defer w.mu.Unlock()
	lost := false
	for i, x := range w.l[1:] {
		if x.gone = !slices.Contains(alts, x.addr); x.gone && w.cur == i+1 {
			w.cur, lost = 0, true
		}
	}
	if lost {
		w.cur, w.at = w.instead(w.now), w.now
	}
	for _, a := range alts {
		if slices.ContainsFunc(w.l, func(x *way) bool { return x.addr == a }) {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(pair + " " + a.String()))
		n := &way{addr: a, rank: h.Sum32()}
		if i := slices.IndexFunc(w.l, func(x *way) bool { return x.gone }); i > 0 {
			w.l[i] = n
		} else if len(w.l) < maxWays {
			w.l = append(w.l, n)
		}
	}
}

func (w *ways) outcome(x *way, lost float64, now time.Duration) {
	if wayLoss {
		x.pings.add(now, 1, lost)
	}
	x.n++
	x.loss += (lost - x.loss) * max(1.0/24, 1/float64(x.n))
}

func (w *ways) sent(i int, now time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i >= len(w.l) {
		return
	}
	x := w.l[i]
	if x.unans++; x.unans == 1 {
		x.first = now
	}
	if len(x.pend) < 256 {
		x.pend = append(x.pend, now)
	}
}

// answered: the ping sent at came back. It reports whether its way is in use.
func (w *ways) answered(i int, at, now time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i >= len(w.l) || w.l[i].gone {
		return false
	}
	x := w.l[i]
	if k := slices.Index(x.pend, at); k >= 0 {
		x.pend = slices.Delete(x.pend, k, k+1)
		w.outcome(x, 0, now)
	} else if at > now || now-at > time.Minute {
		return i == w.cur
	}
	if x.pong = now; x.since == 0 {
		x.since = now
	}
	if x.unans = 0; x.rtt == 0 {
		x.rtt = now - at
	} else {
		x.rtt += (now - at - x.rtt) / 8
	}
	return i == w.cur
}

func (x *way) open() bool { return !x.gone && x.pong > 0 && x.since > 0 }

// late: the way's answer is overdue.
func (x *way) late(now time.Duration) bool { return x.unans > 0 && now-x.first > fastDue+x.rtt }

// due is the ways that want a ping now besides the regular ones on the way in
// use. It also settles what was lost.
func (w *ways) due(now time.Duration, young bool) (out []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.l[w.cur]
	w.now = now
	doubt := w.doubt(now)
	urgent := cur.late(now) && now-cur.first < 3*time.Second
	for i, x := range w.l {
		if x.gone {
			continue
		}
		for len(x.pend) > 0 && now-x.pend[0] > max(wayWait, 3*x.rtt) {
			x.pend = x.pend[1:]
			w.outcome(x, 1, now)
			if i != w.cur {
				w.lost++
			}
		}
		if x.unans >= 3 && x.late(now) {
			x.since = 0
		}
		if i == w.cur {
			if urgent {
				out = append(out, i)
			}
			continue
		}
		gap := between(3*time.Second, 6*time.Second)
		switch {
		case young:
			gap = between(150*time.Millisecond, 300*time.Millisecond)
		case x.open() && urgent:
			gap = between(60*time.Millisecond, 120*time.Millisecond)
		case x.open() && x.unans > 0: // lost, or gone?
			gap = between(300*time.Millisecond, 500*time.Millisecond)
		case x.open() && doubt && !x.rests(now):
			gap = time.Duration(max(1, len(w.l)/8)) * between(100*time.Millisecond, 180*time.Millisecond)
		case x.open() && (x.n < 24 || w.cur != 0 && i == 0):
			gap = between(700*time.Millisecond, 1200*time.Millisecond)
		case x.open():
			gap = between(1500*time.Millisecond, 3*time.Second)
		}
		if now >= x.next || x.next-now > gap {
			if now >= x.next {
				out = append(out, i)
			}
			x.next = now + gap
		}
	}
	if shut := !slices.ContainsFunc(w.l, (*way).open); shut {
		w.shut = true
	} else if w.shut { // what was lost meanwhile says nothing of one way
		w.shut = false
		w.forget(now)
		for _, x := range w.l {
			if x.n, x.loss = 0, 0; cur.pong > 0 {
				x.pend = nil
			}
		}
	}
	return
}

// choose moves to another way when it should; it returns the way in use, and
// whether it is a new one.
func (w *ways) choose(now time.Duration) (addr From, idx int, moved bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.l[w.cur]
	to, why := -1, ""
	dead := cur.unans >= wayDeadPings && now-cur.first >= wayDeadAfter || cur.pong == 0 && cur.unans >= 2 && now-cur.first > 2*fastDue+100*time.Millisecond
	best := func(ok func(i int, x *way) bool) int {
		b := -1
		for i, x := range w.l {
			if i == w.cur || !x.open() || x.unans > 1 && x.late(now) || !ok(i, x) {
				continue
			}
			if b < 0 || w.score(x, now) < w.score(w.l[b], now) {
				b = i
			}
		}
		return b
	}
	switch {
	case dead:
		to, why = best(func(i int, x *way) bool {
			// it answered since, and while it was open the way in use did not
			miss := 0
			for _, at := range cur.pend {
				if at >= x.since-x.rtt && now-at > fastDue+cur.rtt {
					miss++
				}
			}
			return x.pong-x.rtt >= cur.first && miss >= 2
		}), "no answer"
	case wayLoss && now >= w.look && w.doubt(now):
		w.look = now + time.Second
		if to = best(func(i int, x *way) bool {
			return now-x.since > wayOpen && !x.rests(now) && w.clearly(x, now)
		}); to >= 0 {
			why = "it loses more"
			cur.leaveLossy(now)
		}
	case !wayLoss && cur.n >= 24 && cur.loss > wayLossy && now-w.at > wayHold:
		to, why = best(func(i int, x *way) bool {
			return x.n >= 12 && x.loss < cur.loss/3 && (i != 0 || now-x.since > w.back)
		}), "loss"
	case w.cur != 0:
		if x := w.l[0]; x.open() && now-x.since > w.back && x.unans == 0 && x.loss < wayLossy/2 && w.noWorse(x, now) {
			to, why = 0, "open again"
		} else if c := cur.addr.class(w.l[0].addr.A); c > 0 && now-w.at > wayHold {
			to, why = best(func(i int, x *way) bool {
				return i != 0 && x.addr.class(w.l[0].addr.A) < c && now-x.since > w.back/2 && x.loss < wayLossy/2 && w.noWorse(x, now)
			}), "a better way is open"
		}
	}
	if to < 0 {
		return cur.addr, w.cur, false
	}
	if w.cur == 0 && w.left > 0 && now-w.left < 2*w.back { // it did not last
		w.back = min(2*w.back, wayBackMax)
	}
	if to == 0 {
		w.left = now
	}
	w.cur, w.at, w.reason = to, now, why
	w.Moves++
	return w.l[to].addr, to, true
}

// score: less is better. Ways of about the same loss are equal, and the rank
// spreads the pairs over them; one that just opened may close again.
func (w *ways) score(x *way, now time.Duration) uint64 {
	s := uint64(x.loss*20)<<32 | x.addr.class(w.l[0].addr.A)<<38
	if now-x.since < 10*time.Second {
		s |= 1 << 37
	}
	if x.loss > wayLossy {
		s |= 1 << 41
	}
	if x.rests(now) {
		s |= 1 << 42
	}
	return s | uint64(x.rank)
}

func (w *ways) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.l)
}

// lostElse is how many pings were lost on ways not in use, since it was asked.
func (w *ways) lostElse() (n uint64) {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n, w.lost = w.lost, 0
	return
}

// outElse is how many pings on ways not in use are neither answered nor lost yet.
func (w *ways) outElse() (n uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, x := range w.l {
		if i != w.cur && !x.gone {
			n += uint64(len(x.pend))
		}
	}
	return
}

// WayStatus is a way in the status file.
type WayStatus struct {
	From string  `json:"from"`
	Used bool    `json:"used,omitempty"`
	Open bool    `json:"open"`
	Loss float64 `json:"loss_pct"` // of its pings, there and back
	RTT  float64 `json:"rtt_ms"`
}

func (w *ways) status() (via string, out []WayStatus, moves uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.l) < 2 {
		return
	}
	for i, x := range w.l {
		if !x.gone {
			out = append(out, WayStatus{x.addr.String(), i == w.cur, x.open(), 100 * x.loss, float64(x.rtt.Microseconds()) / 1000})
		}
	}
	if w.cur != 0 {
		via = w.l[w.cur].addr.String()
	}
	return via, out, w.Moves
}

// setAlts takes the config's other addresses: to send from on the initiating
// side, to take packets from on the other.
func (l *link) setAlts(alts []From) {
	if l.g == nil {
		return
	}
	if !l.p.Initiate {
		l.alts.Store(&alts)
		return
	}
	if l.ways.Load() == nil {
		if len(alts) == 0 {
			return
		}
		l.ways.CompareAndSwap(nil, newWays(l.p.local.Addr()))
	}
	l.ways.Load().set(innerPair(l.p), alts)
}

// fromAlt: a is registered for this pair's packets besides its own address.
func (l *link) fromAlt(a netip.Addr) bool {
	p := l.alts.Load()
	return p != nil && slices.Contains(*p, From{A: a})
}

// wayPing is a ping for one way, outside the path's own count.
func (l *link) wayPing(i int, now time.Time) []byte {
	e, w := l.cur.Load(), l.ways.Load()
	if e == nil || w == nil {
		return nil
	}
	var b [8]byte
	at := now.Sub(l.start)
	binary.BigEndian.PutUint64(b[:], uint64(at)<<1|uint64(i)<<wayShift)
	w.sent(i, at)
	return l.control(e.tx, tPing, b[:], padFor(0, helloPad), e.txAAD, now)
}

func (l *link) young(now time.Time) bool {
	e := l.cur.Load()
	return e == nil || now.Sub(e.at) < youngFor
}
