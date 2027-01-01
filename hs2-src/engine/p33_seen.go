package engine

// p33 HS2_P33_SEEN (default on; log and status only, no wire change, no lock
// on a data path). The l532 ttfb line mixes the tunnel with the user's target
// and the TCP links with those inside the UDP carrier. A line of its own, on
// each side, takes them apart:
//
//	p33 light 60s | req over tcp n p50/p90/p99/max | req over udp ... | tunnel over tcp ... | tunnel over udp ... (ms)
//	p33 target 60s | dial n ... | answer n ... | answer to tcp ... | answer to udp ... | unanswered N (ms)
//
//	req (Iran)      the request -> its first response byte, as l532's req, by
//	                the carrier of the link the conn's first sub was opened on
//	                (a hedge or rescue sub may have brought the byte)
//	tunnel (Iran)   the same of the l559 probe conns only: the exit itself
//	                answers those, so it is the tunnel's own share
//	dial (Kharej)   the TCP dial to the target, failed ones too
//	answer (Kharej) the request's first byte handed to the target's socket ->
//	                the first byte the target answers; no tunnel in it
//	unanswered      conns that ended with a request and no answer byte: they
//	                are in no percentile
//
// Percentiles of different rows do not add up (they are not of one conn).
//
// Cost: on Iran one look at the first sub per conn, and per answer one more
// atomic add; on Kharej two or three clock reads per conn and one atomic load
// per relayed chunk. l532S/l532W are unused on Kharej otherwise; there the
// states are 3 armed, 4 the request went out, 5 done.
import (
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var p33On = envBoolDefault("HS2_P33_SEEN", true)

const (
	p33ReqTCP = iota
	p33ReqUDP
	p33TunTCP
	p33TunUDP
	p33Dial
	p33Ans
	p33AnsTCP
	p33AnsUDP
	p33N
)

var p33Name = [p33N]string{"req over tcp", "req over udp", "tunnel over tcp", "tunnel over udp", "dial", "answer", "answer to tcp", "answer to udp"}

const (
	p33Armed = 3 + iota
	p33Asked
	p33Done
)

var p33Stat struct {
	h     [p33N]l532Hist
	max   [p33N]atomic.Uint64
	unans atomic.Uint64
	last  atomic.Pointer[P33Light]
}

var p33Once sync.Once

func p33Obs(k int, us uint64) {
	p33Stat.h[k].observe(us)
	mx := &p33Stat.max[k]
	for {
		o := mx.Load()
		if us <= o || mx.CompareAndSwap(o, us) {
			return
		}
	}
}

func p33Start() { p33Once.Do(func() { go p33Loop() }) }

// p33FirstUDP: is the conn's first sub on a link inside the UDP carrier?
func (m *mConn) p33FirstUDP() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.subs) == 0 {
		return false
	}
	mtr := dcSubMeter(m.subs[0])
	return mtr != nil && mtr.udp
}

// --- Iran ---

// p33User is the l559 probe's end of the pipe; via: 1 tcp, 2 udp.
type p33User struct {
	net.Conn
	via atomic.Int32
	l80 *l80Rec // HS2_L80_SLOWPROBE (l80_slowprobe.go); nil: off
}

// p33Edge notes the first sub's carrier, right after the open.
func (m *mConn) p33Edge(user any) {
	if !p33On {
		return
	}
	p33Start()
	v := int32(1)
	if m.p33FirstUDP() {
		v = 2
	}
	m.p33Via.Store(v)
	if u, ok := user.(*p33User); ok {
		u.via.Store(v)
	}
}

// p33ObsVia adds to row tcp, or to the udp one after it; via 0 (not known) to none.
func p33ObsVia(tcp int, via int32, us uint64) {
	if via > 0 {
		p33Obs(tcp+int(via)-1, us)
	}
}

// --- Kharej ---

// p33Exit arms the conn once its target is dialed (t0: the dial's start).
func (m *mConn) p33Exit(t0 time.Time, probe bool, err error) {
	if !p33On || probe {
		return
	}
	p33Start()
	p33Obs(p33Dial, l532Us(int64(time.Since(t0))))
	if err != nil {
		return
	}
	if m.p33FirstUDP() {
		m.p33Via.Store(2)
	} else {
		m.p33Via.Store(1)
	}
	m.l532S.Store(p33Armed)
}

