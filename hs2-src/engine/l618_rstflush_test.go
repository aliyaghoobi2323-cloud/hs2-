package engine

import (
	"io"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l618Slow: نویسنده‌ای که اندکی دیر می‌رسد؛ مسابقهٔ end با نویسندهٔ RST را قطعی می‌کند.
type l618Slow struct{ *smux.Stream }

func (s l618Slow) Write(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	return s.Stream.Write(p)
}

func l618Key(t *testing.T, on bool) {
	old := l618RstOn.Load()
	l618RstOn.Store(on)
	t.Cleanup(func() { l618RstOn.Store(old) })
}

// l618Cut: کاربر ایران با RST می‌برد (همان ترتیب serveUserMConn)؛ آنچه خارج روی
// زیراتصال می‌خواند و شمار آزادسازی جای لینک.
func l618Cut(t *testing.T, id uint64) (got []byte, released int) {
	cs, ss := smuxPair(t)
	cl, sv := b322Streams(t, cs, ss, 1)
	e := &mconnEdge{id: id}
	rel := make(chan struct{}, 4)
	sub := &mconnSub{stream: l618Slow{cl[0]}, edge: e, release: func() { rel <- struct{}{} }}
	mconnPlaneGauge(sub.plane).Add(1)
	e.subs, e.opened = []*mconnSub{sub}, 1
	n := 0
	mc, err := newMConnIran(id, func(mPlane, []any) (mSub, any, error) {
		if n++; n > 1 {
			return nil, nil, io.ErrClosedPipe
		}
		return sub, "k", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.b458MC.Store(mc)
	mc.abort()
	mc.Close()
	closeWaitEnd(mc)
	e.end()
	sv[0].SetReadDeadline(time.Now().Add(3 * time.Second))
	got, err = io.ReadAll(sv[0])
	if err != nil {
		t.Fatalf("the stream never ended: %v after %x", err, got)
	}
	b322WaitFor(t, "release", func() bool { return len(rel) > 0 })
	time.Sleep(20 * time.Millisecond)
	return got, len(rel)
}

// بی رفع سرخ است: end جریان را پیش از رکورد RST می‌بندد و خارج EOF برهنه می‌بیند.
func TestL618RstBeforeClose(t *testing.T) {
	l618Key(t, true)
	k0 := l618RstKept.Load()
	for i := 0; i < 10; i++ {
		got, rel := l618Cut(t, uint64(61800+i))
		if len(got) == 0 || got[len(got)-1] != mRecRst {
			t.Fatalf("round %d: the exit read EOF without the RST record (%x)", i, got)
		}
		if rel != 1 {
			t.Fatalf("round %d: link place released %d times, want 1", i, rel)
		}
	}
	if l618RstKept.Load()-k0 != 10 {
		t.Fatalf("kept %d, want 10", l618RstKept.Load()-k0)
	}
}

// کلید خاموش: رفتار پیشین (EOF بی RST)، بی شمارش.
func TestL618RstKeyOff(t *testing.T) {
	l618Key(t, false)
	k0 := l618RstKept.Load()
	got, rel := l618Cut(t, 61850)
	if len(got) > 0 && got[len(got)-1] == mRecRst {
		t.Fatalf("key off still delivered the RST (%x)", got)
	}
	if rel != 1 || l618RstKept.Load() != k0 {
		t.Fatalf("released %d, kept +%d", rel, l618RstKept.Load()-k0)
	}
}

// جریانی که نویسنده‌اش گیر کرده (پنجرهٔ بسته) نشت نمی‌کند: زمان‌سنج mRSTWait می‌بندد.
func TestL618StuckWriterCloses(t *testing.T) {
	l618Key(t, true)
	block := make(chan struct{})
	rel := make(chan struct{}, 4)
	e := &mconnEdge{id: 61860}
	sub := &mconnSub{stream: &l618Stuck{block: block}, edge: e, release: func() { rel <- struct{}{} }}
	mconnPlaneGauge(sub.plane).Add(1)
	e.subs, e.opened = []*mconnSub{sub}, 1
	n := 0
	mc, err := newMConnIran(61860, func(mPlane, []any) (mSub, any, error) {
		if n++; n > 1 {
			return nil, nil, io.ErrClosedPipe
		}
		return sub, "k", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.b458MC.Store(mc)
	mc.abort()
	e.end()
	select {
	case <-rel:
		t.Fatal("closed before its writer's time")
	case <-time.After(mRSTWait / 2):
	}
	select {
	case <-rel:
	case <-time.After(2 * mRSTWait):
		t.Fatal("a stuck RST writer kept the stream open")
	}
}

type l618Stuck struct{ block chan struct{} }

func (s *l618Stuck) Read([]byte) (int, error)  { <-s.block; return 0, io.ErrClosedPipe }
func (s *l618Stuck) Write([]byte) (int, error) { <-s.block; return 0, io.ErrClosedPipe }
func (s *l618Stuck) Close() error              { close(s.block); return nil }
