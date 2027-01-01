//go:build linux

package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l82LabPanel: 'G' streams 5 MB/s until the user goes; 'Q' + 599 bytes get
// 3000 bytes back; anything else is echoed.
func l82LabPanel(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 64<<10)
				if _, err := io.ReadFull(c, b[:1]); err != nil {
					return
				}
				switch b[0] {
				case 'G':
					for at := time.Now(); ; {
						if _, err := c.Write(b[:50<<10]); err != nil {
							return
						}
						if os.Getenv("HS2_L82_LAB_FREE") == "1" { // as fast as the path takes it
							continue
						}
						at = at.Add(10 * time.Millisecond)
						time.Sleep(time.Until(at))
					}
				case 'Q':
					io.ReadFull(c, b[1:600])
					c.Write(b[:3000])
					io.Copy(io.Discard, c)
				default:
					c.Write(b[:1])
					io.Copy(c, c)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// TestL82Lab (HS2_L82_LAB=seconds, by hand in the netns of TestL80Lab):
// production's defaults with liteBud full (HS2_L573_LABCAP=1) and downloads
// beside light users; HS2_L82_OPENSHARE is the arm. It only reports.
func TestL82Lab(t *testing.T) {
	sec, _ := strconv.Atoi(os.Getenv("HS2_L82_LAB"))
	if sec <= 0 {
		t.Skip("by hand")
	}
	ApplyDefaults(true)
	rescueRstOn.Store(true)
	l559Every, l80PerMin = 50*time.Millisecond, 0
	heavy, newc := 6, 50*time.Millisecond
	if v, _ := strconv.Atoi(os.Getenv("HS2_L82_LAB_NEW_MS")); v > 0 {
		newc = time.Duration(v) * time.Millisecond
	}
	key := bytes.Repeat([]byte{0x5a}, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := net.Listen("tcp", "10.77.80.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &tlscarrier.Server{SharedKey: key, Cert: testCert(t), BackendAddr: "127.0.0.1:1"}
	go RunKharej(ctx, KharejConfig{Listener: raw, Server: srv, Panel: l82LabPanel(t)})
	port := freePort(t)
	go RunIran(ctx, IranConfig{
		Dialer: NewMTCPDialer(raw.Addr().String(), "lab.example.com", key, ""),
		Min:    12, Max: 12, PerLink: 500, ListenIP: "127.0.0.1", Ports: []string{port},
	})
	time.Sleep(4 * time.Second)
	var (
		down, fails atomic.Int64
		on          atomic.Bool
		mu          sync.Mutex
		first, msg  []float64
	)
	note := func(l *[]float64, t0 time.Time) {
		if on.Load() {
			mu.Lock()
			*l = append(*l, float64(time.Since(t0))/1e6)
			mu.Unlock()
		}
	}
	dial := func() net.Conn {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			fails.Add(1)
			return nil
		}
		return c
	}
	for i := 0; i < heavy; i++ {
		go func() {
			c := dial()
			c.Write([]byte{'G'})
			b := make([]byte, 64<<10)
			for {
				n, err := c.Read(b)
				down.Add(int64(n))
				if err != nil {
					fails.Add(1)
					return
				}
			}
		}()
	}
	for i := 0; i < 20; i++ { // a light user: 300 B echoed every 100 ms
		go func() {
			time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			c := dial()
			b := make([]byte, 300)
			for n := uint64(0); ; n++ {
				binary.BigEndian.PutUint64(b[8:], n)
				t0 := time.Now()
				c.Write(b)
				if _, err := io.ReadFull(c, b); err != nil || binary.BigEndian.Uint64(b[8:]) != n {
					fails.Add(1)
					return
				}
				note(&msg, t0)
				time.Sleep(time.Until(t0.Add(100 * time.Millisecond)))
			}
		}()
	}
	go func() { // new users: 600 B up, 3000 B down, gone
		for range time.Tick(newc) {
			go func() {
				t0 := time.Now()
				c := dial()
				if c == nil {
					return
				}
				defer c.Close()
				b := make([]byte, 3000)
				b[0] = 'Q'
				c.Write(b[:600])
				c.SetReadDeadline(t0.Add(10 * time.Second))
				if _, err := io.ReadFull(c, b); err != nil {
					fails.Add(1)
					return
				}
				note(&first, t0)
			}()
		}
	}()
	time.Sleep(6 * time.Second)
	cpu := func() float64 {
		var r syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &r)
		return float64(r.Utime.Nano()+r.Stime.Nano()) / 1e9
	}
	s := &l82Stat
	cnt := func() [8]uint64 {
		return [8]uint64{l80Stat.one.Load(), l80Stat.oneSlow.Load(), l80Stat.two.Load(), l80Stat.twoSlow.Load(),
			s.granted.Load(), s.pct.Load() + s.rate.Load() + s.offKey.Load() + s.peer.Load(), s.failed.Load(), s.up.Load() + s.down.Load() + s.replay.Load()}
	}
	d0, c0, k0 := down.Load(), cpu(), cnt()
	on.Store(true)
	time.Sleep(time.Duration(sec) * time.Second)
	on.Store(false)
	d1, c1, k1 := down.Load(), cpu(), cnt()
	for i := range k1 {
		k1[i] -= k0[i]
	}
	q := func(l []float64) (string, int) {
		slices.Sort(l)
		at := func(p float64) string {
			if len(l) == 0 {
				return "-"
			}
			return strconv.FormatFloat(l[int(p*float64(len(l)-1))], 'f', 1, 64)
		}
		slow := 0
		for _, v := range l {
			if v > 110 {
				slow++
			}
		}
		return at(.5) + "/" + at(.9) + "/" + at(.99) + "/" + at(.999), slow
	}
	mu.Lock()
	defer mu.Unlock()
	f, fs := q(first)
	g, gs := q(msg)
	log.Printf("LAB82 share=%v probes one %d slow %d two %d slow %d | grants %d refused %d nosub %d | new n %d %s slow %d | msg n %d %s slow %d | down %.2f MB/s | cpu %.2f cores | copies %.0f KB/s = %.2f%% | fails %d",
		l82On.Load(), k1[0], k1[1], k1[2], k1[3], k1[4], k1[5], k1[6], len(first), f, fs, len(msg), g, gs,
		float64(d1-d0)/float64(sec)/1e6, (c1-c0)/float64(sec), float64(k1[7])/float64(sec)/1024, 100*float64(k1[7])/max(1, float64(d1-d0)), fails.Load())
}

// l82TwoIPs dials the two addresses in turn.
type l82TwoIPs struct {
	d [2]LinkDialer
	n atomic.Uint64
}

func (d *l82TwoIPs) DialLink(ctx context.Context) (Link, error) {
	return d.d[d.n.Add(1)%2].DialLink(ctx)
}

// TestL82Dark (HS2_L82_DARK=connections, by hand in that netns with
// 10.77.80.2 too): connections past the share's bound (one records sub; raw
// without the key) send 300 B every 500 ms while the second address drops
// everything for 8 s. It only reports.
func TestL82Dark(t *testing.T) {
	users, _ := strconv.Atoi(os.Getenv("HS2_L82_DARK"))
	if users <= 0 {
		t.Skip("by hand")
	}
	ApplyDefaults(true)
	rescueRstOn.Store(true)
	key := bytes.Repeat([]byte{0x5a}, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &tlscarrier.Server{SharedKey: key, Cert: testCert(t), BackendAddr: "127.0.0.1:1"}
	go RunKharej(ctx, KharejConfig{Listener: raw, Server: srv, Panel: l82LabPanel(t)})
	port := freePort(t)
	_, lp, _ := net.SplitHostPort(raw.Addr().String())
	two := &l82TwoIPs{}
	for i, h := range []string{"10.77.80.1:", "10.77.80.2:"} {
		two.d[i] = NewMTCPDialer(h+lp, "lab.example.com", key, "")
	}
	go RunIran(ctx, IranConfig{Dialer: two, Min: 12, Max: 12, PerLink: 500, ListenIP: "127.0.0.1", Ports: []string{port}})
	time.Sleep(5 * time.Second)
	go func() { // all bytes for the share's part
		for ctx.Err() == nil {
			liteBud.add(time.Now().Unix(), 20<<20/50, 0)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	var (
		mu    sync.Mutex
		dark  []float64
		fails atomic.Int64
		on    atomic.Bool
		stop  atomic.Bool
		wg    sync.WaitGroup
	)
	for i := 0; i < users; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", "127.0.0.1:"+port)
			if err != nil {
				fails.Add(1)
				return
			}
			defer c.Close()
			if err := l82Echo(c, 16<<10, byte(2+i%60)); err != nil {
				fails.Add(1)
				return
			}
			c.SetDeadline(time.Time{})
			b := make([]byte, 300)
			for !stop.Load() {
				t0, in := time.Now(), on.Load()
				c.SetReadDeadline(t0.Add(30 * time.Second))
				c.Write(b)
				if _, err := io.ReadFull(c, b); err != nil {
					fails.Add(1)
					return
				}
				if in {
					mu.Lock()
					dark = append(dark, float64(time.Since(t0))/1e6)
					mu.Unlock()
				}
				time.Sleep(time.Until(t0.Add(500 * time.Millisecond)))
			}
		}()
		time.Sleep(30 * time.Millisecond)
	}
	time.Sleep(5 * time.Second)
	l82Log()
	tc := func(a ...string) {
		if out, err := exec.Command("tc", a...).CombinedOutput(); err != nil {
			t.Errorf("tc %v: %v %s", a, err, out)
		}
	}
	on.Store(true)
	for i, d := range []string{"dst", "src"} {
		tc("filter", "add", "dev", "lo", "parent", "1:", "protocol", "ip", "prio", strconv.Itoa(1+i), "u32", "match", "ip", d, "10.77.80.2/32", "action", "drop")
	}
	time.Sleep(8 * time.Second)
	on.Store(false)
	tc("filter", "del", "dev", "lo", "parent", "1:", "prio", "1")
	tc("filter", "del", "dev", "lo", "parent", "1:", "prio", "2")
	time.Sleep(6 * time.Second)
	stop.Store(true)
	wg.Wait()
	slices.Sort(dark)
	at := func(p float64) float64 { return dark[int(p*float64(len(dark)-1))] }
	over := func(v float64) int { i, _ := slices.BinarySearch(dark, v); return len(dark) - i }
	log.Printf("LAB82 dark share=%v granted %d closed %d | messages %d p50/p90/p99/max %.0f/%.0f/%.0f/%.0f >0.5s %d >1s %d >3s %d | lost %d of %d",
		l82On.Load(), l82Stat.granted.Load(), l82Stat.closed.Load(), len(dark), at(.5), at(.9), at(.99), at(1), over(500), over(1000), over(3000), fails.Load(), users)
}
