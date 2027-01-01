package engine

import "testing"

// l80Kernel plays a BBR link that is light but not quiet: 40 KB a tick, in
// STARTUP or PROBE_BW, its min-RTT clock restarted only by a re-init. It
// returns the ticks (of n) at which the clock ran out (10 s = 5 ticks).
func l80Kernel(n int, perTick uint64, ci ccInfo) (expired, reinits int) {
	st := &ccRefreshState{}
	acked, age := uint64(1), 0
	for i := 0; i < n; i++ {
		acked += perTick
		if age++; age > 5 {
			expired++
			age = 0
		}
		ccRefreshTick(st, tcpStat{bytesAcked: acked, notsent: uint32(i % 2 * 1000)},
			func() (ccInfo, bool) { return ci, true }, func() bool { age = 0; reinits++; return true })
	}
	return
}

// TestL80MinRTT: a light link never lets BBR's 10 s min-RTT clock run out with
// the key; without it every state of it does, again and again.
func TestL80MinRTT(t *testing.T) {
	o := l80MinRTT
	defer func() { l80MinRTT = o }()
	startup := ccInfo{bbr: true, gain: ccBBRHighGain, cwndGain: ccBBRHighGain, bwBytes: 1e6}
	probeBW := ccInfo{bbr: true, gain: 256, cwndGain: 512, bwBytes: 1e6}
	warm := ccInfo{bbr: true, gain: 256, cwndGain: 512, bwBytes: 1e7}
	for _, c := range []struct {
		name string
		ci   ccInfo
	}{{"startup", startup}, {"probe_bw", probeBW}} {
		l80MinRTT = false
		if e, _ := l80Kernel(300, 40<<10, c.ci); e == 0 {
			t.Fatalf("%s: key off, no PROBE_RTT: the test shows nothing", c.name)
		}
		l80MinRTT = true
		e, r := l80Kernel(300, 40<<10, c.ci)
		if e != 0 {
			t.Fatalf("%s: %d PROBE_RTT with the key", c.name, e)
		}
		if r > 300/l80FreshTicks+1 {
			t.Fatalf("%s: %d re-inits in 300 ticks", c.name, r)
		}
	}
	// a transfer and a warm link are left alone
	if _, r := l80Kernel(50, 3<<20, probeBW); r != 0 {
		t.Fatal("re-init on a transfer")
	}
	if _, r := l80Kernel(50, 40<<10, warm); r != 0 {
		t.Fatal("re-init on a warm link")
	}
	if _, r := l80Kernel(50, 40<<10, ccInfo{}); r != 0 {
		t.Fatal("re-init on a link without BBR")
	}
}
