package engine

// l532 HS2_L532_TTFB (default on; the Iran edge; log only, no wire change).
//
// The light user's latency in production: for every user mConn on Iran, the
// time to its first response byte, in lock-free log histograms (l532Hist: 16
// buckets per power of two, atomic adds), one log line a minute:
//
//	l532 ttfb 60s n=N full p50/p90/p99/p999/max ms | req ... | open ... |
//	v4 n p50/p90/p99 | v6 ... | first ... | hedge ... | capw ... | heavy N
//
//	full  = accept (serveUserMConn) -> first response byte received
//	open  = accept -> the mConn's first sub opened (pick, capwait, open)
//	req   = the first app Write (the request) -> first response byte
//	        (tunnel round trip + exit target dial + target answer)
//	v4/v6 = full, split by the family of the sub link that brought the byte
//	first/hedge = full, split by the sub that brought it: the first sub
//	        (idx 0) or a later (hedge) one
//	capw  = full of the conns one of whose picks waited for a b457 cap slot
//
// A conn already heavy (b311Heavy) at its first byte is left out (counted in
// "heavy"). Server-first protocols count in full but not in req (no request).
//
// Cost: per conn one clock read at the accept, one at the first Write, one
// at the first byte, and a few atomic adds; per Write / received chunk one
// atomic load. No lock, no allocation per conn.
import (
	"fmt"
	"log"
	"math/bits"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var l532On = envBoolDefault("HS2_L532_TTFB", true)

// l532Port (HS2_L532_PORT, lab only; 0 = every port) counts one forward
// port only, to check the line against a probe on that port.
var l532Port, _ = strconv.Atoi(os.Getenv("HS2_L532_PORT"))

// l532Period is the log interval (var for tests).
var l532Period = 60 * time.Second

const (
	l532Full = iota
	l532Req
	l532Open
	l532V4
	l532V6
	l532First
	l532Hedge
	l532Capw
	l532Idle // l559: accept -> the first app Write (the client's own wait, not the tunnel)
	l532N
)

var l532Name = [l532N]string{"full", "req", "open", "v4", "v6", "first", "hedge", "capw", "idle"}

var l532Stat struct {
	h     [l532N]l532Hist      // µs
	max   [l532N]atomic.Uint64 // µs, since the last line
	heavy atomic.Uint64
}

var l532Once sync.Once

func l532Obs(k int, us uint64) {
	l532Stat.h[k].observe(us)
	mx := &l532Stat.max[k]
	for {
		o := mx.Load()
		if us <= o || mx.CompareAndSwap(o, us) {
			return
		}
	}
}

// l532Start arms the counter for mc: t0 the accept, opened the first sub's
// open (now). Iran only.
func (m *mConn) l532Start(t0 time.Time, port int) {
	if !l532On || m == nil || !m.iran || (l532Port != 0 && port != l532Port) || port == l559Port {
		return
	}
	l532Once.Do(func() { go l532Loop() })
	a := monoNano(t0)
	m.l532A.Store(a)
	l532Obs(l532Open, l532Us(monoNano(time.Now())-a))
	m.l532S.CompareAndSwap(0, 1) // 2: a byte came before the arm (dropped)
}

// l532Write marks the first app Write (the request).
func (m *mConn) l532Write() {
	if m.l532S.Load() == 1 && m.l532W.Load() == 0 {
		m.l532W.CompareAndSwap(0, monoNano(time.Now()))
	}
}

// l532Rx records the first response byte; s is the sub that brought it (nil:
// a hedge copy, b469m H6).
func (m *mConn) l532Rx(s *msub) {
	if st := m.l532S.Load(); st != 1 {
		if st == 0 && m.iran {
			m.l532S.CompareAndSwap(0, 2)
		}
		return
	}
	if !m.l532S.CompareAndSwap(1, 2) {
		return
	}
	if m.b311Heavy.Load() {
		l532Stat.heavy.Add(1)
		return
	}
	now := monoNano(time.Now())
	full := l532Us(now - m.l532A.Load())
	l532Obs(l532Full, full)
	if w := m.l532W.Load(); w != 0 {
		l532Obs(l532Req, l532Us(now-w))
		p33ObsVia(p33ReqTCP, m.p33Via.Load(), l532Us(now-w))
		l532Obs(l532Idle, l532Us(w-m.l532A.Load())) // l559
	}
	if s == nil || s.idx > 0 {
		l532Obs(l532Hedge, full)
	} else {
		l532Obs(l532First, full)
	}
	if s != nil {
		if mtr := dcSubMeter(s); mtr != nil && mtr.path != "" {
			if strings.IndexByte(mtr.path, ':') >= 0 {
				l532Obs(l532V6, full)
			} else {
				l532Obs(l532V4, full)
			}
		}
	}
	if m.b449capEnd.Load() != 0 {
		l532Obs(l532Capw, full)
	}
}

func l532Us(ns int64) uint64 {
	if ns < 0 {
		return 0
	}
	return uint64(ns / 1000)
}

func l532Loop() {
	var last [l532N]l532Snap
	var lastHeavy uint64
	for range time.Tick(l532Period) {
		if s := l532Line(&last, &lastHeavy); s != "" {
			log.Print(s)
		}
	}
}

// l532Line builds the minute's line from the histograms' deltas ("" when no
// conn got its first byte).
func l532Line(last *[l532N]l532Snap, lastHeavy *uint64) string {
	var d [l532N]l532Snap
	var mx [l532N]uint64
	for k := range d {
		s := l532Stat.h[k].snapshot()
		d[k] = s.Sub(last[k])
		last[k] = s
		mx[k] = l532Stat.max[k].Swap(0)
	}
	hv := l532Stat.heavy.Load()
	dh := hv - *lastHeavy
	*lastHeavy = hv
	n := d[l532Full].Count()
	if n == 0 && dh == 0 {
		return ""
	}
	ms := func(k int, q float64) string { // interpolated, never over the max
		v, ok := d[k].Quantile(q)
		if mx[k] != 0 && v > mx[k] {
			v = mx[k]
		}
		if !ok {
			return "-"
		}
		return fmt.Sprintf("%.1f", float64(v)/1000)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "l532 ttfb %ds n=%d", int(l532Period/time.Second), n)
	for _, k := range []int{l532Full, l532Req, l532Open} {
		fmt.Fprintf(&b, " | %s p50/p90/p99/p999/max %s/%s/%s/%s/%.1f", l532Name[k], ms(k, .5), ms(k, .9), ms(k, .99), ms(k, .999), float64(mx[k])/1000)
	}
	for k := l532V4; k < l532N; k++ {
		fmt.Fprintf(&b, " | %s n=%d p50/p90/p99 %s/%s/%s", l532Name[k], d[k].Count(), ms(k, .5), ms(k, .9), ms(k, .99))
	}
	// l559: the share of conns whose answer came under each bound (req: from
	// the request, the client's own wait left out); a tail of long-poll
	// answers moves it by its own share only, while p90 jumps to their delay
	fmt.Fprintf(&b, " | req<200/<500/<1s/<3s %s/%s/%s/%s %%", l559Share(d[l532Req], 200e3, 0), l559Share(d[l532Req], 500e3, 0), l559Share(d[l532Req], 1e6, 0), l559Share(d[l532Req], 3e6, 0))
	fmt.Fprintf(&b, " | heavy %d (ms)", dh)
	return b.String()
}

// l532Hist: 16 log buckets per power of two over µs (each ~4 % wide; a
// percentile read back, interpolated inside its bucket, is within ~2 %),
// up to 2^36 µs; atomic adds only.
const (
	l532Sub     = 16
	l532Buckets = l532Sub * 37
)

type l532Hist struct{ b [l532Buckets]atomic.Uint64 }

type l532Snap [l532Buckets]uint64

func l532Bucket(v uint64) int {
	if v < l532Sub {
		return int(v)
	}
	e := bits.Len64(v) - 1 // v in [2^e, 2^(e+1)), e >= 4
	i := (e-3)*l532Sub + int((v>>(e-4))&(l532Sub-1))
	if i >= l532Buckets {
		i = l532Buckets - 1
	}
	return i
}

// l532Lo is the lowest value of bucket i, and its width.
func l532Lo(i int) (lo, w uint64) {
	if i < l532Sub {
		return uint64(i), 1
	}
	e := i/l532Sub + 3
	sub := uint64(i % l532Sub)
	w = uint64(1) << (e - 4)
	return uint64(1)<<e + sub*w, w
}

func (h *l532Hist) observe(v uint64) { h.b[l532Bucket(v)].Add(1) }

func (h *l532Hist) snapshot() (s l532Snap) {
	for i := range h.b {
		s[i] = h.b[i].Load()
	}
	return s
}

func (s l532Snap) Sub(old l532Snap) (d l532Snap) {
	for i := range s {
		d[i] = s[i] - old[i]
	}
	return d
}

func (s l532Snap) Count() (n uint64) {
	for _, c := range s {
		n += c
	}
	return n
}

// Quantile (q 0..1) with linear interpolation inside the bucket.
func (s l532Snap) Quantile(q float64) (uint64, bool) {
	n := s.Count()
	if n == 0 {
		return 0, false
	}
	rank := q * float64(n)
	var acc float64
	for i, c := range s {
		if c == 0 {
			continue
		}
		if acc+float64(c) >= rank {
			lo, w := l532Lo(i)
			f := (rank - acc) / float64(c)
			return lo + uint64(f*float64(w)), true
		}
		acc += float64(c)
	}
	lo, w := l532Lo(l532Buckets - 1)
	return lo + w, true
}
