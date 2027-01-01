package tou

import (
	"bytes"
	"math"
	mrand "math/rand/v2"
	"testing"
	"time"
)

// fecPair: i sends with repair set for loss p.
func fecPair(t testing.TB, p float64) (i, r *link, tx *fecTx, now time.Time) {
	i, r = pair(t, true)
	now = time.Now()
	i.fec.loss.Store(math.Float64bits(p))
	tx = &fecTx{l: i}
	tx.turn(now)
	return
}

func ipSum(b []byte) []byte { // tcpPkt leaves it out
	s := make([]byte, 2048)
	n := toShard(s, b)
	return fromShard(s[:n], [4]byte(b[12:16]), [4]byte(b[16:20]))
}

// fecSend is the send loop's part for one packet: the data, then what is due.
func fecSend(tx *fecTx, in []byte, now time.Time) (out [][]byte) {
	l := tx.l
	if in != nil {
		p := new(pkt)
		p.n = copy(p.buf[nonceLen+hdrLen:], in)
		ctr, nonce := l.ctr.Add(1), make([]byte, nonceLen)
		for k := range nonce {
			nonce[k] = byte(mrand.Uint32())
		}
		tx.note(p.inner(), ctr, now)
		out = append(out, clone(l.sealAs(p, l.cur.Load(), nonce, l.ms(now), ctr)))
	}
	tx.due(now)
	for _, b := range tx.out {
		out = append(out, clone(b))
	}
	tx.sent()
	return
}

func TestFecNeed(t *testing.T) {
	for _, p := range []float64{0.015, 0.03, 0.05, 0.07, 0.1} {
		for _, k := range []int{1, 3, 10, fecK} {
			m := fecNeed(k, p)
			lost, all := 0, 0
			rnd := mrand.New(mrand.NewPCG(1, 2))
			for range 200_000 / k {
				bad, badData := 0, 0
				for j := range k + m {
					if rnd.Float64() < p {
						bad++
						if j < k {
							badData++
						}
					}
				}
				if all += k; bad > m {
					lost += badData
				}
			}
			left := float64(lost) / float64(all)
			t.Logf("loss %.1f%%: %d+%d leaves %.3f%%", 100*p, k, m, 100*left)
			if left > 0.005 {
				t.Errorf("loss %v: %d+%d leaves %v", p, k, m, left)
			}
		}
		if m := fecNeed(fecK, p); p <= 0.07 && float64(m)/fecK > 0.35 {
			t.Error("too much parity", p, m)
		}
	}
}

// Random loss, reordering and repeats: every packet at most once, unaltered,
// and hardly any missing.
func TestFecRepairs(t *testing.T) {
	for _, loss := range []float64{0.03, 0.07} {
		i, r, tx, now := fecPair(t, loss)
		rnd := mrand.New(mrand.NewPCG(3, 4))
		const n = 40_000
		want := map[uint32][]byte{}
		got, missing, data, extra := 0, 0, 0, 0
		take := func(b []byte) {
			if b == nil {
				return
			}
			k := uint32(b[24])<<24 | uint32(b[25])<<16 | uint32(b[26])<<8 | uint32(b[27])
			w := want[k]
			if w == nil || !bytes.Equal(w, b) {
				t.Fatalf("loss %v: packet %d twice or altered", loss, k)
			}
			delete(want, k)
			got++
		}
		var held, old [][]byte
		feed := func(m []byte) {
			if rnd.Float64() < loss {
				return
			}
			if rnd.IntN(200) == 0 { // comes late
				held = append(held, m)
				return
			}
			old = append(old, clone(m))
			b, _ := r.handle(m, i.p.local, now)
			take(b)
			for _, b := range r.takeFixed(nil) {
				take(b)
			}
		}
		for k := range uint32(n) {
			size := []int{40, 52, 120, 250, 600, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU, i.p.innerMTU}[rnd.IntN(12)]
			b := tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, size)
			b[24], b[25], b[26], b[27] = byte(k>>24), byte(k>>16), byte(k>>8), byte(k)
			b = ipSum(b)
			want[k] = b
			now = now.Add(100 * time.Microsecond)
			ms := fecSend(tx, b, now)
			data += len(ms[0])
			for _, m := range ms[1:] {
				if len(m)+i.p.outerIPUDPSize > i.p.OuterMTU {
					t.Fatal("too long", len(m))
				}
				extra += len(m)
			}
			for _, m := range ms {
				feed(m)
			}
			if len(held) > 5 {
				h := held
				held = nil
				for _, m := range h {
					feed(m)
				}
			}
			if len(old) > 500 { // all of it once more
				for _, m := range old {
					if b, _ := r.handle(m, i.p.local, now); b != nil || len(r.takeFixed(nil)) > 0 {
						t.Fatal("a repeat was delivered")
					}
				}
				old = nil
			}
		}
		missing = len(want)
		t.Logf("loss %.0f%%: left %.3f%%, extra %.1f%%, rebuilt %d, by copy %d", 100*loss, 100*float64(missing)/n, 100*float64(extra)/float64(data), r.c.FecRebuilt.Load(), r.c.FecCopied.Load())
		if got+missing != n || float64(missing)/n > 0.005 || float64(extra)/float64(data) > 0.35 {
			t.Fatal("not good enough")
		}
		raw := 1 - float64(r.h.rxCount.Load()-r.h.fixed.Load())/float64(n)
		if math.Abs(raw-loss) > 0.01 {
			t.Fatal("raw loss read as", raw)
		}
	}
}

