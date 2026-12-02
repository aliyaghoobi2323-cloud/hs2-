package engine

import (
	"bytes"
	"log"
	"os"
	"sync"
	"testing"
)

// l491r: test-only race fix (go test -race). A test that sends the std log
// into a bytes.Buffer races with every background goroutine that logs while
// it runs (the test-binary rescue sweeper's 10 s line, mconn_rescue_knob_test.go;
// pools or hedges another test left running): log serialises its own Write
// calls, but the test's Reset/String run outside that lock. TestB437PileLogsOnlySpikes
// failed this way (b437_log_test.go buf.Reset vs the sweeper's log.Print). logBuf
// takes one lock for Write, Reset and String.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) Reset() {
	l.mu.Lock()
	l.b.Reset()
	l.mu.Unlock()
}

// captureLog: the std log goes to a fresh logBuf until the test ends.
func captureLog(t testing.TB) *logBuf {
	lb := &logBuf{}
	log.SetOutput(lb)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return lb
}
