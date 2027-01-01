package tou

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// coarseOnly: the test is of the rule without HS2_VIA_FINE.
func coarseOnly(t *testing.T) {
	viaFine = false
	t.Cleanup(func() { viaFine = true })
}

// A path of three protocols on a made-up clock, with what the carriers' manager
// really sees of it: counts in lumps of 5 s (Iran's up to 5 s later), 4 to 5
// packets a second on an unused carrier, a dead one known after 4 s, probes of
// TCP every 15 s. HS2_FINE_SIM=N: N runs of each path, old rule and new.

const (
	simT = iota
	simU
	simG
)

type fineRoute struct {
	loss   [2]float64 // percent, Kharej to Iran and back
	loaded [2]float64 // ... more, only in use
	burst  *simBurst
	closed bool
	first6 bool // closed after the first packets of each connection
	rtt    float64
}

type simBurst struct {
	every    float64 // s, mean
	from, to time.Time
	pct      float64
}

func (b *simBurst) at(r *rand.Rand, now time.Time) float64 {
	if b == nil {
		return 0
	}
	if now.After(b.to) {
		b.from = now.Add(time.Duration((0.3 + 1.4*r.Float64()) * b.every * float64(time.Second)))
		b.to = b.from.Add(time.Duration(5+r.Intn(16)) * time.Second)
		b.pct = 3 + 8*r.Float64()
	}
	if now.Before(b.from) {
		return 0
	}
	return b.pct
}

type fineSim struct {
	r     *rand.Rand
	c     AutoConf
	u, g  Switch
	now   time.Time
	n     int
	rt    [3]fineRoute
	rate  [2]float64 // packets a second of the path's users
	talk  Talk
	usab  [3]time.Duration // how long open (>0) or closed (<0)
	pend  [3][2][2]float64 // counted, not yet told
	told  [3][2][2]float64 // told by Iran's carrier, on its way
	phase [6]int

	probeAt, probeEnd, probeFrom time.Time
	asked                        time.Time
	probeOK                      bool
	hist                         []simMove
	feed                         bool // probes through an unused young carrier (HS2_VIA_YOUNG)
	feedAt                       [3]time.Time
}

type simMove struct {
	at       time.Time
	from, to int
	why      string
}

func newFineSim(seed int64, start int) *fineSim {
	r := rand.New(rand.NewSource(seed))
	c, _ := AutoConf{}.Norm()
	m := &fineSim{r: r, c: c, now: time.Unix(1e9, 0), u: Switch{Score: true, Twice: true}, g: Switch{Score: true, Twice: true, GRE: true}}
	m.rate[0] = 40 * math.Pow(15, r.Float64()) // 40 to 600
	m.rate[1] = m.rate[0] * (0.4 + 0.4*r.Float64())
	for i := range m.phase {
		m.phase[i] = r.Intn(5)
	}
	m.probeAt = m.now.Add(time.Duration(r.Intn(15)) * time.Second)
	switch start {
	case simU:
		m.u.Take(m.now, "start")
	case simG:
		m.g.Take(m.now, "start")
	}
	for i := range m.rt {
		m.rt[i].rtt, m.usab[i] = 80, time.Minute
	}
	return m
}

func (m *fineSim) on() int {
	switch {
	case m.u.On:
		return simU
	case m.g.On:
		return simG
	}
	return simT
}

// lost is how many of n are, with a rate that is itself uneven.
func (m *fineSim) lost(n, pct float64) float64 {
	if pct <= 0 || n <= 0 {
		return 0
	}
	l := n * pct / 100 * (0.5 + m.r.Float64())
	if l > 30 {
		return min(n, max(0, math.Round(l+math.Sqrt(l)*m.r.NormFloat64())))
	}
	k, p, e := 0.0, 1.0, math.Exp(-l)
	for p *= m.r.Float64(); p > e; p *= m.r.Float64() {
		k++
	}
	return min(n, k)
}