// pings runs n pings each way over a route that loses the given share, with
// data counters in between.
func fecPings(i, r *link, n int, loss float64, now *time.Time, rnd *mrand.Rand) {
	lost := func() bool { return rnd.Float64() < loss }
	for range n {
		*now = now.Add(500 * time.Millisecond)
		for range 400 {
			if m := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 60), *now); !lost() {
				r.handle(m, i.p.local, *now)
			}
		}
		if m := i.ping(false, *now); !lost() {
			if _, a := r.handle(m, i.p.local, *now); a != nil {
				i.handle(a, r.p.local, now.Add(50*time.Millisecond))
			}
		}
	}
}

func TestFecTurns(t *testing.T) {
	rnd := mrand.New(mrand.NewPCG(5, 6))
	i, r := pair(t, true)
	now := time.Now()
	if fecPings(i, r, 200, 0.004, &now, rnd); i.fec.rate() != 0 || i.fec.Turns != 0 {
		t.Fatal("on at 0.4%")
	}
	if s := i.status(now); s.Fec == nil || s.Fec.On {
		t.Fatalf("%+v", s.Fec)
	}
	for n := 0; n < 20 && i.fec.rate() == 0; n++ {
		fecPings(i, r, 1, 0.07, &now, rnd)
	}
	if p := i.fec.rate(); p < 0.05 || p > 0.1 {
		t.Fatal("at 7% it is set for", p)
	}
	if s := i.status(now); !s.Fec.On || s.TxRawPct < 4 || r.fec.rate() != 0 {
		t.Fatalf("%+v", s.Fec)
	}
	// dataMsg repairs nothing: useless, so it stops in the end
	if fecPings(i, r, 60, 0.07, &now, rnd); i.fec.GivenUp == 0 {
		t.Fatal("useless and still on")
	}
	i, r = pair(t, true)
	fecPings(i, r, 8, 0.07, &now, rnd)
	if i.fec.rate() == 0 {
		t.Fatal("off at 7%")
	}
	if fecPings(i, r, 100, 0.001, &now, rnd); i.fec.rate() != 0 {
		t.Fatal("still on at 0.1%")
	}
}

// quiet is n pings each way, no data; every packet of i is lost with loss.
func fecQuiet(i, r *link, n int, loss float64, now *time.Time, rnd *mrand.Rand) (took int) {
	lost := func() bool { return rnd.Float64() < loss }
	for k := range n {
		if i.fec.rate() != 0 {
			return k
		}
		*now = now.Add(450 * time.Millisecond)
		if m := i.ping(false, *now); !lost() {
			if _, a := r.handle(m, i.p.local, *now); a != nil {
				i.handle(a, r.p.local, now.Add(50*time.Millisecond))
			}
		}
		if _, a := i.handle(r.ping(false, *now), r.p.local, *now); a != nil && !lost() {
			r.handle(a, i.p.local, now.Add(50*time.Millisecond))
		}
	}
	return n
}

