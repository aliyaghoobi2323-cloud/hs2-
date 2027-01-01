package engine

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// TestL82Bounds: whatever asks, the charges stay within both bounds: at the
// connection rate of production, at 4 and at 40 times of it.
func TestL82Bounds(t *testing.T) {
	defer resetLiteBudget()
	for _, c := range []struct {
		opens, all int // a second
		rate       bool
	}{{10, 4 << 20, false}, {40, 4 << 20, false}, {400, 4 << 20, false}, {1000, 400 << 20, true}} {
		resetLiteBudget()
		var b l82Share
		var took [30]int64
		refused := 0
		for s := range took {
			now := int64(1000 + s)
			for i := 0; i < c.opens; i++ {
				liteBud.add(now, c.all/c.opens, 0)
				switch why := b.take(now, int64(2*l82Conn)); why {
				case nil:
					took[s] += int64(2 * l82Conn)
				case &l82Stat.pct, &l82Stat.rate:
					if s >= mLiteCapWindow && (why == &l82Stat.rate) != c.rate { // the window is empty at the start
						t.Fatalf("%+v: refused by the wrong bound", c)
					}
					refused++
				}
			}
			if took[s] > l82KBps<<10 {
				t.Fatalf("%+v: %d bytes in second %d", c, took[s], s)
			}
			if s >= mLiteCapWindow {
				sum := int64(0)
				for _, v := range took[s-mLiteCapWindow+1 : s+1] {
					sum += v
				}
				if sum*1000 > int64(c.all)*mLiteCapWindow*l82Permille {
					t.Fatalf("%+v: %d of %d bytes in the window", c, sum, c.all*mLiteCapWindow)
				}
			}
		}
		t.Logf("%+v: %d KB/s, refused %d of %d", c, took[len(took)-1]>>10, refused, c.opens*len(took))
		if c.opens == 10 && refused > 0 && c.all/c.opens > int(2*l82Conn)*1000/int(l82Permille) {
			t.Fatal("refused at production's rate")
		}
	}
	// grants at once: never one too many
	resetLiteBudget()
	liteBud.add(5000, 64<<20, 0)
	var b l82Share
	var got atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.take(5000, 8192) == nil {
				got.Add(8192)
			}
		}()
	}
	wg.Wait()
	if got.Load() > 64<<20*l82Permille/1000 || got.Load() == 0 {
		t.Fatal("charged", got.Load())
	}
}

var l82Env = []string{"HS2_LITE_HEDGE8=1", "HS2_RC15_HEAVY_KBPS=32"}

// l82Tunnel (a child): production's defaults, four links through a relay, the
// duplication budget full and 8 MB/s of other traffic in its books.
func l82Tunnel(t *testing.T, on bool) (rel *l80Relay, port string) {
	ApplyDefaults(true)
	l82On.Store(on)
	l573LabCap = true
	rescueRstOn.Store(os.Getenv("HS2_MCONN_RESCUE_RST") != "0") // production has it on
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			liteBud.add(time.Now().Unix(), 8<<20/50, 8<<20/50/10)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	key := bytes.Repeat([]byte{0x5a}, 32)
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &tlscarrier.Server{SharedKey: key, Cert: testCert(t), BackendAddr: "127.0.0.1:1"}
	go RunKharej(ctx, KharejConfig{Listener: raw, Server: srv, Panel: echoPanel(t)})
	rel, port = &l80Relay{}, freePort(t)
	go RunIran(ctx, IranConfig{
		Dialer: NewMTCPDialer(rel.listen(t, raw.Addr().String()), "lab.example.com", key, ""),
		Min:    4, Max: 4, PerLink: 500, ListenIP: "127.0.0.1", Ports: []string{port},
	})
	// ready: the share's or the plain open of a user is answered, all links up
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		rel.mu.Lock()
		n := len(rel.ends) / 2
		rel.mu.Unlock()
		if n >= 4 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("links", n)
		}
	}
	time.Sleep(2 * time.Second)
	return rel, port
}

// l82Echo sends n bytes in pieces of 2 KB and wants each back.
func l82Echo(c net.Conn, n int, seed byte) error {
	b, r := make([]byte, 2048), make([]byte, 2048)
	c.SetDeadline(time.Now().Add(8 * time.Second))
	for i := 0; i < n; i += len(b) {
		for j := range b {
			b[j] = seed + byte(i>>11) + byte(j*7)
		}
		if _, err := c.Write(b); err != nil {
			return err
		}
		if _, err := io.ReadFull(c, r); err != nil {
			return err
		}
		if !bytes.Equal(b, r) {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func l82Users(t *testing.T, port string, n, size int) (cs []net.Conn) {
	t.Helper()
	for i := 0; i < n; i++ {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := l82Echo(c, size, byte(i)); err != nil {
			t.Fatalf("user %d: %v", i, err)
		}
		cs = append(cs, c)
		time.Sleep(20 * time.Millisecond)
	}
	return cs
}

// TestL82OpenShare: with liteBud full new connections start with two copies,
// each stops at its bound, its second sub goes, and every byte arrives once.
func TestL82OpenShare(t *testing.T) {
	if !l80Child(t, l82Env...) {
		return
	}
	_, port := l82Tunnel(t, true)
	const users = 40
	l82Users(t, port, users, 64<<10)
	g, f := l82Stat.granted.Load(), l82Stat.failed.Load()
	if g < users*3/4 || hedgeStat.opened.Load() == 0 {
		t.Fatalf("%d grants for %d users, %d hedge subs: one copy while liteBud is full", g, users, hedgeStat.opened.Load())
	}
	mWaitFor(t, "the second subs closed", 5*time.Second, func() bool { return l82Stat.closed.Load()+l82Stat.failed.Load()+l82Stat.call.Load() >= g*9/10 })
	l82Log()
	per := (l82Stat.up.Load() + l82Stat.down.Load() + l82Stat.replay.Load()) / max(1, g-f)
	t.Logf("grants %d failed %d closed %d calls %d; copies %d bytes a connection of %d", g, f, l82Stat.closed.Load(), l82Stat.call.Load(), per, 2*64<<10)
	if per > 4*2*l82Conn {
		t.Fatal("copies past the bound")
	}
}

// l82Death: connections that passed the bound (one sub) and idle ones; a link
// dies; all must go on. TestL82LinkDeathOff is the state before the key.
func l82Death(t *testing.T, on bool) {
	if !l80Child(t, l82Env...) {
		return
	}
	rel, port := l82Tunnel(t, on)
	cs := append(l82Users(t, port, 60, 16<<10), l82Users(t, port, 40, 2<<10)...)
	time.Sleep(3 * time.Second)
	rel.mu.Lock()
	rel.ends[0].Close()
	rel.ends[1].Close()
	rel.mu.Unlock()
	time.Sleep(time.Second)
	var bad atomic.Int64
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l82Echo(c, 4096, byte(i)); err != nil {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	l82Log()
	t.Logf("DEATH share %v: %d of %d connections lost with a link; grants %d", on, bad.Load(), len(cs), l82Stat.granted.Load())
	if on && bad.Load() > 0 {
		t.Fatal("connections lost")
	}
}

func TestL82LinkDeath(t *testing.T)    { l82Death(t, true) }
func TestL82LinkDeathOff(t *testing.T) { l82Death(t, false) }
