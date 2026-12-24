package smux

import "sync/atomic"

// hs2 l607 (HS2_L607_LEND): a full receive bucket no longer stops the link.
//
// recvLoop stops reading the socket while the session's bucket
// (MaxReceiveBuffer, 8 MiB in hs2) is empty: a few downloads whose users read
// slower than the link delivers hold it with their unread windows, and every
// light stream of that link waits for them. lab2 l607, seven of eight Iran IPs
// cut: 2 or 3 of the 24 live links stood like that in every one of the 20 s
// after the cut, up to 3.7 MB waiting in the kernel.
//
// Now the empty bucket borrows lendStep from one process-wide budget (LendMax)
// and gives it back when the streams have read. A stream still holds no more
// than its window. With the budget or lendSessMax used up the old wait (and
// its stall guard) is back.
const (
	lendStep    = 4 << 20
	lendSessMax = 64 << 20
)

// LendMax is the process-wide budget in bytes; 0: off.
var LendMax atomic.Int64

var lendPeak, lendNow, lendN, lendNo, recvWaits, recvWaitNs atomic.Int64

// LendCounts: loans, refused loans, bytes lent now; recvLoop's waits on an
// empty bucket and their total time (counted with the key off too).
func LendCounts() (n, no, now, waits, waitNs int64) {
	return lendN.Load(), lendNo.Load(), lendNow.Load(), recvWaits.Load(), recvWaitNs.Load()
}

// lend (recvLoop only): the bucket grew.
func (s *Session) lend() bool {
	mx := LendMax.Load()
	if mx <= 0 {
		return false
	}
	if s.lent.Load() >= lendSessMax || lendNow.Add(lendStep) > mx {
		if s.lent.Load() < lendSessMax {
			lendNow.Add(-lendStep)
		}
		lendNo.Add(1)
		return false
	}
	s.lent.Add(lendStep)
	lendN.Add(1)
	for n, p := lendNow.Load(), lendPeak.Load(); n > p && !lendPeak.CompareAndSwap(p, n); p = lendPeak.Load() {
	}
	atomic.AddInt32(&s.bucket, lendStep)
	return true
}

// repay (recvLoop only): what the bucket no longer needs; all: the session ends.
func (s *Session) repay(all bool) {
	for s.lent.Load() > 0 && (all || atomic.LoadInt32(&s.bucket) > lendStep+int32(s.config.MaxReceiveBuffer/2)) {
		atomic.AddInt32(&s.bucket, -lendStep)
		s.lent.Add(-lendStep)
		lendNow.Add(-lendStep)
	}
}

// LendPeak: the most bytes lent at once.
func LendPeak() int64 { return lendPeak.Load() }

// LendHeld (hs2 l609): this session lives on a loan that others need: half of
// the budget is out, or half of what one session may borrow is here. The wedge
// guard (engine/wedge.go) then ends its stuck users as it does on a link that
// stopped; below that a paused user keeps its connection and costs nobody.
func (s *Session) LendHeld() bool {
	n := s.lent.Load()
	return n > 0 && (lendNow.Load()*2 >= LendMax.Load() || n*2 >= lendSessMax)
}