// A path with pings only turns repair on soon, a good one does not, and a new
// session towards a lossy peer starts with it.
func TestFecQuiet(t *testing.T) {
	rnd := mrand.New(mrand.NewPCG(11, 12))
	now := time.Now()
	sum, most := 0, 0
	for range 200 {
		i, r := pair(t, true)
		n := fecQuiet(i, r, 400, 0.07, &now, rnd)
		if n == 400 {
			t.Fatal("never on at 7%")
		}
		sum, most = sum+n, max(most, n)
	}
	t.Logf("7%%: on after %d pings on average, %d at most", sum/200, most)
	if sum/200 > 60 {
		t.Error("late")
	}
	on := 0
	for range 50 {
		i, r := pair(t, true)
		if fecQuiet(i, r, 2000, 0.003, &now, rnd); i.fec.Turns > 0 { // a quarter of an hour
			on++
		}
	}
	if t.Logf("0.3%%: on in %d of 50", on); on > 5 {
		t.Error("on without need")
	}
	i, r := pair(t, true)
	if fecQuiet(i, r, 2000, 0, &now, rnd); i.fec.Turns > 0 {
		t.Error("on at 0%")
	}
	i.fec.p = 0.07
	i.fec.turnOn()
	i.fec.reset()
	if i.fec.rate() != 0 || i.fec.peer.Load() {
		t.Error("on before the peer said anything")
	}
	if i.fec.meet(time.Now()); i.fec.rate() < 0.06 {
		t.Error("the last session's loss is forgotten")
	}
	i.fec.reset()
	if i.fec.meet(time.Now().Add(fecKeep + time.Second)); i.fec.rate() != 0 {
		t.Error("remembered for too long")
	}
	n := 0
	for k := range 200 {
		if i.fec.look(i.fec.met.Add(time.Duration(k) * 50 * time.Millisecond)) {
			n++
		}
	}
	if n == 0 || n > fecLookN {
		t.Error(n, "pings to look")
	}
}

// A standing queue: repair comes later and goes sooner; where it helps, what
// was held against it is forgotten.
func TestFecQueued(t *testing.T) {
	defer func(v bool) { fecBurstOn = v }(fecBurstOn)
	fecBurstOn = false // burst_test.go has the rest
	run := func(rtt time.Duration, left float64, n int) (c *fecCtl, on, off int) {
		c = &fecCtl{}
		now := time.Now()
		c.meet(now)
		c.heard(now, 80*time.Millisecond, 1000, 1000, 1000)
		for k := 1; k <= n; k++ {
			x := uint64(k)
			now = now.Add(1100 * time.Millisecond)
			c.heard(now, rtt, 1000+1000*x, 1000+930*x, 1000+1000*x-uint64(70*left*float64(k)))
			if on == 0 && c.rate() > 0 {
				on = k
			} else if on > 0 && off == 0 && c.rate() == 0 {
				off = k
			}
		}
		return
	}
	if _, on, off := run(81*time.Millisecond, 1, 20); on != 3 || off != 8 {
		t.Error("no queue:", on, off)
	}
	if c, on, off := run(120*time.Millisecond, 1, 20); on != 8 || off != 10 || c.sulk != fecSulk {
		t.Error("queue:", on, off, c.sulk)
	}
	if _, on, off := run(120*time.Millisecond, 0.1, 100); on != 8 || off != 0 {
		t.Error("queue, but it helps:", on, off)
	}
	c, _, _ := run(81*time.Millisecond, 0.1, 10)
	c.sulk = 8 * time.Minute
	now := c.at
	for k := uint64(11); k < 100; k++ {
		now = now.Add(1100 * time.Millisecond)
		c.heard(now, 81*time.Millisecond, 1000+1000*k, 1000+930*k, 1000+995*k)
	}
	if c.sulk != 0 {
		t.Error("held against it:", c.sulk)
	}
}

