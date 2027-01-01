package tou

import (
	"math/rand"
	"testing"
	"time"
)

// A path on TCP with both carriers open and unused, for 20 minutes; the first
// three are calm. queue: ms the line is late by, tcp: what TCP loses, line: what
// every packet loses before repair (percent).
func fullRun(seed int64, queue, tcp, line float64, raw bool) (left bool, after time.Duration) {
	r := rand.New(rand.NewSource(seed))
	c, _ := AutoConf{}.Norm()
	u, g := &Switch{Score: true, Twice: true}, &Switch{Score: true, Twice: true, GRE: true}
	now := time.Unix(1e9, 0)
	lost := func(n int, p float64) (k uint64) {
		for range n {
			if r.Float64()*100 < p {
				k++
			}
		}
		return
	}
	var held [2][2]float64
	for s := range 1200 {
		now = now.Add(time.Second)
		q, t, l := queue, tcp, line
		if s < 180 {
			q, t, l = 0, 0, 0
		}
		for i, x := range []*Switch{u, g} {
			x.TCP(now, 0, 600, lost(600, t*(0.5+r.Float64())))
			x.TCP(now, 1, 200, 0)
			if s%5 == i {
				held[i][0] = 100 * float64(lost(22, l)) / 22
			}
			st := &Status{RTTMs: 76 + q*(0.7+0.5*r.Float64()), MinRTTMs: 76}
			if raw {
				st.Fec = &FecStatus{}
				x.RawDown(now, held[i][0])
			}
			x.Carrier(now, st)
			if s%5 == i {
				x.UDPSent(now, c, 0, 22, lost(22, l/6)) // after repair
				x.UDPSent(now, c, 1, 22, 0)
			}
			x.Moved(now, time.Minute, 9e6, 1e6)
		}
		u.TCPAlive()
		if Tick3(now, c, u, g, true, 0, true, 0) && (u.On || g.On) {
			return true, time.Duration(s-180) * time.Second
		}
	}
	return
}

// TCP keeps a full line; a filter or policer of TCP, loss of the whole route
// without a queue, and a carrier that tells no raw loss are decided as before.
func TestFullLine(t *testing.T) {
	was := viaFull
	viaFull = true
	t.Cleanup(func() { viaFull = was })
	for _, c := range []struct {
		name             string
		queue, tcp, line float64
		raw, leaves      bool
	}{
		{"full line, 11 %", 35, 11, 7.5, true, false},
		{"full line, 40 %", 35, 40, 28, true, false},
		{"filter on TCP 10 %", 0, 10, 0, true, true},
		{"policer on TCP 20 %", 2, 20, 0, true, true},
		{"filter on TCP 10 % in a full line", 30, 16, 3, true, true},
		{"the whole route 10 %, no queue", 0, 10, 10, true, true},
		{"full line, old carriers", 35, 11, 7.5, false, true},
	} {
		n, slow := 0, time.Duration(0)
		for s := range int64(200) {
			if left, after := fullRun(s, c.queue, c.tcp, c.line, c.raw); left {
				n++
				slow = max(slow, after)
			}
		}
		t.Logf("%-36s left in %d of 200, the last after %v", c.name, n, slow)
		if c.leaves && (n < 200 || slow > 2*time.Minute) || !c.leaves && n > 2 {
			t.Errorf("%s: wrong", c.name)
		}
	}
}
