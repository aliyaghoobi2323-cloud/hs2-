package engine

import (
	"testing"
	"time"
)

// A link whose reader is stuck behind a lost segment while packets still come
// is no reason for a call's rescue; one that hears nothing, or that stays
// stuck for l580Max, is. Without the key both go at l580After.
func TestL589Heard(t *testing.T) {
	ms := time.Millisecond
	old := l589On.Load()
	t.Cleanup(func() { l589On.Store(old) })
	lm, ls := pathLinks("b>x")
	other := ls[0].mtr
	l := newMeteredFake()
	l.m.path = "a>x"
	s := &msub{key: Link(l), rw: &mconnSub{edge: &mconnEdge{lm: lm}}, dcMtr: l.m}
	look := func(quiet time.Duration, ts tcpStat) bool {
		now := ctrlNow() + int64(time.Hour)
		other.lastRd.Store(now - int64(20*ms))
		l.m.lastRd.Store(now - int64(quiet))
		l.m.pendSince.Store(now - int64(quiet))
		l.m.lastWr.Store(now)
		l.setTCP(ts)
		return l580Dark(s, now)
	}
	stuck := tcpStat{rttUs: 85_000, lastAck: 20 * ms, lastAckOK: true}
	for _, c := range []struct {
		name    string
		quiet   time.Duration
		ts      tcpStat
		off, on bool
	}{
		{"stuck, packets come", 600 * ms, stuck, true, false},
		{"stuck for l580Max", l580Max, stuck, true, true},
		{"dark", 510 * ms, tcpStat{rttUs: 85_000, lastAck: 505 * ms, lastAckOK: true}, true, true},
		{"dark, long srtt", 910 * ms, tcpStat{rttUs: 300_000, lastAck: 500 * ms, lastAckOK: true}, true, true},
		{"long srtt, an ack one rtt ago", 910 * ms, tcpStat{rttUs: 300_000, lastAck: 400 * ms, lastAckOK: true}, true, false},
		{"not known", 600 * ms, tcpStat{rttUs: 85_000}, true, true},
	} {
		for _, on := range []bool{false, true} {
			l589On.Store(on)
			want := c.off
			if on {
				want = c.on
			}
			if got := look(c.quiet, c.ts); got != want {
				t.Errorf("%s, key %v: dark %v, want %v", c.name, on, got, want)
			}
		}
	}
}
