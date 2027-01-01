package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

type fakeFill struct {
	turning string
	old     int
	udp     bool
	wish    string
	split   bool
	direct  bool
	did     []string
}

func (f *fakeFill) Turning(string) string               { return f.turning }
func (f *fakeFill) OtherWay(string, string) (int, bool) { return f.old, f.udp }
func (f *fakeFill) TurnOver(_ string, afresh bool) {
	f.turning = ""
	f.did = append(f.did, fmt.Sprintf("over %v", afresh))
}
func (f *fakeFill) PathTurned(_, way string) int {
	f.turning = way
	f.did = append(f.did, "turned "+way)
	return f.old
}
func (f *fakeFill) FallFill(string) string              { f.did = append(f.did, "fill"); return "x" }
func (f *fakeFill) Wish(string, string) string          { return f.wish }
func (f *fakeFill) Split(string, string) bool           { return f.split }
func (f *fakeFill) Current(string, string) (bool, bool) { return f.direct, true }

// What one look of fillLoop does in each state of a path.
func TestL109FillStep(t *testing.T) {
	p := engine.LBPath{Local: "198.51.100.1", Remote: "192.0.2.1"}
	for _, c := range []struct {
		name  string
		f     fakeFill
		nohub bool
		want  string
	}{
		{"set to split, old links stand", fakeFill{wish: engine.DirSplit, split: true, old: 5}, false, "turned split, fill"},
		{"split, all links are", fakeFill{wish: engine.DirSplit, split: true}, false, ""},
		{"split done", fakeFill{wish: engine.DirSplit, split: true, turning: engine.DirSplit}, false, "over false"},
		{"set back from split", fakeFill{wish: engine.DirDirect, turning: engine.DirSplit, old: 5}, false, "over true"},
		{"auto turned to direct", fakeFill{wish: engine.DirAuto, direct: true, turning: engine.DirDirect, old: 5}, false, "fill"},
		{"auto turned and came back", fakeFill{wish: engine.DirAuto, turning: engine.DirDirect, old: 5}, false, "over true"},
		{"auto that did not turn", fakeFill{wish: engine.DirAuto, old: 5}, false, ""},
		{"an emergency's own turn", fakeFill{wish: engine.DirDirect, turning: engine.DirDirect, old: 5}, false, ""},
		{"links go in a carrier", fakeFill{wish: engine.DirSplit, split: true, old: 5, udp: true}, false, ""},
		{"the listener is off, split under way", fakeFill{turning: engine.DirSplit, old: 5}, true, "over true"},
		{"the listener is off", fakeFill{turning: engine.DirDirect, old: 5}, true, ""},
	} {
		var hub fillHub = &c.f
		if c.nohub {
			hub = nil
		}
		(&directExit{}).fillStep(&c.f, hub, p, map[string]time.Time{}, time.Now(), t.Logf)
		if got := strings.Join(c.f.did, ", "); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	f := &fakeFill{wish: engine.DirSplit, split: true, old: 5}
	next, now := map[string]time.Time{}, time.Now()
	for i := range 6 { // every 500 ms
		(&directExit{}).fillStep(f, f, p, next, now.Add(time.Duration(i)*500*time.Millisecond), t.Logf)
	}
	if got := strings.Join(f.did, ", "); got != "turned split, fill, fill, fill" {
		t.Errorf("3 s of looks: %q", got)
	}
}

type fakeSplitHub struct {
	can   bool
	pairs int
	asked chan string
	ended int
}

func (h *fakeSplitHub) CanSplit(string, string) (bool, int) { return h.can, h.pairs }
func (h *fakeSplitHub) EndSplit(string, string)             { h.ended++ }
func (h *fakeSplitHub) AskSplit(_ context.Context, l, r string) error {
	h.asked <- l + ">" + r
	return errors.New("refused")
}

// The emergency split of one path: begun when neither direction works, Iran
// asked every 3 s until it parks for it, over when the carrier is back.
func TestL109FallSplitStep(t *testing.T) {
	const k, i = "198.51.100.1", "192.0.2.1"
	t0 := time.Now()
	h := &fakeSplitHub{asked: make(chan string, 9)}
	m := &touMgr{logf: t.Logf}
	dead := func() *fallPath {
		f := &fallPath{}
		f.f.Closed(t0, true)
		for range 2 {
			for _, oth := range []bool{false, true} {
				f.f.Result(t0.Add(3*time.Second), t0.Add(time.Second), oth, engine.PathProbe{}, errors.New("x"), "")
			}
		}
		return f
	}
	f := dead()
	step := func(s float64, on, fell bool) {
		m.fallSplitStep(context.Background(), h, k, i, k+">"+i, f, on, fell, false, t0.Add(time.Duration(s*float64(time.Second))))
	}
	asked := func() (n int) {
		for {
			select {
			case p := <-h.asked:
				if p != k+">"+i {
					t.Fatal(p)
				}
				n++
			case <-time.After(50 * time.Millisecond):
				return
			}
		}
	}
	step(10, false, false)
	if f.f.Split || asked() != 0 {
		t.Fatal("an older Iran side was asked")
	}
	h.can = true
	step(11, false, false)
	if !f.f.Split || asked() != 1 || h.ended != 0 {
		t.Fatal("not begun")
	}
	step(12, false, false)
	step(13, false, false)
	if n := asked(); n != 0 {
		t.Fatalf("asked %d times within 3 s", n)
	}
	step(14, false, false)
	if asked() != 1 {
		t.Fatal("not asked again")
	}
	h.pairs = 3
	step(18, false, true) // Iran parks for it
	if !f.f.Split || asked() != 0 {
		t.Fatal("asked although it parks")
	}
	step(20, true, true)
	if f.f.Split || h.ended != 1 || asked() != 0 {
		t.Fatal("the carrier is back: not over")
	}
	step(21, true, false)
	if h.ended != 1 {
		t.Fatal("ended twice")
	}
	// a restart finds it under way
	f = &fallPath{}
	f.f.Closed(t0, true)
	step(1, false, true)
	if !f.f.Split || asked() != 0 {
		t.Fatal("not taken over")
	}
	// and with the carrier open by then, it ends
	f = &fallPath{}
	step(2, true, true)
	if h.ended != 2 {
		t.Fatal("left on over the restart")
	}
	// split gets through no more than the rest
	f, h.pairs = dead(), 3
	step(11, false, false)
	asked()
	step(50, false, false)
	if f.f.Split || h.ended != 3 || asked() != 0 {
		t.Fatal("not given up")
	}
}

// fastCheck with a reverse direction that gets nowhere: it stays when direct
// is not proven either, and changes nothing when the links were heard again.
func TestL109FastCheck(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // refused
	p := engine.LBPath{Local: "127.0.0.1", Remote: "127.0.0.1", Addr: addr, Primary: true}
	lb, err := engine.NewLB([]engine.LBPath{p}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hub := engine.NewDirectHub(t.Logf)
	var said []string
	logf := func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) }
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	run := func(probe bool, quiet time.Duration) bool {
		return (&directExit{}).fastCheck(ctx, fileConfig{}, lb, hub, p, "127.0.0.1>127.0.0.1", make([]byte, 32), probe, func() time.Duration { return quiet }, logf)
	}
	if !run(true, time.Minute) {
		t.Fatal("nothing is parked to test direct on, and it is not said that neither works")
	}
	if run(false, 0) || run(false, time.Minute) { // heard again; and a hub with no such auto path
		t.Fatal("neither works, without a test of direct")
	}
	if lb.Turning(p.Name()) != "" || slices.ContainsFunc(said, func(s string) bool { return strings.Contains(s, "old way") }) {
		t.Fatalf("turned: %v", said)
	}
}
