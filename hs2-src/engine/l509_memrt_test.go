package engine

import (
	"runtime"
	"strings"
	"testing"
)

func TestL509MemRT(t *testing.T) {
	if got := l509ParseStatm("12345 2560 300 1 0 900 0\n", 4096); got != 2560*4096 {
		t.Fatalf("statm: %d", got)
	}
	if got := l509ParseStatm("bad", 4096); got != -1 {
		t.Fatalf("bad statm: %d", got)
	}
	if got := l509FormatRT(10<<20, 3<<20+600*1024, -1, 42); got != " · rt rss=10MB heapinuse=4MB heapidle_unrel=?MB goroutines=42" {
		t.Fatalf("format: %q", got)
	}
	l := l509RTLine()
	if !strings.Contains(l, "heapinuse=") || strings.Contains(l, "heapinuse=?") || !strings.Contains(l, "goroutines=") {
		t.Fatalf("line: %q", l)
	}
	if runtime.GOOS == "linux" && strings.Contains(l, "rss=?") {
		t.Fatalf("no rss on linux: %q", l)
	}
	if !strings.Contains(memLogLine(), " · rt rss=") {
		t.Fatal("mem: line lacks rt")
	}
}
