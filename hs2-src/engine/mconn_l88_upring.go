package engine

import (
	"fmt"
	"sync/atomic"
)

// HS2_L88_UPRING (Iran, no wire change): a raw upload's ring holds what the
// exit has not reported read.
//
// An upload the exit knows, with more bytes in flight than its ring holds: the
// exit answers the rescue with what it read (ACK(0,262132) in lab st88 k11),
// Iran no longer has the bytes after that and the connection ends with an RST
// 0.5 s after its link died. UPFIRST covers only an exit that read nothing;
// ul268 sizes the ring to the write rate, known after 250 ms at the earliest,
// and keeps half a second of it.
//
// Before each write the ring's cap is raised to the bytes written and not yet
// reported consumed (smux window updates) plus this write, rounded up to
// rescueRingCap x 2^k, at most l88RingMax. The reported count never passes what
// the exit read, so a ring that spans it holds every byte the exit can ask for.
// A need above the cap is as before: the rescue finds no cover and ends the
// connection; nothing is ever sent that is not the exact byte range.
//
// Memory: from ul268's budget (min(256 MB, MemTotal/16) for the process), and
// only while that is at most half used, so the rate-sized rings keep the other
// half. The bound does not depend on the number of users. The ring is freed as
// before: on the switch to records, after rescueKeep without a write, at the end.
var l88Ring atomic.Bool

const l88RingMax = 2 << 20 // smux's stream window (SmuxStreamBuffer)

var l88RingStat struct {
	grown   atomic.Uint64 // steps the need asked for
	refused atomic.Uint64 // writes that found half the budget used
	over    atomic.Uint64 // writes with a need above l88RingMax
	nocov   atomic.Uint64 // rescues of a connection that ended for lack of cover
	short   atomic.Uint64 // KB those lacked
}

func init() { l88Ring.Store(envBoolDefault("HS2_L88_UPRING", true)) }

func l88RingLogPart() string {
	s := &l88RingStat
	return fmt.Sprintf(" upring %v grown %d refused %d over %d nocov %d short %d KB", l88Ring.Load(), s.grown.Load(), s.refused.Load(), s.over.Load(), s.nocov.Load(), s.short.Load())
}

// l88UpRing (writeRaw, under wmu, before the write): n more bytes go out.
func (m *mConn) l88UpRing(n int) {
	r := &m.ring
	c0 := rescueRingCap()
	if !r.u268 || !r.on || !l88Ring.Load() || m.rawSent.Load()+int64(n) <= int64(c0) {
		return
	}
	w, c, ok := darkcallMarks(m.raw1)
	if !ok {
		return
	}
	need := int(int32(w-c)) + n
	if need <= max(c0, r.kWant, len(r.buf)) {
		return
	}
	if need > l88RingMax {
		l88RingStat.over.Add(1)
	}
	want := c0
	for want < need && want < l88RingMax {
		want <<= 1
	}
	if want = min(want, l88RingMax); want <= max(r.kWant, len(r.buf)) {
		return
	}
	if ul268Stat.mem.Load()+int64(want-max(len(r.buf), c0)) > ul268MemCap()/2 {
		l88RingStat.refused.Add(1)
		return
	}
	r.kWant = want
	l88RingStat.grown.Add(1)
}

// l88NoCover (the exit asked from rk on and the ring has less, under wmu).
func (m *mConn) l88NoCover(rk uint64) {
	l88RingStat.nocov.Add(1)
	if d := int64(m.rscBi) - int64(rk) - int64(m.ring.n); d > 0 {
		l88RingStat.short.Add(uint64(d+1023) >> 10)
	}
}
