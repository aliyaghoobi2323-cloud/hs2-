package tou

import (
	"encoding/binary"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// pkt is a buffer with an inner packet at nonceLen+hdrLen: the frame is built
// around it, no copy. 2 KB in all: 8 bytes more and Go would give it 2304.
type pkt struct {
	n   int
	buf [2040]byte
}

const pktMem = 2048

// qmem bounds the memory of all the send queues of a process together: each
// alone may hold 16 MB of packets, which with 2 KB for a bare ack too is up to
// 44 MB. A queue may hold as many packets as are still free, so the total never
// passes the limit, one busy path gets half of it, k get 1/(k+1) each, and a
// quiet path always finds room.
type qmem struct {
	limit int64 // packets
	held  atomic.Int64
}

// newQmem: HS2_TOU_QMEM_MB, 64 by default; 0 = no common limit (nil).
func newQmem() *qmem {
	mb := 64
	if n, err := strconv.Atoi(os.Getenv("HS2_TOU_QMEM_MB")); err == nil && n >= 0 {
		mb = n
	}
	if mb == 0 {
		return nil
	}
	return &qmem{limit: int64(mb) << 20 / pktMem}
}

func (m *qmem) add(n int) {
	if m != nil {
		m.held.Add(int64(n))
	}
}

func (m *qmem) full(n int) bool { return m != nil && int64(n) > m.limit-m.held.Load() }

var pktPool = sync.Pool{New: func() any { return new(pkt) }}

func (p *pkt) inner() []byte { return p.buf[nonceLen+hdrLen:][:p.n] }

const (
	flowBuckets = 1024
	quantum     = 1500
)

type flow struct {
	q      []*pkt
	head   int
	bytes  int
	credit int
	state  uint8 // 0 idle, 1 in fresh, 2 in old
}

func (f *flow) empty() bool { return f.head == len(f.q) }

// fairQ is the short send queue: deficit round robin over the inner TCP
// connections, one that has just started to send going first (as fq_codel
// does), so a light connection or a bare ack never waits behind a bulk one's
// backlog and no connection is reordered. Full, it drops from the head of the
// longest one. maxBytes bounds the wait, and with it the number of packets (each
// holds a 2 KB buffer, a bare ack too) the memory.
type fairQ struct {
	mu         sync.Mutex
	wake       chan struct{}
	waiting    bool
	flows      [flowBuckets]flow
	fresh, old []uint16
	bytes, n   int // held now
	maxBytes   int
	drops      uint64
	mem        *qmem // nil: no common limit
	memDrops   uint64
	closed     bool
}

func newFairQ(maxBytes int) *fairQ {
	return &fairQ{maxBytes: maxBytes, wake: make(chan struct{}, 1)}
}

// flowOf hashes the ports (the addresses are always the same two).
func flowOf(b []byte) uint16 {
	ihl := int(b[0]&15) * 4
	return uint16((binary.BigEndian.Uint32(b[ihl:]) * 0x9E3779B1) >> 22)
}

// push queues packets that came together, and wakes the sender once: woken by
// the first of a burst it would send them a few at a time.
func (q *fairQ) push(ps ...*pkt) {
	q.mu.Lock()
	for _, p := range ps {
		q.pushLocked(p)
	}
	w := q.waiting && q.n > 0
	if w {
		q.waiting = false
	}
	q.mu.Unlock()
	if w {
		q.wake <- struct{}{}
	}
}

// bound sets how much the queue may hold.
func (q *fairQ) bound(n int) {
	q.mu.Lock()
	q.maxBytes = n
	q.mu.Unlock()
}

// close empties the queue for good (its memory counts for the other paths).
func (q *fairQ) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	for p := q.nextLocked(); p != nil; p = q.nextLocked() {
		pktPool.Put(p)
	}
}

func (q *fairQ) pushLocked(p *pkt) {
	if q.closed {
		pktPool.Put(p)
		return
	}
	i := flowOf(p.inner())
	f := &q.flows[i]
	f.q = append(f.q, p)
	f.bytes += p.n
	q.bytes += p.n
	q.n++
	q.mem.add(1)
	if f.state == 0 {
		f.state, f.credit = 1, quantum
		q.fresh = append(q.fresh, i)
	}
	for q.bytes > q.maxBytes || q.n > max(64, q.maxBytes/768) {
		q.dropLocked()
	}
	for q.n > 1 && q.mem.full(q.n) {
		q.memDrops++
		q.dropLocked()
	}
}

func (q *fairQ) dropLocked() {
	var worst *flow
	for _, l := range [2][]uint16{q.fresh, q.old} {
		for _, i := range l {
			if f := &q.flows[i]; worst == nil || f.bytes > worst.bytes {
				worst = f
			}
		}
	}
	q.drops++
	pktPool.Put(q.takeLocked(worst))
}

