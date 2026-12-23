package engine

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
)

// l509: the process side of the minute's mem: line (always on, log only):
// resident set from /proc/self/statm, Go heap in use (objects + unused
// span space), heap free but not yet returned to the OS, goroutines.
// runtime/metrics is read instead of ReadMemStats: it does not stop the
// world.
var l509Samples = []metrics.Sample{
	{Name: "/memory/classes/heap/objects:bytes"},
	{Name: "/memory/classes/heap/unused:bytes"},
	{Name: "/memory/classes/heap/free:bytes"},
}

func l509RSS() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return -1
	}
	return l509ParseStatm(string(b), int64(os.Getpagesize()))
}

// l509ParseStatm: the second field of statm is resident pages.
func l509ParseStatm(s string, page int64) int64 {
	f := strings.Fields(s)
	if len(f) < 2 {
		return -1
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return -1
	}
	return n * page
}

func l509MB(b int64) string {
	if b < 0 {
		return "?"
	}
	return strconv.FormatInt((b+512*1024)>>20, 10)
}

func l509FormatRT(rss, inuse, idle int64, gor int) string {
	return fmt.Sprintf(" · rt rss=%sMB heapinuse=%sMB heapidle_unrel=%sMB goroutines=%d", l509MB(rss), l509MB(inuse), l509MB(idle), gor)
}

func l509RTLine() string {
	s := make([]metrics.Sample, len(l509Samples))
	copy(s, l509Samples)
	metrics.Read(s)
	v := func(i int) int64 {
		if s[i].Value.Kind() != metrics.KindUint64 {
			return -1
		}
		return int64(s[i].Value.Uint64())
	}
	inuse := int64(-1)
	if a, b := v(0), v(1); a >= 0 && b >= 0 {
		inuse = a + b
	}
	return l509FormatRT(l509RSS(), inuse, v(2), runtime.NumGoroutine()) + l574GCLine()
}
