package engine

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// l603 HS2_L603_STOPRST (هر دو سو، بی تغییر سیم؛ ‎=0 خاموش): توقف پروسه (SIGTERM یا
// SIGINT) دادهٔ ناقص را پایان تمیز جلوه نمی‌دهد.
//
// عیب: هنگام توقف، سوکت‌های کاربر و مقصد را بیشتر خود هسته هنگام خروج پروسه
// می‌بندد (رله‌ها در closePace در نوبت‌اند) و بستن هسته FIN است؛ برنامه‌ای که طول
// را از پایان جریان می‌گیرد، دانلود یا بارگذاری نیمه‌کاره را کامل می‌پندارد.
//
// رفع: هر رله یک l603End در فهرست دارد. L603Stop، پیش از آنکه زمینهٔ برنامه لغو
// شود، SO_LINGER صفر را روی هر سوکتی می‌گذارد که پایان راستین جریان به آن نرسیده؛
// پس بستن آن، از هر راهی، RST است. اگر پایان راستین پس از آن برسد linger به
// پیش‌فرض برمی‌گردد. سوکتی که پایان را گرفته دست نمی‌خورد: FIN و بایت‌های در راهش
// همان می‌ماند.
//
// تنها با سیگنال توقف کار می‌کند: تحویل بی‌قطع و پایان تخلیهٔ آن از این راه
// نمی‌گذرند (exit خود را دارند) و مانند پیش‌اند.
//
// هزینه در حالت سالم: یک قفل کوتاه (یکی از ۶۴) در آغاز و پایان هر رله.
var (
	l603StopOn   atomic.Bool
	l603Stopping atomic.Bool
	l603Shards   [64]l603Shard
	l603Seq      atomic.Uint32
	l603Stat     struct{ marked, clean, cleared atomic.Int64 }
)

func init() { l603StopOn.Store(envBoolDefault("HS2_L603_STOPRST", true)) }

type l603Shard struct {
	mu   sync.Mutex
	head *l603End
	_    [48]byte
}

// l603End: یک سوکت و خواننده‌ای که بایت‌هایش به آن سوکت می‌رود.
type l603End struct {
	mu         sync.Mutex
	c          interface{ SetLinger(int) error }
	src        *relayEnd
	up         *relayEnd // l618: سوی دیگر همان کاربر ایران (nil: جز آن)
	rst        bool
	sh         *l603Shard
	prev, next *l603End
}

// l603Track: nil هنگامی که کلید خاموش است یا c سوکت TCP نیست؛ متدها nil را می‌پذیرند.
func l603Track(c any, src *relayEnd) *l603End { return l603TrackUp(c, src, nil) }

func l603TrackUp(c any, src, up *relayEnd) *l603End {
	lc, ok := c.(interface{ SetLinger(int) error })
	if !ok || !l603StopOn.Load() {
		return nil
	}
	e := &l603End{c: lc, src: src, up: up, sh: &l603Shards[l603Seq.Add(1)%uint32(len(l603Shards))]}
	e.sh.mu.Lock()
	if e.next = e.sh.head; e.next != nil {
		e.next.prev = e
	}
	e.sh.head = e
	e.sh.mu.Unlock()
	if l603Stopping.Load() { // پیمایش شاید از این بخش گذشته باشد
		e.mark()
	}
	return e
}

// mark: SO_LINGER صفر، مگر آنکه پایان راستین رسیده باشد.
func (e *l603End) mark() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.src.state.Load() == relayEndEOF {
		l603Stat.clean.Add(1)
		return
	}
	if !e.rst && e.c.SetLinger(0) == nil {
		e.rst = true
		l603Stat.marked.Add(1)
	}
}

// eof: رله همهٔ بایت‌ها و پایان راستین را خواند و نوشت؛ پیش از CloseWrite یا Close.
func (e *l603End) eof() {
	if e == nil || e.src.state.Load() != relayEndEOF {
		return
	}
	e.mu.Lock()
	if e.rst {
		e.rst = false
		e.c.SetLinger(-1)
		l603Stat.cleared.Add(1)
	}
	e.mu.Unlock()
}

// cut: داوری پایان رله هنگام توقف. ok=false: توقفی نیست، داوری پیشین برقرار است.
func (e *l603End) cut() (rst, ok bool) {
	if e == nil || !l603Stopping.Load() {
		return false, false
	}
	return e.src.state.Load() != relayEndEOF, true
}

func (e *l603End) done() {
	if e == nil {
		return
	}
	s := e.sh
	s.mu.Lock()
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	e.prev, e.next = nil, nil
	s.mu.Unlock()
}

// l603StopMax: بیش از این، توقف منتظر پیمایش نمی‌ماند.
const l603StopMax = 500 * time.Millisecond

// L603Stop: پیش از لغو زمینهٔ برنامه با سیگنال توقف. متن برگشتی برای لاگ است ("" خاموش).
func L603Stop() string {
	if !l603StopOn.Load() || !l603Stopping.CompareAndSwap(false, true) {
		return ""
	}
	// نشستی که همین توقف می‌بندد گاه به خوانندهٔ خود io.EOF می‌دهد (l597)؛ پس از
	// این دم تنها FIN راستین جریان پایان است، HS2_L597_SESSERR هرچه باشد.
	smux.SessEndErr.Store(true)
	t0 := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range l603Shards {
			s := &l603Shards[i]
			s.mu.Lock()
			for e := s.head; e != nil; e = e.next {
				e.mark()
			}
			s.mu.Unlock()
		}
	}()
	t := time.NewTimer(l603StopMax)
	defer t.Stop()
	late := ""
	select {
	case <-done:
	case <-t.C:
		late = " (unfinished)"
	}
	return fmt.Sprintf("l603 stop: %d sockets without their peer's end will close with RST, %d complete ones with FIN, in %v%s",
		l603Stat.marked.Load(), l603Stat.clean.Load(), time.Since(t0).Round(time.Microsecond), late)
}

var _ interface{ SetLinger(int) error } = (*net.TCPConn)(nil)
