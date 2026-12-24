package main

import (
	"testing"
	"time"
)

// l623: مرگ پروسهٔ نو در میان تخلیه: علامت RST پیش از خروج ناموفق، و یک بار.
func TestL623DrainAbortMarksRst(t *testing.T) {
	r := newRig(t, okTime)
	r.behave = goodChild
	r.statsU = 5
	order := make(chan string, 4)
	r.o.abortRst = func() string { order <- "rst"; return "l623 marked" }
	r.o.exitFail = func(string) { order <- "exit" }
	if got := r.o.handover(); got != "ok" {
		t.Fatalf("result %q\n%s", got, r.logText())
	}
	time.Sleep(120 * time.Millisecond)
	r.child.Kill()
	for _, want := range []string{"rst", "exit"} {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("%q before %q: the kernel would close cut transfers with a FIN", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no %q\n%s", want, r.logText())
		}
	}
}
