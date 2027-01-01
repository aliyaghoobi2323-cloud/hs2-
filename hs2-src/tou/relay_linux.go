package tou

import (
	"bufio"
	"io"
	"net"
	"os"
	"time"
)

// listenRelay takes the pair's datagrams that came over TCP, from this host's hs2.
func (r *runner) listenRelay() (io.Closer, error) {
	path := RelayInSocket(r.dir, r.relayID())
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.takeRelay(c)
		}
	}()
	return ln, nil
}

func (r *runner) takeRelay(c net.Conn) {
	defer c.Close()
	go func() { <-r.done; c.Close() }()
	br := bufio.NewReaderSize(c, 64<<10)
	var buf [2048 + relayHead]byte
	in := make([][]byte, 1)
	for {
		_, f, err := ReadRelay(br, buf[:])
		if err != nil {
			return
		}
		now := time.Now()
		r.rxMu.Lock()
		inner, reply := r.handle(f[relayHead:], r.p.remote, now)
		in = in[:0]
		if inner != nil {
			r.c.RxTCP.Add(1)
			in = append(in, inner)
		}
		if in = r.takeFixed(in); len(in) > 0 {
			if k, err := r.deliver(in); err != nil {
				r.c.TunErr.Add(1)
			} else {
				r.c.RxPkts.Add(uint64(k))
			}
		}
		r.rxMu.Unlock()
		if reply != nil {
			r.sendOne(reply, &r.p.remote)
		}
	}
}