func (m *fineSim) step() {
	m.now = m.now.Add(time.Second)
	m.n++
	on := m.on()
	m.u.Moved(m.now, time.Minute, 9e6, 1e6)
	m.g.Moved(m.now, time.Minute, 9e6, 1e6)
	var b [3]float64
	for i := range m.rt {
		b[i] = m.rt[i].burst.at(m.r, m.now)
	}
	pct := func(i, d int) float64 {
		l := m.rt[i].loss[d] + b[i]
		if on == i {
			l += m.rt[i].loaded[d]
		}
		return l
	}
	// TCP
	t := &m.rt[simT]
	segs := [2]float64{1, 1} // the warm links
	if on == simT {
		segs = m.rate
	}
	tcp := func(d int, n, bad float64) {
		for _, x := range []*Switch{&m.u, &m.g} {
			x.TCP(m.now, d, uint64(n), uint64(bad))
		}
	}
	heard := !t.closed
	if t.closed {
		if on == simT { // what was under way is sent again, ever more slowly
			tcp(0, 4, 3)
		}
		heard = !viaFine && t.first6 && m.n%3 == 0 // a new link's hello; the manager now knows better
	} else {
		for d := range 2 {
			tcp(d, segs[d], m.lost(segs[d], pct(simT, d)))
		}
	}
	if heard {
		m.u.TCPAlive()
	}
	if at := m.talk.Note(m.now, heard, true); viaFine && !at.IsZero() {
		m.u.PlainQuiet(at)
		if m.asked != at { // its own probe, beside one that may hang
			m.asked, m.probeEnd, m.probeAt = at, time.Time{}, m.now
		}
	}
	if !m.probeEnd.IsZero() && !m.now.Before(m.probeEnd) {
		m.probeEnd = time.Time{}
		m.u.Probed(m.probeFrom, m.probeOK)
		if m.probeOK {
			for d := range 2 {
				tcp(d, 95, m.lost(95, pct(simT, d)))
			}
		} else {
			tcp(0, 40, 40)
			tcp(1, 40, 40)
			if on == simT {
				m.probeAt = m.now.Add(3 * time.Second)
			}
		}
	}
	if m.probeEnd.IsZero() && !m.now.Before(m.probeAt) {
		m.probeFrom, m.probeAt, m.probeOK = m.now, m.now.Add(15*time.Second), !t.closed
		took := time.Second
		if t.closed {
			if took = 4 * time.Second; t.first6 {
				if took = 12 * time.Second; viaFine && !m.u.quietAt.IsZero() {
					took = 5 * time.Second
				}
			}
		}
		m.probeEnd = m.now.Add(took)
	}
	// the carriers
	var ok [3]bool
	for _, i := range []int{simU, simG} {
		x, sw := &m.rt[i], &m.u
		if i == simG {
			sw = &m.g
		}
		if x.closed {
			m.usab[i] = min(m.usab[i], 0) - time.Second
		} else {
			m.usab[i] = max(m.usab[i], 0) + time.Second
		}
		if ok[i] = m.usab[i] > -5*time.Second && m.usab[i] < 0 && sw.UpFor(m.now) > 0 || m.usab[i] >= 2*time.Second; !ok[i] {
			m.pend[i], m.told[i] = [2][2]float64{}, [2][2]float64{}
			sw.Carrier(m.now, nil)
			continue
		}
		sw.Carrier(m.now, &Status{RTTMs: x.rtt + 2*m.r.Float64(), MinRTTMs: x.rtt})
		for d := range 2 {
			n := 4.0
			if m.n%2 == 0 {
				n = 5
			}
			if on == i {
				n += m.rate[d]
			} else if m.feed && m.usab[i] >= 2*time.Second && m.usab[i] <= 150*time.Second && !m.now.Before(m.feedAt[i]) {
				if n += 95; d == 1 {
					m.feedAt[i] = m.now.Add(time.Duration(5+m.r.Intn(4)) * time.Second)
				}
			}
			if !x.closed {
				m.pend[i][d][0] += n
				m.pend[i][d][1] += m.lost(n, pct(i, d))
			}
			if (m.n+m.phase[2*(i-1)+d])%5 == 0 && !x.closed {
				if d == 0 {
					sw.UDPSent(m.now, m.c, 0, uint64(m.pend[i][d][0]), uint64(m.pend[i][d][1]))
				} else {
					m.told[i][d][0] += m.pend[i][d][0]
					m.told[i][d][1] += m.pend[i][d][1]
				}
				m.pend[i][d] = [2]float64{}
			}
			if d == 1 && (m.n+m.phase[4])%5 == 0 && m.told[i][d][0] > 0 {
				sw.UDPSent(m.now, m.c, 1, uint64(m.told[i][d][0]), uint64(m.told[i][d][1]))
				m.told[i][d] = [2]float64{}
			}
		}
	}
	if Tick3(m.now, m.c, &m.u, &m.g, ok[simU], 0, ok[simG], 0) {
		why := m.u.Why + "|" + m.g.Why
		if x := m.on(); x != on {
			m.hist = append(m.hist, simMove{m.now, on, x, why})
		}
	}
}

