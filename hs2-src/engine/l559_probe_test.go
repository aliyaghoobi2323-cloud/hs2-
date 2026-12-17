package engine

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// TestL559ExitTarget: the probe tag goes to the responder only without an own
// route entry; other ports are untouched.
func TestL559ExitTarget(t *testing.T) {
	rt := RouteTable{Default: "127.0.0.1:443", Ports: map[int]string{2090: "127.0.0.1:2090"}}
	if a, ok := l559ExitTarget(rt, 2090); !ok || a != "127.0.0.1:2090" {
		t.Fatalf("mapped port: %v %v", a, ok)
	}
	if a, ok := l559ExitTarget(rt, 1234); !ok || a != "127.0.0.1:443" {
		t.Fatalf("default: %v %v", a, ok)
	}
	a, ok := l559ExitTarget(rt, l559Port)
	if !ok || a == "127.0.0.1:443" || !strings.HasPrefix(a, "127.0.0.1:") {
		t.Fatalf("probe tag: %v %v", a, ok)
	}
	rt.Ports[l559Port] = "127.0.0.1:9"
	if a, _ := l559ExitTarget(rt, l559Port); a != "127.0.0.1:9" {
		t.Fatalf("an own entry for the tag wins: %v", a)
	}
	// the responder answers the request at once
	c, err := net.Dial("tcp", l559Responder())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(l559ReqBytes)
	b := make([]byte, len(l559Answer))
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != string(l559Answer) {
		t.Fatalf("answer %q %v", b, err)
	}
}

// TestL559Loop: probes through a fake tunnel (40 ms each way) to the
// responder; the line reports them, skips while the exit cannot answer.
func TestL559Loop(t *testing.T) {
	oe, op := l559Every, l559LogEvery
	l559Every, l559LogEvery = 20*time.Millisecond, 400*time.Millisecond
	defer func() { l559Every, l559LogEvery = oe, op }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan bool, 1)
	ready <- false
	isReady := func() bool {
		v := <-ready
		ready <- v
		return v
	}
	serve := func(user io.ReadWriteCloser) bool {
		go func() {
			defer user.Close()
			c, err := net.Dial("tcp", l559Responder())
			if err != nil {
				return
			}
			defer c.Close()
			go func() { io.Copy(c, user) }()
			time.Sleep(80 * time.Millisecond) // the round trip
			io.Copy(user, c)
		}()
		return true
	}
	var last l532Snap
	var lastC [3]uint64
	l559Line(&last, &lastC) // zero the deltas
	go l559Loop(ctx, isReady, serve)
	time.Sleep(200 * time.Millisecond)
	<-ready
	ready <- true
	time.Sleep(time.Second)
	cancel()
	time.Sleep(150 * time.Millisecond)
	l := l559Line(&last, &lastC)
	t.Log(l)
	if l559Stat.skip.Load() == 0 || l559Stat.ok.Load() < 10 || l559Stat.fail.Load() != 0 {
		t.Fatalf("ok %d fail %d skip %d", l559Stat.ok.Load(), l559Stat.fail.Load(), l559Stat.skip.Load())
	}
	if !strings.Contains(l, "l559 probe") {
		t.Fatal(l)
	}
}

// TestL559ShareVsLongPoll: 10 % long-poll answers (30 s) move p90 to their
// delay, but the share under 1 s only by their own share.
func TestL559ShareVsLongPoll(t *testing.T) {
	var h l532Hist
	for i := 0; i < 900; i++ {
		h.observe(uint64(90e3 + i*20)) // 90..108 ms
	}
	for i := 0; i < 100; i++ {
		h.observe(30e6)
	}
	s := h.snapshot()
	p90, _ := s.Quantile(.905)
	if p90 < 1e6 {
		t.Fatalf("p90 %d should show the long-poll", p90)
	}
	for _, c := range []struct {
		us   uint64
		want string
	}{{200e3, "90.0"}, {1e6, "90.0"}, {3e6, "90.0"}, {95e3, "25.0"}} {
		if g := l559Share(s, c.us, 0); g != c.want && !(c.us == 95e3 && (g >= "24.0" && g <= "26.0")) {
			t.Fatalf("share <%d = %s want %s", c.us, g, c.want)
		}
	}
	if g := l559Share(s, 200e3, 1000); g != "45.0" {
		t.Fatalf("with 1000 failed: %s", g)
	}
}
