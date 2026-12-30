package tou

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/mmsg"
	"golang.org/x/sys/unix"
)

// Datagrams of any mix of sizes arrive whole and in order, merged or not, also
// when the kernel refuses to merge on this socket (then for good).
func TestSendGSO(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer rx.Close()
		defer tx.Close()
		rx.SetReadBuffer(4 << 20)
		rc, _ := tx.SyscallConn()
		if !mmsg.HasUDPSegment(rc) {
			t.Skip("no UDP_SEGMENT")
		}
		if refuse {
			rc.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_NO_CHECK, 1) })
			if err != nil {
				t.Fatal(err)
			}
		}
		s := &usock{u: tx, rc: rc}
		s.gso.Store(true)
		r := &runner{link: mustLink(t, testConf(t, false, true, nil), testKey), sock: s, u: tx, rc: rc, logf: t.Logf}
		b := mmsg.NewBatch(batchN)
		sizes := []int{1455, 1455, 1455, 900, 1455, 60, 60, 61, 1455, 1455, 1, 1455}
		for len(sizes) < batchN {
			sizes = append(sizes, 1455)
		}
		var bufs [][]byte
		want := 0
		for i, n := range sizes {
			bufs = append(bufs, bytes.Repeat([]byte{byte(i + 1)}, n))
			want += n + r.p.outerIPUDPSize
		}
		sent, n := r.send(b, bufs, mmsg.SockaddrOf(rx.LocalAddr().(*net.UDPAddr).AddrPort()))
		if sent != len(bufs) || n != want || r.c.TxErr.Load() != 0 {
			t.Fatalf("refuse %v: sent %d of %d, %d of %d bytes, errors %d", refuse, sent, len(bufs), n, want, r.c.TxErr.Load())
		}
		if s.gso.Load() == refuse || (r.c.TxMerged.Load() == 0) != refuse {
			t.Fatalf("refuse %v: gso %v, merged %d", refuse, s.gso.Load(), r.c.TxMerged.Load())
		}
		got := make([]byte, 65536)
		rx.SetReadDeadline(time.Now().Add(3 * time.Second))
		for i := range bufs {
			n, err := rx.Read(got)
			if err != nil || !bytes.Equal(got[:n], bufs[i]) {
				t.Fatalf("refuse %v: datagram %d: %d bytes, %v", refuse, i, n, err)
			}
		}
	}
}

func memPkt(port uint32, n int) *pkt {
	p := pktPool.Get().(*pkt)
	p.n = n
	b := p.inner()
	b[0] = 0x45
	binary.BigEndian.PutUint32(b[20:], port)
	return p
}

// All queues of a process together stay under one limit, a quiet path still
// gets its packets through, and an ended path gives its share back.
func TestQueueMemoryLimit(t *testing.T) {
	t.Setenv("HS2_TOU_QMEM_MB", "4") // 2048 packets
	m := newQmem()
	var qs []*fairQ
	for i := 0; i < 9; i++ {
		q := newFairQ(16 << 20)
		q.mem = m
		qs = append(qs, q)
	}
	var wg sync.WaitGroup
	for _, q := range qs[:8] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5000; i++ {
				q.push(memPkt(uint32(i%50), 1400))
			}
		}()
	}
	wg.Wait()
	// the check is not one step with the add: at most one packet per path over
	if h := m.held.Load(); h > m.limit+8 || h < m.limit/2 {
		t.Fatalf("held %d of %d", h, m.limit)
	}
	light := qs[8]
	for i := 0; i < 5; i++ {
		light.push(memPkt(9, 60))
	}
	if light.n != 5 || light.drops != 0 {
		t.Fatalf("quiet path: holds %d, dropped %d", light.n, light.drops)
	}
	for _, q := range qs {
		q.close()
		q.push(memPkt(1, 60)) // late, from the reader
	}
	if h := m.held.Load(); h != 0 {
		t.Fatalf("%d packets still counted", h)
	}
	t.Setenv("HS2_TOU_QMEM_MB", "0")
	if newQmem() != nil {
		t.Fatal("0 is not off")
	}
}

// A burst wakes a waiting sender once, with all of it there.
func TestPushBurst(t *testing.T) {
	q := newFairQ(1 << 20)
	got := make(chan int)
	go func() { got <- len(q.pop(nil, 64, 1<<20, nil)) }()
	for w := false; !w; time.Sleep(time.Millisecond) {
		q.mu.Lock()
		w = q.waiting
		q.mu.Unlock()
	}
	var ps []*pkt
	for i := 0; i < 20; i++ {
		ps = append(ps, memPkt(5, 1400))
	}
	q.push(ps...)
	if n := <-got; n != 20 {
		t.Fatalf("the sender got %d of 20", n)
	}
}