// cost is what a protocol in use loses in the long run: both ways, the worse counts.
func (m *fineSim) cost(i int) float64 {
	x := &m.rt[i]
	if x.closed {
		return 100
	}
	b := 0.0
	if x.burst != nil {
		b = 7 * 12.5 / (x.burst.every + 12.5)
	}
	return max(x.loss[0]+x.loaded[0], x.loss[1]+x.loaded[1]) + b + max(0, x.rtt-83)*fineRTT
}

type finePath struct {
	name  string
	start int
	hours float64
	young bool                          // the other carriers were shut until 60 to 120 s before the event
	set   func(m *fineSim)              // from the start
	event func(m *fineSim)              // after 20 minutes
	drift func(m *fineSim, s int)       // each second after it
	want  func(m *fineSim, on int) bool // the right choice; nil: stay
	limit float64                       // p90 of the time to it, s
	more  float64                       // changes an hour more than before that are right
}

func loss(p float64) [2]float64 { return [2]float64{p, p} }

func finePaths() []finePath {
	tcpShut := func(m *fineSim) { m.rt[simT].closed = true }
	is := func(x ...int) func(*fineSim, int) bool {
		return func(_ *fineSim, on int) bool {
			for _, y := range x {
				if on == y {
					return true
				}
			}
			return false
		}
	}
	ps := []finePath{
		{name: "GRE 1.7 UDP 0", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.7 }, want: is(simU), limit: 60},
		{name: "UDP up 1.7 GRE 0", start: simU, set: tcpShut, event: func(m *fineSim) { m.rt[simU].loss[1] = 1.7 }, want: is(simG), limit: 60},
		{name: "GRE 3.5 UDP 0.2", start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(0.2) }, event: func(m *fineSim) { m.rt[simG].loss[0] = 3.5 }, want: is(simU), limit: 60},
		{name: "GRE 1.8 UDP 0.8", start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(0.8); m.rt[simG].loss = loss(0.8) }, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.8 }, want: is(simU), limit: 300},
		{name: "GRE 1.0 UDP 0", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.0 }, want: is(simU), limit: 300},
		{name: "GRE 0.8 UDP 0.4", more: 0.25, start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(0.4); m.rt[simG].loss = loss(0.8) }},
		{name: "both 1.5", start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(1.5); m.rt[simG].loss = loss(1.5) }},
		{name: "both 0", start: simG, set: tcpShut},
		{name: "all three 1.5", start: simT, set: func(m *fineSim) {
			for i := range m.rt {
				m.rt[i].loss = loss(1.5)
			}
		}},
		{name: "1.5 only under load, both", more: 0.4, start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loaded = loss(1.5); m.rt[simG].loaded = loss(1.5) }},
		{name: "one burst on GRE", start: simG, set: tcpShut, event: func(m *fineSim) {
			m.rt[simG].burst = &simBurst{every: 1e6, from: m.now, to: m.now.Add(20 * time.Second), pct: 11}
		}},
		{name: "bursts on GRE each 90 s", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simG].burst = &simBurst{every: 90} }, want: is(simU), limit: 3600},
		{name: "bursts on both", start: simG, set: func(m *fineSim) {
			tcpShut(m)
			m.rt[simG].burst, m.rt[simU].burst = &simBurst{every: 90}, &simBurst{every: 90}
		}},
		{name: "UDP clean idle, 5 loaded; GRE 1.7", start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loaded = loss(5) }, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.7 }},
		{name: "UDP +25 ms, 0; GRE 1.1", start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].rtt = 105 }, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.1 }},
		{name: "GRE closes", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simG].closed = true }, want: is(simU), limit: 10},
		{name: "TCP closes", start: simT, event: func(m *fineSim) { m.rt[simT].closed = true }, want: is(simU, simG), limit: 10},
		{name: "TCP closes after 6 packets", start: simT, event: func(m *fineSim) { m.rt[simT].closed, m.rt[simT].first6 = true, true }, want: is(simU, simG), limit: 10},
		{name: "TCP opens at 0, GRE 0", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simT].closed = false }, want: is(simT), limit: 900},
		{name: "TCP opens at 1.8, GRE 0", start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simT].closed = false; m.rt[simT].loss = loss(1.8) }},
		{name: "TCP 1.7, carriers 0", start: simT, event: func(m *fineSim) { m.rt[simT].loss = loss(1.7) }, want: is(simU, simG), limit: 60},
		{name: "young GRE 1.7 UDP 0", young: true, start: simG, set: tcpShut, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.7 }, want: is(simU), limit: 60},
		{name: "young UDP up 1.7 GRE 0", young: true, start: simU, set: tcpShut, event: func(m *fineSim) { m.rt[simU].loss[1] = 1.7 }, want: is(simG), limit: 60},
		{name: "young GRE 3.5 UDP 0.2", young: true, start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(0.2) }, event: func(m *fineSim) { m.rt[simG].loss[0] = 3.5 }, want: is(simU), limit: 60},
		{name: "young TCP 1.7, carriers 0", young: true, start: simT, event: func(m *fineSim) { m.rt[simT].loss = loss(1.7) }, want: is(simU, simG), limit: 60},
		{name: "young both 1.5", young: true, start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loss = loss(1.5); m.rt[simG].loss = loss(1.5) }},
		{name: "young UDP clean idle, 5 loaded; GRE 1.7", young: true, start: simG, set: func(m *fineSim) { tcpShut(m); m.rt[simU].loaded = loss(5) }, event: func(m *fineSim) { m.rt[simG].loss[0] = 1.7 }},
		{name: "daily drift", start: simG, hours: 24, set: tcpShut, drift: func(m *fineSim, s int) {
			a := 2 * math.Pi * float64(s) / 86400
			m.rt[simG].loss, m.rt[simU].loss = loss(max(0, 2.5*math.Sin(a))), loss(max(0, -2.5*math.Sin(a)))
		}},
	}
	return ps
}

