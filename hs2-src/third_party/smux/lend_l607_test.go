package smux

import (
	"io"
	"testing"
	"time"
)

// A stream nobody reads empties the bucket: off, the light stream beside it
// waits; on, it flows, and the loan comes back when the unread bytes are read
// or the session ends.
func TestL607Lend(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mx    int64
		flows bool
	}{{"off", 0, false}, {"on", 64 << 20, true}, {"nobudget", lendStep - 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			o, now0 := LendMax.Load(), lendNow.Load()
			LendMax.Store(tc.mx)
			t.Cleanup(func() { LendMax.Store(o) })
			cli, srv := stallPair(t, 0)
			defer cli.Close()
			a, err := cli.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			go a.Write(make([]byte, 64<<10))
			sa, err := srv.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return sa.buffered() >= 64<<10 }, "a full window unread")
			b, err := cli.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			go b.Write([]byte("light"))
			got := make(chan struct{})
			go func() {
				sb, err := srv.AcceptStream()
				if err == nil {
					io.ReadFull(sb, make([]byte, 5))
					close(got)
				}
			}()
			select {
			case <-got:
				if !tc.flows {
					t.Fatal("the light stream passed a full bucket")
				}
			case <-time.After(500 * time.Millisecond):
				if tc.flows {
					t.Fatal("the light stream waits behind an unread one")
				}
			}
			if tc.flows && lendNow.Load() != now0+lendStep {
				t.Fatalf("lent %d", lendNow.Load()-now0)
			}
			if _, err := io.ReadFull(sa, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return lendNow.Load() == now0 }, "the loan back") // the next frame (a keepalive) repays
			srv.Close()
			waitFor(t, func() bool { return lendNow.Load() == now0 }, "nothing lent after the end")
		})
	}
}

// A session that ends with a loan out gives it back.
func TestL607LendEnd(t *testing.T) {
	o, now0 := LendMax.Load(), lendNow.Load()
	LendMax.Store(64 << 20)
	t.Cleanup(func() { LendMax.Store(o) })
	cli, srv := stallPair(t, 0)
	a, _ := cli.OpenStream()
	go a.Write(make([]byte, 64<<10))
	waitFor(t, func() bool { return lendNow.Load() > now0 }, "a loan")
	srv.Close()
	cli.Close()
	waitFor(t, func() bool { return lendNow.Load() == now0 }, "the loan back at the end")
}
