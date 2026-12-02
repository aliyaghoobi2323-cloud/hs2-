package smux

import (
	"io"
	"testing"
	"time"
)

// l496: a slow stream (a call: 400 B every 20 ms = 20 KB/s, far below the
// byte threshold) — without the time rule the sender learns nothing after
// the first read; with SetUpdTime(250ms) its peerConsumed lags its written
// count by at most ~one interval of data.
func updTimeRun(t *testing.T, d time.Duration, aw bool) (lag uint32, sent uint64) {
	return updTimeRunM(t, d, aw, -1)
}

// mark: -1 all streams; 0 call-only, the stream unmarked; 1 call-only, marked
func updTimeRunM(t *testing.T, d time.Duration, aw bool, mark int) (lag uint32, sent uint64) {
	SetUpdTime(d)
	defer SetUpdTime(0)
	SetUpdCallOnly(mark >= 0)
	defer SetUpdCallOnly(false)
	cfg := func() *Config {
		if aw {
			return awConfig(newAW(4<<20, 1<<20))
		}
		c := DefaultConfig()
		c.Version = 2
		c.MaxStreamBuffer = 64 << 10
		c.MaxReceiveBuffer = 1 << 20
		return c
	}
	cli, srv := pair(t, time.Millisecond, cfg(), cfg())
	cs, err := cli.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Write(make([]byte, 400)); err != nil {
		t.Fatal(err)
	}
	rs, err := srv.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	if mark == 1 {
		rs.SetUpdCall(true) // the receiving side marks it: its reads send the UPDs
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(rs, make([]byte, 400*76))
		done <- err
	}()
	before := UpdTimeSent.Load()
	for i := 0; i < 75; i++ { // 1.5 s
		time.Sleep(20 * time.Millisecond)
		if _, err := cs.Write(make([]byte, 400)); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	w, c := cs.AckMarks()
	return w - c, UpdTimeSent.Load() - before
}

func TestL496UpdTimeOff(t *testing.T) {
	for _, aw := range []bool{false, true} {
		lag, sent := updTimeRun(t, 0, aw)
		if lag < 10000 || sent != 0 {
			t.Errorf("aw %v: off: lag %d sent %d (want the byte rule only: >= 10000 unreported, no time UPD)", aw, lag, sent)
		}
	}
}

func TestL496UpdTimeOn(t *testing.T) {
	for _, aw := range []bool{false, true} {
		lag, sent := updTimeRun(t, 250*time.Millisecond, aw)
		// 250 ms of 20 KB/s = 5 KB, plus scheduling slack
		if lag > 8000 {
			t.Errorf("aw %v: on: %d bytes still unreported", aw, lag)
		}
		// 1.5 s / 250 ms ~ 6 time UPDs; never one per read (75)
		if sent < 3 || sent > 12 {
			t.Errorf("aw %v: on: %d time UPDs, want ~6", aw, sent)
		}
	}
}

// an idle stream sends nothing; a fast stream (byte rule) adds few time UPDs
func TestL496UpdTimeFastStream(t *testing.T) {
	SetUpdTime(250 * time.Millisecond)
	defer SetUpdTime(0)
	cli, srv := pair(t, time.Millisecond, awConfig(newAW(4<<20, 1<<20)), awConfig(newAW(4<<20, 1<<20)))
	cs, err := cli.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	const total = 8 << 20
	go func() { cs.Write(make([]byte, total)) }()
	rs, err := srv.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	before := UpdTimeSent.Load()
	if _, err := io.ReadFull(rs, make([]byte, total)); err != nil {
		t.Fatal(err)
	}
	if n := UpdTimeSent.Load() - before; n > 4 {
		t.Errorf("fast stream: %d time UPDs", n)
	}
	time.Sleep(600 * time.Millisecond) // idle: no reads, no UPDs
	if n := UpdTimeSent.Load() - before; n > 4 {
		t.Errorf("idle: %d time UPDs", n)
	}
}

// l496b: call-only mode: an unmarked slow stream keeps the byte rule alone,
// a marked one gets the time rule; a mark on the sending side does nothing.
func TestL496UpdCallOnly(t *testing.T) {
	for _, aw := range []bool{false, true} {
		if lag, sent := updTimeRunM(t, 250*time.Millisecond, aw, 0); lag < 10000 || sent != 0 {
			t.Errorf("aw %v: unmarked: lag %d sent %d (want byte rule only)", aw, lag, sent)
		}
		if lag, sent := updTimeRunM(t, 250*time.Millisecond, aw, 1); lag > 8000 || sent < 3 || sent > 12 {
			t.Errorf("aw %v: marked: lag %d sent %d (want ~6 time UPDs)", aw, lag, sent)
		}
	}
}
