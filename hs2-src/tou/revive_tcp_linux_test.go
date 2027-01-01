package tou

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// revNS runs f on a thread inside the network namespace name.
func revNS(t *testing.T, name string, f func() error) {
	t.Helper()
	c := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		ns, err := unix.Open("/run/netns/"+name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			defer unix.Close(ns)
			if err = unix.Setns(ns, unix.CLONE_NEWNET); err == nil {
				err = f()
			}
		}
		c <- err
	}()
	if err := <-c; err != nil {
		t.Fatal(name, err)
	}
}

// revWire is a 40 ms wire between two TUN devices that can be cut. Each end
// has the carrier's own revive; its answer comes 80 ms after the cut ends.
type revWire struct {
	tun  [2]*os.File
	rev  [2]revive
	dead [2]atomic.Bool   // what this end sends is lost
	gen  [2]atomic.Uint64 // a cut drops what is on its way
	late time.Duration    // the copies are this much slower than the rest
	tape revTape
}

// revTape keeps what was delivered around the end of the cut, for a failure.
type revTape struct {
	mu sync.Mutex
	on bool
	t0 time.Time
	l  []string
}

func (p *revTape) start() {
	p.mu.Lock()
	p.on, p.t0 = true, time.Now()
	p.mu.Unlock()
}

func (p *revTape) put(from int, what string, b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.on || len(p.l) >= 400 || len(b) < 40 {
		return
	}
	h := b[int(b[0]&15)*4:]
	u := binary.BigEndian.Uint32
	s := fmt.Sprintf("%8.1f ms %s%s seq %d ack %d len %d", float64(time.Since(p.t0).Microseconds())/1000, [2]string{"kh>ir", "ir>kh"}[from], what, u(h[4:]), u(h[8:]), len(h)-int(h[12]>>4)*4)
	if o := tcpOpt(h, 8); len(o) == 10 {
		s += fmt.Sprintf(" ts %d echo %d", u(o[2:]), u(o[6:]))
	}
	if o := tcpOpt(h, 5); o != nil {
		s += fmt.Sprintf(" sack %d", (len(o)-2)/8)
	}
	p.l = append(p.l, s)
}

type revFly struct {
	at  time.Time
	gen uint64
	b   []byte
}

func (w *revWire) run(from int) {
	fly := make(chan revFly, 1<<16)
	go func() {
		for f := range fly {
			time.Sleep(time.Until(f.at))
			if f.gen == w.gen[from].Load() && !w.dead[from].Load() {
				w.tape.put(from, "", f.b)
				if v := &w.rev[1-from]; v.watch.Load() {
					v.echo([][]byte{f.b}, time.Now(), 80*time.Millisecond)
				}
				w.tun[1-from].Write(f.b)
			}
		}
	}()
	buf := make([]byte, 65536)
	var free time.Time // 40 Mbit/s
	for {
		n, err := w.tun[from].Read(buf)
		if err != nil {
			close(fly)
			return
		}
		now := time.Now()
		if w.rev[from].on.Load() {
			w.rev[from].note(buf[:n], now)
		}
		if !w.dead[from].Load() {
			if free.Before(now) {
				free = now
			}
			free = free.Add(time.Duration(n) * 200)
			fly <- revFly{free.Add(40 * time.Millisecond), w.gen[from].Load(), append([]byte(nil), buf[:n]...)}
		}
	}
}

func (w *revWire) cut(d, lead time.Duration, both bool) {
	set := func(v bool) {
		for i := range w.dead {
			if i == 0 || both {
				w.gen[i].Add(1)
				w.dead[i].Store(v)
			}
		}
	}
	set(true)
	time.Sleep(1400 * time.Millisecond) // the carrier sees it
	for i := range w.rev {
		w.rev[i].mu.Lock()
		w.rev[i].since, w.rev[i].heads = time.Now(), map[uint32]revHead{}
		w.rev[i].on.Store(true)
		w.rev[i].mu.Unlock()
	}
	time.Sleep(d - 1400*time.Millisecond)
	w.tape.start()
	set(false)
	again := func(i int) {
		time.Sleep(80 * time.Millisecond)
		for _, p := range w.rev[i].answered(time.Now()) {
			time.Sleep(40*time.Millisecond + w.late)
			w.tape.put(i, " COPY", p.inner())
			w.tun[1-i].Write(p.inner())
		}
	}
	first, second := 1, 0 // Iran's answer first
	if lead < 0 {
		first, second, lead = 0, 1, -lead
	}
	go again(first)
	time.Sleep(lead)
	go again(second)
}

// A real TCP connection with data both ways through a cut: once the wire is
// back the download must go on at once, not one round trip estimate of the
// length of the cut later (stage 71).
func TestReviveRealTCP(t *testing.T) {
	if os.Getuid() != 0 || testing.Short() {
		t.Skip("needs root and network namespaces")
	}
	for i, c := range []revCut{{false, false, 150, 18600, 0}, {false, false, 0, 18600, 0}, {false, true, 250, 18600, 0}, {true, true, 0, 18600, 0}, {true, true, 150, 18600, 0}, {true, true, -150, 18600, 0},
		{false, false, 150, 18600, 30}, {true, true, 150, 18600, 30}} { // newer acks overtake the copy (stage 93)
		t.Run(fmt.Sprintf("both=%v,sparse=%v,lead=%d,cut=%d,late=%d", c.both, c.sparse, c.lead, c.ms, c.late), func(t *testing.T) {
			t.Parallel()
			reviveRealTCP(t, i, c)
		})
	}
}

