package engine

import (
	"testing"
	"time"
)

// l508 (HS2_L508_V6SHARE, cmd/hs2/lb_l508_v6share.go): with the per-Iran-IP
// weights the v6 path is one path among others for auto2 — a lossy v6 drops
// at once like any path; a v6 path better than lossy IPv4 paths takes more,
// up to lb2CapX × its share.
func l508LB(t *testing.T) (*LB, *time.Time) {
	t.Helper()
	// kharej {k1 34, k2 33} × Iran {a 13, b 13} (IPv4) + kharej6 × Iran6 12;
	// weights per Iran IP ×1000 as cmd/hs2 builds them with the key on.
	paths := []LBPath{
		{Local: "k1", Remote: "a", Addr: "a:1", Weight: 6597, Primary: true},
		{Local: "k2", Remote: "a", Addr: "a:1", Weight: 6403},
		{Local: "k1", Remote: "b", Addr: "b:1", Weight: 6597},
		{Local: "k2", Remote: "b", Addr: "b:1", Weight: 6403},
		{Local: "k6", Remote: "a6", Addr: "a6:1", Weight: 12000},
	}
	b, err := NewLB(paths, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.SetAuto(true)
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	return b, &now
}

func l508Feed(b *LB, now *time.Time, n int, v4, v6 float64) {
	for i := 0; i < n; i++ {
		*now = now.Add(5 * time.Second)
		b.adapt2(map[int]q2Reading{0: {loss: v4}, 1: {loss: v4}, 2: {loss: v4}, 3: {loss: v4}, 4: {loss: v6}})
	}
}

func TestL508LossyV6Drops(t *testing.T) {
	withAuto2(t)
	b, now := l508LB(t)
	l508Feed(b, now, 3, 0.003, 0.003)
	sh := lbShares(b.paths, b.mult)
	if sh[4] < 30 || sh[4] > 32 { // 12/38.4 = 31%
		t.Fatalf("v6 share at equal quality %.1f%%", sh[4])
	}
	l508Feed(b, now, 2, 0.003, 0.07)
	sh = lbShares(b.paths, b.mult)
	t.Logf("v6 lossy: factor %.2f share %.1f%%", b.mult[4], sh[4])
	if b.mult[4] > 0.1+1e-9 || sh[4] > 5 {
		t.Fatalf("lossy v6 not cut: factor %.2f share %.1f%%", b.mult[4], sh[4])
	}
}

func TestL508GoodV6Rises(t *testing.T) {
	withAuto2(t)
	b, now := l508LB(t)
	l508Feed(b, now, 3, 0.003, 0.003)
	base := lbShares(b.paths, b.mult)[4]
	for i := 0; i < 30; i++ {
		l508Feed(b, now, 1, 0.06, 0.001)
	}
	sh := lbShares(b.paths, b.mult)
	t.Logf("v4 lossy: v6 share %.1f%% (base %.1f%%), factors %.2f", sh[4], base, b.mult)
	if sh[4] < 60 {
		t.Fatalf("v6 share %.1f%% with every IPv4 path at 6%% loss", sh[4])
	}
}
