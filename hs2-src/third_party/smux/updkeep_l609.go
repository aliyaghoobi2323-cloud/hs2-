package smux

import (
	"sync/atomic"
	"time"
)

// hs2 l609 (HS2_L609_UPDKEEP): a window update the read deadline cut is not lost.
//
// A Read sends its UPD under the stream's read deadline (fx168). hs2 wakes a
// raw reader with a deadline in the past (an upgrade, a rescue); while it is
// set the reader still takes the bytes already here, but every UPD of those
// reads gives up at once: the peer never learns that they were read. When they
// were all the peer may send, it waits for a UPD and this side for data: the
// download stood until b449 ended the sub after 30 s (lab, rc15p21 too).
//
// The stream's newest state now goes out from a goroutine, without the read
// deadline; the Read returns as before.

// UpdKeep switches it on.
var UpdKeep atomic.Bool

var updKept atomic.Int64

// UpdKept counts the updates sent again.
func UpdKept() int64 { return updKept.Load() }

func (s *Stream) updKeep() {
	if s.aw == nil || !UpdKeep.Load() || !s.updAgain.CompareAndSwap(false, true) {
		return // one is on its way and takes the state when it goes
	}
	updKept.Add(1)
	go func() {
		s.updAgain.Store(false) // from here a newer cut needs its own
		s.bufferLock.Lock()
		consumed, window := s.numRead, s.slowFull()
		if w := s.slow.win.Load(); w != 0 {
			window = min(w, window)
		} else if a := s.aw; !a.off {
			a.probeOn, a.limit, a.limitWin = false, consumed+window, window
		}
		s.incr = 0
		seq := s.nextUPDSeqLocked()
		s.bufferLock.Unlock()
		select {
		case s.updSem <- struct{}{}:
		case <-s.die:
			return
		case <-s.sess.die:
			return
		case <-s.sess.chSocketWriteError:
			return
		}
		if s.updSent != 0 && int32(seq-s.updSent) <= 0 {
			<-s.updSem
			return
		}
		s.updSent = seq
		s.sendUPD(consumed, window, time.After(openCloseTimeout), nil, func() { <-s.updSem })
	}()
}
