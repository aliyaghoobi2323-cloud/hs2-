package engine

import "testing"

// TestL98BudFloor: ۲۰ کیلوبایت بر ثانیه ترافیک: بی کف هیچ اجازه‌ای نیست؛ با کف هست و از آن نمی‌گذرد. در ترافیک زیاد کف اثری ندارد.
func TestL98BudFloor(t *testing.T) {
	defer resetLiteBudget()
	o := l98Floor
	t.Cleanup(func() { l98Floor = o })
	run := func(floorKBps, allKBps int64) (n int64) {
		resetLiteBudget()
		l98Floor = floorKBps << 10 * mLiteCapWindow
		var b l82Share
		for s := range int64(30) {
			liteBud.add(1000+s, int(allKBps<<10), 0)
			for range 10 {
				if b.take(1000+s, int64(2*l82Conn)) == nil && s >= mLiteCapWindow {
					n++
				}
			}
		}
		return n
	}
	if n := run(0, 20); n != 0 {
		t.Fatalf("no floor: %d grants", n)
	}
	n := run(32, 20)
	if kb := n * int64(2*l82Conn) >> 10 / 25; n == 0 || kb > 33 {
		t.Fatalf("floor 32 KB/s: %d grants, %d KB/s", n, kb)
	}
	if a, b := run(0, 20<<10), run(32, 20<<10); a != b || a == 0 {
		t.Fatalf("busy tunnel: %d grants without, %d with the floor", a, b)
	}
}