type fineRes struct {
	p50, p90, worse, perHour, wrongDay float64
	never, runs, maxWrong              int // maxWrong: the most in one day's run
	why                                map[string]int
}

func runFine(p finePath, runs int, hours float64, on bool) (res fineRes) {
	was := viaFine
	viaFine = on
	defer func() { viaFine = was }()
	var ts []float64
	moves, wrong, worse, secs := 0, 0, 0, 0
	if p.hours > 0 {
		hours = p.hours
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan bool, runtime.GOMAXPROCS(0))
	one := func(run int) {
		defer wg.Done()
		slots <- true
		defer func() { <-slots }()
		bad, all := 0, 0
		m := newFineSim(int64(run)*7919+1, p.start)
		if p.set != nil {
			p.set(m)
		}
		m.feed = on && p.young && os.Getenv("HS2_FINE_FEED") != "0"
		open, all20 := 60+m.r.Intn(61), 1200+m.r.Intn(60)
		for i := range all20 {
			for c := range m.rt {
				if p.young && c != p.start && c != simT {
					m.rt[c].closed = i > 300 && i < all20-open
				}
			}
			m.step()
		}
		m.hist = nil
		start := m.now
		if p.event != nil {
			p.event(m)
		}
		t, mine := -1.0, 0
		for s := range int(hours * 3600) {
			if p.drift != nil {
				p.drift(m, s)
			}
			from, n := m.on(), len(m.hist)
			was := m.cost(from)
			m.step()
			now := m.on()
			if len(m.hist) > n && was < 100 && m.cost(now) > was+0.3 {
				mine++
			}
			best := min(m.cost(0), m.cost(1), m.cost(2))
			all++
			if m.cost(now) > best+0.6 {
				bad++
			}
			if p.want != nil && t < 0 && p.want(m, now) {
				t = m.now.Sub(start).Seconds()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		worse, secs = worse+bad, secs+all
		moves, wrong = moves+len(m.hist), wrong+mine
		res.maxWrong = max(res.maxWrong, mine)
		if os.Getenv("HS2_FINE_WHY") != "" && p.want == nil {
			for _, x := range m.hist {
				fmt.Println(p.name, run, x.at.Sub(start), int(m.rate[0]), int(m.rate[1]), x.why)
			}
		}
		if p.want != nil {
			if t < 0 {
				res.never++
				t = math.Inf(1)
			}
			ts = append(ts, t)
		}
	}
	for run := range runs {
		wg.Add(1)
		go one(run)
	}
	wg.Wait()
	h := float64(runs) * hours
	res.runs, res.perHour, res.wrongDay, res.worse = runs, float64(moves)/h, 24*float64(wrong)/h, 100*float64(worse)/float64(secs)
	if sort.Float64s(ts); len(ts) > 0 {
		res.p50, res.p90 = ts[len(ts)/2], ts[min(len(ts)-1, len(ts)*9/10)]
	}
	return
}

func TestFineSim(t *testing.T) {
	runs, hours := 12, 1.5
	if n, _ := strconv.Atoi(os.Getenv("HS2_FINE_SIM")); n > 0 {
		runs, hours = n, 3
	}
	if h, _ := strconv.ParseFloat(os.Getenv("HS2_FINE_HOURS"), 64); h > 0 {
		hours = h
	}
	t.Logf("%-36s %-4s %7s %7s %6s %8s %8s %9s %4s %5s", "path", "rule", "p50 s", "p90 s", "never", "worse %", "moves/h", "wrong/day", "max", "runs")
	for _, p := range finePaths() {
		if !regexp.MustCompile(os.Getenv("HS2_FINE_PATH")).MatchString(p.name) {
			continue
		}
		n := runs
		if p.hours > 0 {
			n = max(runs/8, 2)
		}
		var rs [2]fineRes
		for i, on := range []bool{false, true} {
			r := runFine(p, n, hours, on)
			rs[i] = r
			f := func(x float64) string {
				if p.want == nil {
					return "-"
				}
				return fmt.Sprintf("%.0f", x)
			}
			t.Logf("%-36s %-4s %7s %7s %6d %8.2f %8.3f %9.2f %4d %5d", p.name, []string{"old", "new"}[i], f(r.p50), f(r.p90), r.never, r.worse, r.perHour, r.wrongDay, r.maxWrong, r.runs)
		}
		if r := rs[1]; p.limit > 0 && r.p90 > p.limit {
			t.Errorf("%s: p90 %.0f s, limit %.0f", p.name, r.p90, p.limit)
		} else if r.maxWrong > 1 && (hours <= 24 || p.hours > 0) {
			t.Errorf("%s: %d wrong moves in one run", p.name, r.maxWrong)
		} else if p.want == nil && p.event == nil && p.drift == nil && r.perHour > rs[0].perHour+p.more {
			t.Errorf("%s: %.3f changes an hour, %.3f before", p.name, r.perHour, rs[0].perHour)
		}
	}
}
