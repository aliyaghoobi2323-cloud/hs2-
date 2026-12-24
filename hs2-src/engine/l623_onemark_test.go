package engine

import (
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

func l623TCPPair(t *testing.T) (a, b *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

// l623Rig: user — رلهٔ ایران — یک جریان smux — رلهٔ خارج — target، هر دو رله hcOff.
func l623Rig(t *testing.T) (user, target *net.TCPConn, iranLocal *net.TCPConn) {
	t.Helper()
	user, iranLocal = l623TCPPair(t)
	target, exitUp := l623TCPPair(t)
	la, lb := l623TCPPair(t)
	cs, err := smux.Client(la, smux.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ss, err := smux.Server(lb, smux.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); ss.Close() })
	st, err := cs.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	st2, err := ss.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	go relayStreamHC(iranLocal, st, nil, hcOff)
	go relayStreamHC(exitUp, st2, nil, hcOff)
	return user, target, iranLocal
}

func l623ReadAll(t *testing.T, c *net.TCPConn) (int, error) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(c)
	return len(b), err
}

func l623Set(t *testing.T, on bool) {
	old := l623MarkOn.Load()
	l623MarkOn.Store(on)
	t.Cleanup(func() { l623MarkOn.Store(old) })
}

// l623Send: ۱۰۰۰ بایت از a که به b رسیده باشد.
func l623Send(t *testing.T, a, b *net.TCPConn) {
	t.Helper()
	if _, err := a.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(b, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
}

func TestL623OneStreamCutIsReset(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, how := range []string{"user RST", "drain close", "target RST"} {
			t.Run(map[bool]string{true: "on/", false: "off/"}[on]+how, func(t *testing.T) {
				l623Set(t, on)
				user, target, local := l623Rig(t)
				far := target
				if how == "target RST" {
					l623Send(t, target, user)
					target.SetLinger(0)
					target.Close()
					far = user
				} else {
					l623Send(t, user, target)
					if how == "user RST" {
						user.SetLinger(0)
						user.Close()
					} else { // همان کار l618Drain.close
						local.SetLinger(0)
						local.Close()
					}
				}
				_, err := l623ReadAll(t, far)
				if on && !errors.Is(err, syscall.ECONNRESET) {
					t.Fatalf("a cut transfer reached the far end as %v, want a reset", err)
				}
				if !on && err != nil {
					t.Fatalf("key off: %v, want the old clean end", err)
				}
			})
		}
	}
}

// پایان راستین همان FIN می‌ماند، با همهٔ بایت‌ها، در هر دو سو.
func TestL623OneStreamCleanEndStays(t *testing.T) {
	l623Set(t, true)
	for i := 0; i < 20; i++ {
		user, target, _ := l623Rig(t)
		src, dst := user, target
		if i%2 == 1 {
			src, dst = target, user
		}
		go func() { src.Write(make([]byte, 300000)); src.CloseWrite() }()
		if n, err := l623ReadAll(t, dst); err != nil || n != 300000 {
			t.Fatalf("round %d: %d bytes, %v", i, n, err)
		}
	}
}

// پایان تخلیهٔ خارج: تک‌جریان hcOff با l623Kill بسته می‌شود؛ کاربر ایران RST می‌گیرد.
func TestL623ExitDrainKill(t *testing.T) {
	old := zduDraining.Load()
	zduDraining.Store(true)
	t.Cleanup(func() { zduDraining.Store(old) })
	for _, on := range []bool{true, false} {
		l623Set(t, on)
		user, local := l623TCPPair(t)
		la, lb := l623TCPPair(t)
		cs, _ := smux.Client(la, smux.DefaultConfig())
		ss, _ := smux.Server(lb, smux.DefaultConfig())
		t.Cleanup(func() { cs.Close(); ss.Close() })
		st, err := cs.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		st2, err := ss.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		go relayStreamHC(local, st, nil, hcOff)
		if _, err := st2.Write(make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		user.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(user, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		l623Kill(st2)
		if _, err := l623ReadAll(t, user); on != errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("key %v: the user's cut download ended with %v", on, err)
		}
	}
}

// پایان تخلیهٔ خارج: مکث پس از آخرین کاربر و پیش از بستن لینک‌ها، و مهلت آن را در پیش‌آغاز می‌شمارد.
func TestL623ExitFlush(t *testing.T) {
	oldD, oldP, oldF := zduDraining.Load(), zduExitPeers.Load(), l623Flush
	t.Cleanup(func() { zduDraining.Store(oldD); zduExitPeers.Store(oldP); l623Flush = oldF })
	zduDraining.Store(true)
	zduExitPeers.Store(&linkPeers{})
	var slept time.Duration
	sleep := func(d time.Duration) { slept += d }
	base := zduPaceDur(100, zduPaceRate, zduPaceMax)
	for _, c := range []struct{ flush, want time.Duration }{{500 * time.Millisecond, 500 * time.Millisecond}, {0, 0}, {-time.Millisecond, 0}} {
		l623Flush, slept = c.flush, 0
		l623ExitFlush(100, sleep)
		if slept != c.want {
			t.Fatalf("flush %v: slept %v", c.flush, slept)
		}
		if got := ZDUDrainEndPaceLead(100); got != base+c.want {
			t.Fatalf("flush %v: lead %v, want %v", c.flush, got, base+c.want)
		}
	}
	l623Flush, slept = 500*time.Millisecond, 0
	if l623ExitFlush(0, sleep); slept != 0 {
		t.Fatal("slept with no user left")
	}
}