// revCut: the download's way only or both; sparse: one short segment is on
// its way at the cut, its ack is lost and the window fills up in the dark;
// how long after Iran's end the other one is answered; the cut's length; how
// much later than the rest the copies arrive (ms).
type revCut struct {
	both     bool
	sparse   bool
	lead, ms int
	late     int
}

func reviveRealTCP(t *testing.T, id int, c revCut) {
	names := [2]string{fmt.Sprintf("st71a%d-%d", os.Getpid(), id), fmt.Sprintf("st71b%d-%d", os.Getpid(), id)}
	ips := [2]string{"198.19.250.0", "198.19.250.1"}
	w := &revWire{late: time.Duration(c.late) * time.Millisecond}
	for i, n := range names {
		if o, err := exec.Command("ip", "netns", "add", n).CombinedOutput(); err != nil {
			t.Skip("no namespace:", string(o))
		}
		t.Cleanup(func() { exec.Command("ip", "netns", "del", n).Run() })
		revNS(t, n, func() error {
			fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			ifr, _ := unix.NewIfreq("st71")
			ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
			if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
				return err
			}
			w.tun[i] = os.NewFile(uintptr(fd), "tun")
			return nil
		})
		for _, c := range [][]string{{"addr", "add", ips[i] + "/31", "dev", "st71"}, {"link", "set", "st71", "mtu", "1436", "up"}} {
			if o, err := exec.Command("ip", append([]string{"-n", n}, c...)...).CombinedOutput(); err != nil {
				t.Fatal(string(o))
			}
		}
		t.Cleanup(func() { w.tun[i].Close() })
	}
	go w.run(0)
	go w.run(1)
	ctl := func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, 20000)
			unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, 65536)
			unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, "bbr")
		})
	}
	var kh, ir net.Conn
	var ln net.Listener
	revNS(t, names[1], func() (err error) {
		ln, err = (&net.ListenConfig{Control: ctl}).Listen(t.Context(), "tcp4", ips[1]+":5201")
		return
	})
	defer ln.Close()
	revNS(t, names[0], func() (err error) {
		kh, err = (&net.Dialer{Control: ctl}).DialContext(t.Context(), "tcp4", ips[1]+":5201")
		return
	})
	defer kh.Close()
	ir, _ = ln.Accept()
	defer ir.Close()
	var got atomic.Int64
	var quiet, dark, over atomic.Bool
	var room atomic.Int64 // what the download still has to say from the cut on
	room.Store(30)
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { // the download: 20 Mbit/s
		defer wg.Done()
		b := make([]byte, 12500)
		for full := time.Now().Add(2800 * time.Millisecond); ; {
			if over.Load() {
				return
			}
			if quiet.Load() {
				time.Sleep(time.Millisecond)
				continue
			}
			if dark.Load() && room.Add(-1) < 0 {
				time.Sleep(time.Millisecond)
				continue
			}
			if _, err := kh.Write(b); err != nil {
				return
			}
			if time.Now().After(full) {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()
	go func() {
		defer wg.Done()
		b := make([]byte, 65536)
		for {
			n, err := ir.Read(b)
			got.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	go func() { // what users send
		defer wg.Done()
		for {
			if _, err := ir.Write(make([]byte, 120)); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	go func() { defer wg.Done(); io.Copy(io.Discard, kh) }()
	info := func() string {
		rc, _ := kh.(*net.TCPConn).SyscallConn()
		s := ""
		rc.Control(func(fd uintptr) {
			if i, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
				s = fmt.Sprintf("state %d rto %d ms srtt %d ms backoff %d unacked %d lost %d retrans %d cwnd %d last data %d ms", i.Ca_state, i.Rto/1000, i.Rtt/1000, i.Backoff, i.Unacked, i.Lost, i.Retrans, i.Snd_cwnd, i.Last_data_sent)
			}
		})
		return s
	}
	time.Sleep(4 * time.Second)
	if c.sparse {
		quiet.Store(true)
		time.Sleep(400 * time.Millisecond)
		kh.Write(make([]byte, 255))
		time.Sleep(60 * time.Millisecond)
		time.AfterFunc(20*time.Millisecond, func() { quiet.Store(false) })
	}
	dark.Store(true)
	t.Log("before:", info())
	w.cut(time.Duration(c.ms)*time.Millisecond, time.Duration(c.lead)*time.Millisecond, c.both)
	t.Log("at the end of the cut:", info())
	n0, at := got.Load(), time.Now()
	for k := 1; got.Load() < n0+200<<10 && time.Since(at) < 15*time.Second; {
		time.Sleep(20 * time.Millisecond)
		if d := time.Since(at); d > time.Duration(k)*300*time.Millisecond {
			if k *= 2; k < 64 {
				t.Log(d.Round(10*time.Millisecond), "after:", info())
			}
		}
	}
	d := time.Since(at)
	t.Logf("went on %v after the cut: %s", d.Round(10*time.Millisecond), info())
	if d > 3*time.Second {
		o, _ := exec.Command("ip", "netns", "exec", names[0], "ss", "-tino").CombinedOutput()
		w.tape.mu.Lock()
		t.Logf("%s\n%s", o, strings.Join(w.tape.l, "\n"))
		w.tape.mu.Unlock()
		t.Errorf("stood still for %v after the wire was back", d.Round(10*time.Millisecond))
	}
	over.Store(true)
	kh.Close()
	ir.Close()
	wg.Wait()
}
