package main

import (
	"testing"
	"time"
)

// l618: تخلیه از همان آغاز، یک بار و با مهلت مؤثر (پس از کف zduDrainFloor) بستن
// پخش بیکارها را راه می‌اندازد؛ پایان تخلیه منتظر آن نمی‌ماند.
func TestZDUDrainStartsSoft(t *testing.T) {
	r := newRig(t, okTime)
	r.behave = goodChild
	r.statsU = 0
	got := make(chan time.Time, 2)
	block := make(chan struct{})
	defer close(block)
	r.o.soft = func(d time.Time) { got <- d; <-block }
	if res := r.o.handover(); res != "ok" {
		t.Fatalf("result %q\n%s", res, r.logText())
	}
	select {
	case d := <-got:
		if !d.After(okTime) || d.Unix() != zduDrainUntil.Load() {
			t.Fatalf("soft drain got the deadline %v, the drain ends at %v", d, time.Unix(zduDrainUntil.Load(), 0).UTC())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the soft drain never started")
	}
	select {
	case <-r.exited:
	case <-time.After(3 * time.Second):
		t.Fatalf("the drain end waited for the soft drain\n%s", r.logText())
	}
	if len(got) != 0 {
		t.Fatal("started twice")
	}
}