func (t exitTarget) Write(p []byte) (int, error) {
	if m := t.mc; m.l532S.Load() == p33Armed {
		m.l532W.Store(monoNano(time.Now()))
		m.l532S.CompareAndSwap(p33Armed, p33Asked)
	}
	return t.Conn.Write(p)
}

func (t exitTarget) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if n > 0 {
		m := t.mc
		if s := m.l532S.Load(); s == p33Armed && m.l532S.CompareAndSwap(p33Armed, p33Done) {
			return n, err // the target spoke first
		} else if (s == p33Asked || s == p33Armed) && m.l532S.CompareAndSwap(p33Asked, p33Done) {
			us := l532Us(monoNano(time.Now()) - m.l532W.Load())
			p33Obs(p33Ans, us)
			p33ObsVia(p33AnsTCP, m.p33Via.Load(), us)
		}
	}
	return n, err
}

// p33ExitEnd: the conn's relay is over.
func (m *mConn) p33ExitEnd() {
	if m.l532S.Load() == p33Asked && m.l532S.CompareAndSwap(p33Asked, p33Done) {
		p33Stat.unans.Add(1)
	}
}

// --- the line and the status ---

// P33Row is one row of the last minute, in ms.
type P33Row struct {
	N   uint64  `json:"n"`
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// P33Light is the last full minute, for the status file.
type P33Light struct {
	At         int64             `json:"at"` // unix s
	Rows       map[string]P33Row `json:"rows"`
	Unanswered uint64            `json:"unanswered,omitempty"`
}

// P33Last is the last minute's numbers (nil: none yet, or off).
func P33Last() *P33Light { return p33Stat.last.Load() }

type p33Prev struct {
	h     [p33N]l532Snap
	unans uint64
}

func p33Loop() {
	var last p33Prev
	for range time.Tick(l532Period) {
		for _, s := range p33Lines(&last) {
			log.Print(s)
		}
	}
}

// p33Lines builds the minute's line(s): Iran's rows and Kharej's, each only
// if something was counted.
func p33Lines(last *p33Prev) (out []string) {
	st := &P33Light{At: time.Now().Unix(), Rows: map[string]P33Row{}}
	var row [p33N]P33Row
	for k := range row {
		s := p33Stat.h[k].snapshot()
		d := s.Sub(last.h[k])
		last.h[k] = s
		mx := p33Stat.max[k].Swap(0)
		q := func(q float64) float64 {
			v, _ := d.Quantile(q)
			if mx != 0 && v > mx {
				v = mx
			}
			return float64(v/100) / 10
		}
		if n := d.Count(); n > 0 {
			row[k] = P33Row{N: n, P50: q(.5), P90: q(.9), P99: q(.99), Max: float64(mx/100) / 10}
			st.Rows[p33Name[k]] = row[k]
		}
	}
	u := p33Stat.unans.Load()
	st.Unanswered, last.unans = u-last.unans, u
	line := func(name string, from, to int, extra string) {
		var b strings.Builder
		fmt.Fprintf(&b, "p33 %s %ds", name, int(l532Period/time.Second))
		for k := from; k < to; k++ {
			r := row[k]
			fmt.Fprintf(&b, " | %s n=%d p50/p90/p99/max %.1f/%.1f/%.1f/%.1f", p33Name[k], r.N, r.P50, r.P90, r.P99, r.Max)
		}
		out = append(out, b.String()+extra+" (ms)")
	}
	if row[p33ReqTCP].N+row[p33ReqUDP].N+row[p33TunTCP].N+row[p33TunUDP].N > 0 {
		line("light", p33ReqTCP, p33Dial, "")
	}
	if row[p33Dial].N+row[p33Ans].N+st.Unanswered > 0 {
		line("target", p33Dial, p33N, fmt.Sprintf(" | unanswered %d", st.Unanswered))
	}
	p33Stat.last.Store(st)
	return out
}
