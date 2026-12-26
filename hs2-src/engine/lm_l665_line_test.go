package engine

import (
	"strings"
	"testing"
)

// سطر ۶۰ ثانیه‌ای شمارنده‌ها و سقف را با هم دارد.
func TestL665Line(t *testing.T) {
	l := l665Line(160)
	for _, w := range []string{"links 160 ", " marked ", " replaced ", " capped ", " limit 10 per 10s"} {
		if !strings.Contains(l, w) {
			t.Fatalf("%q not in %q", w, l)
		}
	}
	if l665Every != 300 || l655Limit(3) != 1 {
		t.Fatalf("every %d limit(3) %d", l665Every, l655Limit(3))
	}
}
