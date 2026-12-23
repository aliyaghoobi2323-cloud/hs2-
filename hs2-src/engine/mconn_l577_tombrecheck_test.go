package engine

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

func l577Keys(t *testing.T, on bool) {
	o, oT, oC := l577On.Load(), l502TombOn.Load(), l502TombCount.Load()
	t.Cleanup(func() { l577On.Store(o); l502TombOn.Store(oT); l502TombCount.Store(oC); l577Hook.Store(nil) })
	l577On.Store(on)
	l502TombOn.Store(true)
	l502TombCount.Store(false)
	setHedge3(t, false)
	liteHedge3 = true // the exit takes the hedge role; the test opens the hedge subs
}

// l577Exit: an exit over a real smux session whose destination reads the
// request to EOF and answers "re:"+request; got counts the requests.
func l577Exit(t *testing.T) (cs *smux.Session, tbl *mconnTable, got *atomic.Int32) {
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = new(atomic.Int32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if b, _ := io.ReadAll(c); len(b) > 0 {
					got.Add(1)
					c.Write(append([]byte("re:"), b...))
				}
			}()
		}
	}()
	cs, ss := smuxPair(t)
	tbl = newMConnTable()
	cfg := KharejConfig{Panel: ln.Addr().String(), mconns: tbl, noRoute: &noRouteLog{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mtr := &linkMeter{}
	mtr.peerInfo.Store(&peerInfo{V2: true, Ext: capExtHalfClose})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			st, err := ss.AcceptStream()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				serveStream(ctx, st, cfg, nil, nil, nil, mtr)
			}()
		}
	}()
	return cs, tbl, got
}

// l577Ask: conn id asks once over a single sub of the given role.
func l577Ask(cs *smux.Session, id uint64, role byte) (string, error) {
	var opened atomic.Bool
	iran, err := newMConnIran(id, func(mPlane, []any) (mSub, any, error) {
		if opened.Swap(true) {
			return nil, nil, errMConnNoLink // one sub only
		}
		st, err := cs.OpenStream()
		if err != nil {
			return nil, nil, err
		}
		if _, err := st.Write(mconnHeader(0, id, role)); err != nil {
			return nil, nil, err
		}
		return &mconnSub{stream: st, release: func() {}}, 0, nil
	})
	if err != nil {
		return "", err
	}
	defer iran.Close()
	if _, err := iran.Write([]byte("request")); err != nil {
		return "", err
	}
	iran.CloseWrite()
	type res struct {
		b []byte
		e error
	}
	done := make(chan res, 1)
	go func() { b, e := io.ReadAll(iran); done <- res{b, e} }()
	select {
	case r := <-done:
		return string(r.b), r.e
	case <-time.After(5 * time.Second):
		iran.abort()
		<-done
		return "", context.DeadlineExceeded
	}
}

// The defect: the first sub's connection is made, answered and removed after
// the hedge sub passed the tombstone look and before it registers. Without
// the key the destination gets the request twice.
func TestL577RequestOnce(t *testing.T) {
	for _, on := range []bool{false, true} {
		l577Keys(t, on)
		cs, tbl, got := l577Exit(t)
		var in atomic.Bool
		var first string
		h := func(id uint64) {
			if id != 5770 || !in.CompareAndSwap(false, true) {
				return
			}
			first, _ = l577Ask(cs, id, mconnRoleFirst)
			for end := time.Now().Add(10 * time.Second); tbl.size() != 0 && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		}
		l577Hook.Store(&h)
		late, err := l577Ask(cs, 5770, mconnRoleHedge)
		if first != "re:request" {
			t.Fatalf("key %v: first sub's reply %q", on, first)
		}
		want := int32(2)
		if on {
			want = 1
		}
		if n := got.Load(); n != want {
			t.Errorf("key %v: %d requests at the destination, want %d (late sub: %q %v)", on, n, want, late, err)
		}
		if s, err := l577Ask(cs, 5771, mconnRoleHedge); s != "re:request" || err != nil { // a fresh conn
			t.Errorf("key %v: fresh conn: %q %v", on, s, err)
		}
		l577Hook.Store(nil)
	}
}

// A connection that died without a byte (its sub's link went) in the same
// window repeats nothing: the late sub with the request is still served.
func TestL577BareEndServed(t *testing.T) {
	l577Keys(t, true)
	cs, tbl, got := l577Exit(t)
	h := func(id uint64) {
		m := newMConnExit(id)
		tbl.create(id, m)
		m.end(errMConnSubsDied, false)
		tbl.remove(id, m)
	}
	l577Hook.Store(&h)
	if s, err := l577Ask(cs, 5772, mconnRoleHedge); s != "re:request" || err != nil || got.Load() != 1 {
		t.Fatalf("%q %v, %d requests", s, err, got.Load())
	}
}

func TestL577Reserve(t *testing.T) {
	l577Keys(t, true)
	tbl := newMConnTable()
	add := func(id uint64, used bool) {
		sh := tbl.shard(id)
		sh.mu.Lock()
		sh.tomb.add(id, time.Now(), used)
		sh.mu.Unlock()
	}
	mc := &mConn{}
	add(1, true)
	add(2, false)
	if ok, ended := tbl.l577Reserve(1, mc); ok || !ended || tbl.has(1) {
		t.Fatal("ended id reserved")
	}
	if ok, ended := tbl.l577Reserve(2, mc); !ok || ended {
		t.Fatal("bare id refused")
	}
	if ok, ended := tbl.l577Reserve(3, mc); !ok || ended {
		t.Fatal("fresh id refused")
	}
	if ok, ended := tbl.l577Reserve(3, mc); ok || ended {
		t.Fatal("live id: want taken, not ended")
	}
	l577On.Store(false)
	if ok, ended := tbl.l577Reserve(1, mc); !ok || ended {
		t.Fatal("key off: refused")
	}
	for role, rst := range map[byte]bool{mconnRoleFirst: false, mconnRoleHedge: false, mconnRoleRescueJoin: true} {
		f := &l502FakeSt{}
		l577Refuse(1, role, f)
		if !f.closed || (len(f.w) == 1) != rst {
			t.Errorf("role %d: closed %v wrote %v", role, f.closed, f.w)
		}
	}
}