func (q *fairQ) takeLocked(f *flow) *pkt {
	p := f.q[f.head]
	f.q[f.head] = nil
	f.head++
	if f.empty() {
		f.q, f.head = f.q[:0], 0
	} else if f.head >= 256 {
		n := copy(f.q, f.q[f.head:])
		clear(f.q[n:])
		f.q, f.head = f.q[:n], 0
	}
	f.bytes -= p.n
	q.bytes -= p.n
	q.n--
	q.mem.add(-1)
	return p
}

// pop appends up to max packets and about maxBytes (at least one packet) to
// out, waiting for the first until stop closes (then nil).
func (q *fairQ) pop(out []*pkt, max, maxBytes int, stop <-chan struct{}) []*pkt {
	return q.popUntil(out, max, maxBytes, stop, nil)
}

// popUntil is pop that gives up when till fires: then out comes back as it is
// (not nil).
func (q *fairQ) popUntil(out []*pkt, max, maxBytes int, stop <-chan struct{}, till <-chan time.Time) []*pkt {
	for {
		q.mu.Lock()
		got := 0
		for len(out) < max && got < maxBytes {
			p := q.nextLocked()
			if p == nil {
				break
			}
			got += p.n
			out = append(out, p)
		}
		if len(out) > 0 {
			q.mu.Unlock()
			return out
		}
		q.waiting = true
		q.mu.Unlock()
		select {
		case <-q.wake:
		case <-stop:
			return nil
		case <-till:
			q.mu.Lock()
			woken := !q.waiting // a push has just taken that on itself
			q.waiting = false
			q.mu.Unlock()
			if woken {
				<-q.wake
			}
			return out
		}
	}
}

func (q *fairQ) nextLocked() *pkt {
	for {
		l, fresh := &q.fresh, true
		if len(*l) == 0 {
			l, fresh = &q.old, false
			if len(*l) == 0 {
				return nil
			}
		}
		i := (*l)[0]
		f := &q.flows[i]
		if f.empty() {
			popFront(l)
			// a drained fresh flow passes once through old, or it could
			// starve the others by going idle and coming back
			if fresh && len(q.old) > 0 {
				f.state = 2
				q.old = append(q.old, i)
			} else {
				f.state = 0
			}
			continue
		}
		if f.credit <= 0 {
			f.credit += quantum
			popFront(l)
			f.state = 2
			q.old = append(q.old, i)
			continue
		}
		p := q.takeLocked(f)
		f.credit -= p.n
		return p
	}
}

func popFront(l *[]uint16) {
	n := copy(*l, (*l)[1:])
	*l = (*l)[:n]
}

const batchN = 64 // datagrams per system call

// pacer spaces sends to a rate; a sleep that ran over is caught up, by at most
// paceSlack.
const paceSlack = 2 * time.Millisecond

type pacer struct {
	perByte float64 // ns; 0 = no limit
	next    time.Time
}

func newPacer(mbit int) *pacer {
	if mbit <= 0 {
		return &pacer{}
	}
	return &pacer{perByte: 8000 / float64(mbit)}
}

// batchBytes is about half a millisecond of the rate: what one send may hold.
func (p *pacer) batchBytes() int {
	if p.perByte == 0 {
		return 1 << 20
	}
	return max(1, int(500_000/p.perByte))
}

// after books n bytes and returns how long to wait before the next send.
func (p *pacer) after(now time.Time, n int) time.Duration {
	if p.perByte == 0 {
		return 0
	}
	if low := now.Add(-paceSlack); p.next.Before(low) {
		p.next = low
	}
	p.next = p.next.Add(time.Duration(float64(n) * p.perByte))
	return p.next.Sub(now)
}

// napper lets packets gather when they come fast: one wake-up per packet costs
// more CPU than the packet itself (measured: half of it at 400 Mbit/s). Above
// napPPS packets a second the loop rests napFor between batches; a quiet path
// never waits.
//
// The rest is the kernel's (napExact): time.Sleep makes at least 1 ms of it in a
// process that is otherwise idle, as epoll counts in whole milliseconds, and
// every packet of the path, a light user's too, then waits for up to that on
// each of a round trip's four loops. HS2_TOU_NAP=go: as before stage 89c;
// 0: no rest at all.
const (
	napPPS = 4000
	napFor = 200 * time.Microsecond
)

var napHow = os.Getenv("HS2_TOU_NAP")

type napper struct {
	from time.Time
	n    int
	busy bool
}

// rest is for what after returned.
func (z *napper) rest(d time.Duration) {
	if d <= 0 {
		return
	}
	if napHow == "go" {
		time.Sleep(d)
		return
	}
	napExact(d)
}

// after books a batch of n and returns how long to rest.
func (z *napper) after(now time.Time, n int) time.Duration {
	z.n += n
	if d := now.Sub(z.from); d >= 10*time.Millisecond {
		z.busy = float64(z.n) >= napPPS*d.Seconds()
		z.from, z.n = now, 0
	}
	if z.busy && n < batchN && napHow != "0" {
		return napFor
	}
	return 0
}
