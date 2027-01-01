package engine

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// TestL80Lab (HS2_L80_LAB=seconds, by hand in a netns whose lo delays and
// drops what goes to or from 10.77.80.1, the links' address): the probes of a
// tunnel with some light users, with the budget full (HS2_L573_LABCAP=1: one
// copy) or open (two). It only reports; l80 lines and counts go to the log.
func TestL80Lab(t *testing.T) {
	sec, _ := strconv.Atoi(os.Getenv("HS2_L80_LAB"))
	if sec <= 0 {
		t.Skip("by hand")
	}
	mconnOn.Store(true) // one test a process: nothing is put back
	mconnLite.Store(true)
	liteHedge, liteHedge3, liteHedge4, liteHedge7, liteHedge8 = true, true, true, true, true
	rescueOn.Store(os.Getenv("HS2_L80_LAB_RESCUE") != "0")
	linkCCRefresh.Store(true)
	l559Every, l80PerMin = 50*time.Millisecond, 100000
	key := bytes.Repeat([]byte{0x5a}, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := net.Listen("tcp", "10.77.80.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &tlscarrier.Server{SharedKey: key, Cert: testCert(t), BackendAddr: "127.0.0.1:1"}
	go RunKharej(ctx, KharejConfig{Listener: raw, Server: srv, Panel: echoPanel(t)})
	port := freePort(t)
	go RunIran(ctx, IranConfig{
		Dialer: NewMTCPDialer(raw.Addr().String(), "lab.example.com", key, ""),
		Min:    12, Max: 12, PerLink: 50, ListenIP: "127.0.0.1", Ports: []string{port},
	})
	time.Sleep(4 * time.Second)
	users, _ := strconv.Atoi(os.Getenv("HS2_L80_LAB_USERS"))
	for i := 0; i < users; i++ { // a light user: 2 KB echoed every 20 ms
		go func() {
			c, err := net.Dial("tcp", "127.0.0.1:"+port)
			if err != nil {
				return
			}
			go io.Copy(io.Discard, c)
			b := make([]byte, 2048)
			for ctx.Err() == nil {
				if _, err := c.Write(b); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			c.Close()
		}()
	}
	time.Sleep(time.Duration(sec) * time.Second)
	s := l559Stat.h.snapshot()
	q := func(p float64) float64 { v, _ := s.Quantile(p); return float64(v) / 1000 }
	log.Printf("LAB probes %d fail %d p50/p90/p99/p999 %.1f/%.1f/%.1f/%.1f", s.Count(), l559Stat.fail.Load(), q(.5), q(.9), q(.99), q(.999))
	log.Printf("LAB one copy n=%d slow=%d (budget %d) two n=%d slow=%d", l80Stat.one.Load(), l80Stat.oneSlow.Load(), l80Stat.budget.Load(), l80Stat.two.Load(), l80Stat.twoSlow.Load())
	log.Printf("LAB slow with PROBE_RTT %d; minrtt re-inits %d late %d busy %d warm %d; us200 %d quiet %d held %d", l80Stat.prtt.Load(), l80MinRTTStat.n.Load(), l80MinRTTStat.missed.Load(), l80MinRTTStat.busy.Load(), l80MinRTTStat.warm.Load(),
		ccRefreshStat.n.Load(), ccRefreshStat.idle.Load(), ccRefreshStat.held.Load())
}
