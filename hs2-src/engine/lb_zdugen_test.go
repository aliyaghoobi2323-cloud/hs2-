package engine

import (
	"testing"
	"time"
)

// An Iran upgrade: the draining process holds 24 links on path a and few
// elsewhere; the new process's links are spread by weight all the same.
func TestZDUGenPlacement(t *testing.T) {
	run := func(on bool) (newOn [3]int, b *LB, old []any) {
		setZDU(t, true)
		o := lbZDUGen
		lbZDUGen = on
		defer func() { lbZDUGen = o }()
		ps := []LBPath{
			{Local: "k", Remote: "a", Addr: "a:1", Weight: 34, Primary: true},
			{Local: "k", Remote: "b", Addr: "b:1", Weight: 33},
			{Local: "k", Remote: "c", Addr: "c:1", Weight: 33},
		}
		b, err := NewLB(ps, nil)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1e9, 0)
		b.now = func() time.Time { return now }
		hold := func(j int, in zduInst) any {
			k := new(int)
			b.result(j, false, k, nil)
			b.attach(k, lbHooks{mtr: zduMeter(in)})
			return k
		}
		for j, n := range []int{24, 4, 4} {
			for range n {
				b.mu.Lock()
				b.links[j]++
				b.mu.Unlock()
				old = append(old, hold(j, zduInst{Start: 1}))
			}
		}
		for range 18 {
			j, _ := b.acquire()
			newOn[j]++
			hold(j, zduInst{Start: 2})
		}
		return
	}
	if n, _, _ := run(false); n[0] != 0 {
		t.Fatalf("key off changed the placement: %v", n)
	}
	n, b, old := run(true)
	// the first dial is placed before any link of the new process is up
	if n[0] < 5 || n[1] < 5 || n[2] < 5 {
		t.Fatalf("new process's links by path %v, want about 6 each", n)
	}
	for _, k := range old {
		b.release(k)
	}
	for j, x := range b.links {
		if x != n[j] {
			t.Fatalf("path %d: %d links after the drain, want %d", j, x, n[j])
		}
	}
}

// The new process dies in probation: only old links are left and they count.
func TestZDUGenFallback(t *testing.T) {
	setZDU(t, true)
	o := lbZDUGen
	lbZDUGen = true
	t.Cleanup(func() { lbZDUGen = o })
	b, err := NewLB([]LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var last any
	for i, in := range []zduInst{{}, {Start: 1}, {Start: 1}, {Start: 2}} {
		b.links[i%2]++
		k := new(int)
		b.result(i%2, false, k, nil)
		b.attach(k, lbHooks{mtr: zduMeter(in)})
		last = k
	}
	if c := b.curLinksLocked(); c[0] != 1 || c[1] != 1 || b.links[0] != 2 || b.links[1] != 2 {
		t.Fatalf("current links %v of %v: want the unknown and the new one", c, b.links)
	}
	b.release(last)
	if c := b.curLinksLocked(); c[0] != 2 || c[1] != 1 {
		t.Fatalf("after the new process died: %v, want every link", c)
	}
}
