package engine

import (
	"fmt"
	"log"
	"time"
)

var l98Dbg = envBoolDefault("HS2_L98_DBG", false)

// l98Trace (HS2_L98_DBG=1، تنها آزمایشگاه): هر گام pickFirstLite که لینک را عوض کرد، و وضع همهٔ لینک‌ها.
type l98Trace struct {
	s    []string
	prev Link
}

func (t *l98Trace) add(n string, l Link) {
	if !l98Dbg || l == t.prev {
		return
	}
	t.prev = l
	t.s = append(t.s, n+"="+l98Desc(l))
}

func l98Desc(l Link) string {
	m := linkMeterOf(l)
	if m == nil {
		return "?"
	}
	now := ctrlNow()
	rd, wr, ps := m.marks()
	st, _ := linkTCPStatsOf(l)
	return fmt.Sprintf("%s(rd%d wr-rd%d ps%d un%d cw%d sil%v av%v)", l655Name(l), (now-rd)/1e6, (wr-rd)/1e6, (now-ps)/1e6, st.unacked, ctrlWaitOf(m).Milliseconds(), l480LinkSilent(m, now), l488Avoid(m, now))
}

func (t *l98Trace) done(e *mconnEdge, l Link) {
	if !l98Dbg {
		return
	}
	m := linkMeterOf(l)
	if m == nil || time.Duration(ctrlNow()-m.lastRd.Load()) < 500*time.Millisecond {
		return
	}
	e.lm.mu.RLock()
	all := ""
	for _, ml := range e.lm.links {
		all += fmt.Sprintf(" [%d %s susp%v deg%v dr%v ret%v]", ml.id, l98Desc(ml.link), ml.suspect, ml.degraded, ml.draining, ml.retiring)
	}
	e.lm.mu.RUnlock()
	log.Printf("l98 pick id=%x %v | all%s", e.id, t.s, all)
}

// l98MeterRtt (تنها ردپای l655): RTT پینگ لینک، که آستانهٔ سکوت l576Stuck سه برابر آن است.
func l98MeterRtt(m *linkMeter) time.Duration {
	if m == nil {
		return 0
	}
	return time.Duration(m.rttMicros.Load()) * time.Microsecond
}