// An older peer, or one with HS2_TOU_FEC=0, says nothing of repair: it is
// never used towards it, and it opens all it gets.
func TestFecOldPeer(t *testing.T) {
	defer func(v bool) { fecOn = v }(fecOn)
	rnd := mrand.New(mrand.NewPCG(7, 8))
	i, r := pair(t, true)
	now := time.Now()
	for range 100 {
		now = now.Add(500 * time.Millisecond)
		for range 400 {
			if m := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 60), now); rnd.Float64() > 0.07 {
				r.handle(m, i.p.local, now)
			}
		}
		fecOn = true
		m := i.ping(false, now)
		fecOn = false
		_, a := r.handle(m, i.p.local, now)
		if f, err := open(i.cur.Load().rx, clone(a), i.cur.Load().rxAAD); err != nil || len(bytes.Trim(f.tail, "\x00")) != 0 || len(f.body) != 24 {
			t.Fatal("the old peer's pong", err)
		}
		fecOn = true
		i.handle(a, r.p.local, now)
	}
	if i.fec.peer.Load() || i.fec.rate() != 0 || i.status(now).Fec != nil || i.status(now).TxLossPct < 4 {
		t.Fatal("repair towards an old peer")
	}
}

// What a hostile (authenticated) peer may send costs no crash and bounded memory.
func FuzzFecParity(f *testing.F) {
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 3, 1, 1, 2, 3, 4, 5, 6, 7, 8}, uint64(5))
	i, r := pair(f, true)
	now := time.Now()
	for range 100 {
		r.handle(dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now), i.p.local, now)
	}
	f.Fuzz(func(t *testing.T, b []byte, ctr uint64) {
		b = b[:min(len(b), 1440)]
		for _, c := range []uint64{ctr, ctr % 128} {
			e := i.cur.Load()
			m := i.controlAs(e.tx, tParity, b, nil, 0, e.txAAD, c, now)
			if in, rep := r.handle(m, i.p.local, now); in != nil || rep != nil {
				t.Fatal("answered")
			}
			for _, x := range r.takeFixed(nil) {
				if !innerOK(x, r.p.inPeer, r.p.inLoc, r.p.Ports, r.p.Serve) {
					t.Fatal("bad packet")
				}
			}
			r.handle(dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now), i.p.local, now)
		}
	})
}

// Forged datagrams and a flood of one parity packet leave nothing behind.
func TestFecForged(t *testing.T) {
	i, r, tx, now := fecPair(t, 0.07)
	var par []byte
	for k := 0; par == nil; k++ {
		if ms := fecSend(tx, ipSum(tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 1000)), now); len(ms) > 1 {
			par = ms[1]
		}
	}
	for k := range 2000 {
		b := clone(par)
		b[k%len(b)] ^= 1
		if in, rep := r.handle(b, i.p.local, now); in != nil || rep != nil || r.rep.on {
			t.Fatal("forged parity taken")
		}
	}
	for range 2000 {
		r.handle(clone(par), i.p.local, now)
	}
	if r.rep.open != 1 || r.c.FecRebuilt.Load() != 0 {
		t.Fatal(r.rep.open)
	}
	// silence: it lets go of its memory with the next packet
	now = now.Add(fecForget + time.Second)
	r.handle(dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now), i.p.local, now)
	if r.rep.on || r.rep.ring != nil {
		t.Fatal("kept")
	}
}

func TestPopUntil(t *testing.T) {
	q := newFairQ(1 << 20)
	got := make(chan int)
	stop := make(chan struct{})
	go func() {
		n := 0
		for {
			tm := time.NewTimer(time.Duration(mrand.IntN(50)) * time.Microsecond)
			out := q.popUntil(make([]*pkt, 0, 8), 8, 1<<20, stop, tm.C)
			if out == nil {
				got <- n
				return
			}
			n += len(out)
		}
	}()
	for range 20_000 {
		p := pktPool.Get().(*pkt)
		p.n = copy(p.buf[nonceLen+hdrLen:], tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 60))
		q.push(p)
	}
	for {
		q.mu.Lock()
		n := q.n
		q.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	if n := <-got; n != 20_000 {
		t.Fatal(n)
	}
}

func BenchmarkFecSend(b *testing.B) {
	for _, on := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[on], func(b *testing.B) {
			i, _, tx, now := fecPair(b, 0.07)
			in := ipSum(tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, i.p.innerMTU))
			nonce := make([]byte, nonceLen)
			b.SetBytes(int64(len(in)))
			for k := 0; k < b.N; k++ {
				p := pktPool.Get().(*pkt)
				p.n = copy(p.buf[nonceLen+hdrLen:], in)
				ctr := i.ctr.Add(1)
				if on {
					tx.note(p.inner(), ctr, now)
				}
				i.sealAs(p, i.cur.Load(), nonce, 1, ctr)
				pktPool.Put(p)
				tx.sent()
			}
		})
	}
}
