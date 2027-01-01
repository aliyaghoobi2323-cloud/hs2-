package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l589 HS2_L589_CALLHEARD (default off, Iran only, no wire change).
//
// l580 judges a link by what its reader got. TCP hands over in-order bytes
// only: when a segment and its retransmission are both lost, the reader gets
// nothing until a retransmission timeout (srtt + 200 ms at least, doubled
// each time) although packets keep coming. In production (rc15p18, a night
// with about 4 % loss towards Iran) 34 of 35 call rescues left a link that
// read again within a second.
//
// A dark link and a stuck one differ in the kernel: on a dark one nothing
// comes at all, on a stuck one the acks of our own writes and the segments
// past the hole do (tcpi_last_ack_recv). With the key a link heard that way
// within max(l589Fresh, 2 x srtt), at most l580After, is not dark for l580
// until it has read nothing for l580Max. A link that went dark was last heard
// about when it was last read, so its rescue is not later.
//
// Off: a needless rescue costs the call nothing. Lab l589 L3-L6 (4 % loss
// towards Iran in bursts): after 15 of them the call's next byte came in
// 99 ms on average, the old link's in 100 ms. And when a burst takes every
// packet of a link for 500 ms, acks too, the kernel hears nothing either:
// with the key 6 rescues were left, all needless.
var l589On atomic.Bool

const l589Fresh = 300 * time.Millisecond

// l589Dbg (HS2_L589_DBG=1, lab only): one line for every rescue and hold.
var l589Dbg = envBoolDefault("HS2_L589_DBG", false)

func init() { l589On.Store(envBoolDefault("HS2_L589_CALLHEARD", false)) }

// l589Heard: the kernel got a packet on the link just now.
func l589Heard(ts tcpStat) bool {
	fresh := max(l589Fresh, 2*time.Duration(ts.rttUs)*time.Microsecond)
	return ts.lastAckOK && ts.heardAge() < min(fresh, l580After)
}

// l589Hold: a link quiet this long, but heard, is left alone for now.
func l589Hold(ts tcpStat, quiet time.Duration) bool {
	if !l589On.Load() || quiet >= l580Max || !l589Heard(ts) {
		return false
	}
	l580Stat.heard.Add(1)
	return true
}

// l589Trace (lab): what the rescue of m off s's link was worth: how long after
// it the old link read again and the call got its next byte.
func (m *mConn) l589Trace(s *msub, mtr *linkMeter) {
	if !l589Dbg {
		return
	}
	l, _ := s.key.(Link)
	ts, _ := linkTCPStatsOf(l)
	rd, raw, t0 := mtr.lastRd.Load(), m.rawRecvd.Load(), time.Now()
	quiet := l580Quiet(mtr, ctrlNow())
	go func() {
		old, call := -time.Millisecond, -time.Millisecond // not in 3 s
		for time.Since(t0) < 3*time.Second && (old < 0 || call < 0) {
			time.Sleep(5 * time.Millisecond)
			if old < 0 && mtr.lastRd.Load() != rd {
				old = time.Since(t0)
			}
			m.r.mu.Lock()
			got := m.r.next > uint64(raw)
			m.r.mu.Unlock()
			if call < 0 && (got || m.rawRecvd.Load() != raw) {
				call = time.Since(t0)
			}
		}
		log.Printf("l589 dbg rescue %x path %s quiet %d heard %d fresh %v srtt %d rto %d backoff %d ca %d | old link read after %d call got bytes after %d",
			m.id, mtr.path, quiet.Milliseconds(), ts.lastAck.Milliseconds(), l589Heard(ts), ts.rttUs/1000, ts.rtoUs/1000, ts.backoff, ts.caState,
			old.Milliseconds(), call.Milliseconds())
	}()
}
