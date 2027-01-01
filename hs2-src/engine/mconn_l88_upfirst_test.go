package engine

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// TestL88UploadFirstSubLost: an upload's raw first sub took the stream's whole
// first window and the exit never saw any of it; the writer blocks. The rescue
// must open the connection (role 4) and every byte must arrive once.
func TestL88UploadFirstSubLost(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			setRescue(t, true)
			setLite(t, true)
			resetLiteBudget()
			ou, oq := l88Up.Load(), ul268On.Load()
			l88Up.Store(on)
			ul268On.Store(true)
			t.Cleanup(func() { l88Up.Store(ou); ul268On.Store(oq) })
			mem0 := ul268Stat.mem.Load()
			exit := newMConnExit(88)
			exit.mu.Lock()
			exit.rscFresh = true
			exit.mu.Unlock()
			var mu sync.Mutex
			opens, fresh := 0, 0
			iran, err := newMConnIran(88, func(p mPlane, avoid []any) (mSub, any, error) {
				a, b := net.Pipe()
				ia, eb := newTSub(a), newTSub(b)
				mu.Lock()
				defer mu.Unlock()
				key := opens
				opens++
				if key == 0 {
					ia.raw = true
					go io.CopyN(io.Discard, b, l88UpCap-12) // the window less the header, then nothing
					return ia, key, nil
				}
				if _, ok := takeRescueFreshMark(avoid); ok {
					fresh++
				}
				exit.attach(eb, mconnRoleJoin)
				return ia, key, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			iran.rescueEnable()
			req := randBytes(700<<10, 881)
			sent := make(chan error, 1)
			go func() { sent <- xfer(iran, req, 32<<10, 0) }()
			mWaitFor(t, "the writer blocks", 3*time.Second, func() bool { return iran.rawSent.Load() == 7*32<<10 })
			time.Sleep(50 * time.Millisecond) // the eighth piece is in the write, all but 12 bytes taken
			if !on {
				go iran.rescueStart()
				mWaitFor(t, "the rescue's open", 3*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return opens == 2 })
				mu.Lock()
				defer mu.Unlock()
				if fresh != 0 {
					t.Fatal("role 4 with the key off: the test no longer meets the case")
				}
				iran.Close()
				return
			}
			go iran.rescueStart()
			if err := readN(exit, req); err != nil {
				t.Fatal(err)
			}
			if err := <-sent; err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			f := fresh
			mu.Unlock()
			if f != 1 {
				t.Fatalf("role 4 joins: %d, want 1", f)
			}
			closeAndWait(t, iran, exit)
			mWaitFor(t, "the budget is given back", time.Second, func() bool { return ul268Stat.mem.Load() == mem0 })
		})
	}
}

// TestL88UpKeepKnown: once the exit read or answered anything the ring stays
// at its old size.
func TestL88UpKeepKnown(t *testing.T) {
	om, ou, or := *darkcallMarksP.Load(), l88Up.Load(), l88Ring.Load()
	l88Ring.Store(false)
	t.Cleanup(func() { darkcallMarksSet(om); l88Up.Store(ou); l88Ring.Store(or) })
	l88Up.Store(true)
	for _, c := range []struct {
		read uint32
		got  int64
		want int
	}{{0, 0, l88UpCap}, {1000, 0, 0}, {0, 10, 0}} {
		darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 200 << 10, c.read, true })
		m := newMConn(1, true, nil)
		m.raw1 = &msub{}
		m.ring.on, m.ring.u268 = true, true
		m.ring.n = 120 << 10
		m.rawSent.Store(120 << 10)
		m.rawRecvd.Store(c.got)
		if m.l88UpKeep(32 << 10); m.ring.kWant != c.want {
			t.Fatalf("%+v: kWant %d", c, m.ring.kWant)
		}
		m.ring.n = 0
		m.Close()
	}
}
