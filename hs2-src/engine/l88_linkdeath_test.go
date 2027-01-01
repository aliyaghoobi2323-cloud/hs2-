package engine

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// TestL88QuietDeath: one Iran IP, four links, one dies while none
// of the others happens to read for 1.5 s (the relay holds the exit's bytes). Off: the rescue gives up in
// 0.9 s and the link's raw connections end; on: none does.
func TestL88QuietDeath(t *testing.T) {
	if l80Child(t, "HS2_L82_OPENSHARE=0", "HS2_L88_QUIETLINK=1") {
		if bad := l88Death(t, true); bad > 0 {
			t.Fatal("connections lost: ", bad)
		}
	}
}

func TestL88QuietDeathOff(t *testing.T) {
	if l80Child(t, "HS2_L82_OPENSHARE=0", "HS2_L88_QUIETLINK=0") {
		if bad := l88Death(t, true); bad == 0 {
			t.Error("no connection lost with the key off: the test no longer meets the case")
		}
	}
}

// TestL88Death: run by hand, one process a run; the keys come from the environment.
func TestL88Death(t *testing.T) {
	if os.Getenv("HS2_L88_HAND") == "" {
		t.Skip("HS2_L88_HAND=1 runs it")
	}
	l88Death(t, false)
}

func l88Death(t *testing.T, quiet bool) int64 {
	ApplyDefaults(true)
	l573LabCap = true
	rescueRstOn.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var ends []net.Conn
	var hold atomic.Int64 // unix ns until which the exit's bytes wait
	pipe := func(dst, src net.Conn, down bool) {
		defer dst.Close()
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if n > 0 {
				if down {
					time.Sleep(time.Until(time.Unix(0, hold.Load())))
				}
				if _, e := dst.Write(b[:n]); e != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", raw.Addr().String())
			if err != nil {
				c.Close()
				continue
			}
			mu.Lock()
			ends = append(ends, c, u)
			mu.Unlock()
			go pipe(u, c, false)
			go pipe(c, u, true)
		}
	}()
	port := freePort(t)
	if p, _ := strconv.Atoi(port); mtraceOn {
		mtracePort, mtracePorts[p] = p, true // HS2_MCONN_TRACE=1: every connection of the test
		log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	}
	go RunIran(ctx, IranConfig{
		Dialer: NewMTCPDialer(ln.Addr().String(), "lab.example.com", key, ""),
		Min:    4, Max: 4, PerLink: 500, ListenIP: "127.0.0.1", Ports: []string{port},
	})
	mWaitFor(t, "links", 20*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(ends) >= 8 })
	time.Sleep(2 * time.Second)
	cs := append(l88Users(t, port, 60, 16<<10), l88Users(t, port, 40, 2<<10)...)
	time.Sleep(3 * time.Second)
	if quiet { // no link reads from l590Fresh before the death until all old tries are over
		hold.Store(time.Now().Add(1800 * time.Millisecond).UnixNano())
		time.Sleep(l590Fresh + 100*time.Millisecond)
	}
	mu.Lock()
	t.Logf("DEATHAT %s links %d: %v", time.Now().Format("15:04:05.000000"), len(ends)/2, ends[0].RemoteAddr())
	ends[0].Close()
	ends[1].Close()
	mu.Unlock()
	time.Sleep(time.Second)
	var bad, slow atomic.Int64
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t0 := time.Now()
			err := l88Echo(c, 4096, byte(i))
			for d, o := int64(time.Since(t0)), slow.Load(); d > o && !slow.CompareAndSwap(o, d); o = slow.Load() {
			}
			if err != nil {
				if bad.Add(1) <= 3 {
					t.Logf("LOST %s user %d %v: %v", time.Now().Format("15:04:05.000000"), i, c.LocalAddr(), err)
				}
			}
		}()
	}
	wg.Wait()
	l := &l597Stat
	t.Logf("STAT l590 none %d placed %d, l597 raw dead %d saved %d lost %d; %s", l590Stat.none.Load(), l590Stat.one.Load(), l.rawDead.Load(), l.rawSaved.Load(), l.rawLost.Load(), rescueRstLogLine())
	t.Logf("DEATH %d of %d; slowest echo %v; l88 waited %d saved %d", bad.Load(), len(cs), time.Duration(slow.Load()), l88Stat.waited.Load(), l88Stat.saved.Load())
	return bad.Load()
}

func l88Users(t *testing.T, port string, n, size int) (cs []net.Conn) {
	t.Helper()
	for i := 0; i < n; i++ {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := l88Echo(c, size, byte(i)); err != nil {
			t.Fatalf("user %d: %v", i, err)
		}
		cs = append(cs, c)
		time.Sleep(20 * time.Millisecond)
	}
	return cs
}

func l88Echo(c net.Conn, n int, seed byte) error {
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
