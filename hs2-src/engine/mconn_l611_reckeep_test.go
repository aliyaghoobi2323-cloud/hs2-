package engine

import (
	"testing"
	"time"
)

func l611Scenario(t *testing.T, on bool) l543Run {
	t.Helper()
	setL614Late(t, l614TestLate)
	old := l611On.Load()
	l611On.Store(on)
	l543Prep = func(m *mConn) { // از آغاز رکوردی: rescueEnable ندیده است
		m.mu.Lock()
		m.rscCap, m.lite = false, true
		m.rkMu.Lock()
		m.rrReleaseLocked()
		m.rkInit, m.rk.on = false, false
		m.rkMu.Unlock()
		m.mu.Unlock()
	}
	t.Cleanup(func() { l611On.Store(old); l543Prep = nil })
	return l543Scenario(t, true)
}

// بی کلید: دانلود رکوردی‌زاده حلقه ندارد و بایت‌های لینک قطع‌شده گم می‌شوند.
func TestL611RecKeepOffStuck(t *testing.T) {
	r := l611Scenario(t, false)
	if r.kWant != 0 || r.arrived {
		t.Fatalf("بی کلید انتظار بی‌حلقه و گیرکرده: %+v", r)
	}
}

// با کلید: همان دانلود کامل و درست می‌رسد (readN بایت‌ها را می‌سنجد).
func TestL611RecKeepOnCovered(t *testing.T) {
	k := l611Stat.kept.Load()
	r := l611Scenario(t, true)
	if !r.arrived || r.err != nil || r.kWant == 0 {
		t.Fatalf("با کلید باید می‌رسید: %+v", r)
	}
	if l611Stat.kept.Load() != k+1 {
		t.Fatalf("kept %d", l611Stat.kept.Load()-k)
	}
}

// سبک، تماس، سوی ایران و پیش از subResendScope حلقه نمی‌گیرند.
func TestL611RecKeepBounds(t *testing.T) {
	setL614Late(t, 0)
	old := l611On.Load()
	l611On.Store(true)
	infl := uint32(1 << 20)
	setDarkcall(t)
	setL543(t, true)
	oR, oC := rescueOn.Load(), rescueRecOn.Load()
	rescueOn.Store(true)
	rescueRecOn.Store(true)
	t.Cleanup(func() { rescueOn.Store(oR); rescueRecOn.Store(oC) })
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return infl, 0, true })
	t.Cleanup(func() { l611On.Store(old) })
	mk := func() *mConn {
		m := &mConn{lite: true, mode: planeLight, sendOff: subResendScope + 1}
		m.subs = []*msub{{m: m}}
		return m
	}
	try := func(name string, want bool, f func(*mConn)) {
		m := mk()
		f(m)
		m.mu.Lock()
		m.l611KeepLocked()
		got := m.rscCap
		m.mu.Unlock()
		if got != want {
			t.Errorf("%s: rscCap=%v", name, got)
		}
	}
	try("سنگین", true, func(*mConn) {})
	try("ایران", false, func(m *mConn) { m.iran = true })
	try("کوچک", false, func(m *mConn) { m.sendOff = subResendScope })
	try("تماس", false, func(m *mConn) { m.callLikeAt = time.Now() })
	try("راه‌راه", false, func(m *mConn) { m.stN = 1 })
	infl = 8 << 10
	try("سبک", false, func(*mConn) {})
	l611On.Store(false)
	infl = 1 << 20
	try("خاموش", false, func(*mConn) {})
}
