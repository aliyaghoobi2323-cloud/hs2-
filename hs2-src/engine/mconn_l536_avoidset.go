package engine

import (
	"reflect"
	"slices"
	"sync/atomic"
)

// l536 HS2_L536_AVOIDSET (default on; "=0" off): a sub pick's avoid list as a
// set when it is long.
//
// Why (l536 lab1, 4000 light conns closed at once and reopened within 1 s,
// like the hourly kharej xray restart): l480 LIVEPICK, l480b NEWPICK and l501
// FIRSTBYTE add every link they rule out to the pick's avoid list, so after a
// storm the list holds up to the whole pool. pickPlaneTiersFP0 checks each
// link against it (steerDraw + up to 3 tiers), so one pick cost O(links ×
// avoid): ~quadratic in the pool. Iran CPU profile across the storm with 500
// links: 24 % of all CPU in avoided (efaceeq), 26 % in pickPlaneTiersFP0;
// the HS2_B457_PICKCAP queue (2 picks at once) grew to ~2800 with waits up to
// 21 s (300 links: ~370, < 1 s), and the light probe's p99 after the storm
// doubled.
//
// What: with >= avoidSetMin entries the list is indexed once per pick in a
// map (same == semantics as avoided: a hit on the link's avoid key or on the
// link itself); entries that cannot be map keys stay in a short list scanned
// as before, and the ZDU pin check is unchanged. The pick's result is
// exactly avoided's. Shorter lists keep the plain scan.
var l536AvoidSet atomic.Bool

const avoidSetMin = 16

func init() { l536AvoidSet.Store(envBoolDefault("HS2_L536_AVOIDSET", true)) }

type avoidIndex struct {
	avoid []any
	set   map[any]struct{} // nil: plain scan of avoid
	rest  []any            // entries that are not usable map keys
}

func newAvoidIndex(avoid []any) (x avoidIndex) {
	x.avoid = avoid
	if len(avoid) < avoidSetMin || !l536AvoidSet.Load() {
		return x
	}
	defer func() { // an entry whose value is not hashable after all: plain scan
		if recover() != nil {
			x.set, x.rest = nil, nil
		}
	}()
	set := make(map[any]struct{}, len(avoid))
	var rest []any
	for _, a := range avoid {
		if a == nil || hashableAny(a) {
			set[a] = struct{}{}
		} else {
			rest = append(rest, a)
		}
	}
	x.set, x.rest = set, rest
	return x
}

// has is avoided(l, x.avoid).
func (x *avoidIndex) has(l Link) bool {
	if x.set == nil {
		return avoided(l, x.avoid)
	}
	k := avoidKey(l)
	if _, ok := x.set[k]; ok {
		return true
	}
	if li := any(l); li != k && hashableAny(li) {
		if _, ok := x.set[li]; ok {
			return true
		}
	}
	for _, a := range x.rest {
		if a == k || a == any(l) {
			return true
		}
	}
	if zduOn.Load() {
		return zduPinAvoids(l, x.avoid)
	}
	return false
}

// skipIndex is the same for a []Link skip list (pickLockedSkipFP: l480
// FIRSTPICK's pickSkip adds every silent link, under the pool's write lock,
// so in a storm every new connection's first pick waited behind picks of
// O(links × skip); l536 PC mutex profile: 93 % of Iran's lock wait there).
type skipIndex struct {
	skip []Link
	set  map[Link]struct{} // nil: slices.Contains
}

func newSkipIndex(skip []Link) (x skipIndex) {
	x.skip = skip
	if len(skip) < avoidSetMin || !l536AvoidSet.Load() {
		return x
	}
	set := make(map[Link]struct{}, len(skip))
	for _, l := range skip {
		if !hashableAny(l) {
			return x
		}
		set[l] = struct{}{}
	}
	x.set = set
	return x
}

// has is slices.Contains(x.skip, l).
func (x *skipIndex) has(l Link) bool {
	if x.set == nil {
		return slices.Contains(x.skip, l)
	}
	if !hashableAny(l) {
		return slices.Contains(x.skip, l)
	}
	_, ok := x.set[l]
	return ok
}

// hashableAny: a can be a map key without a panic (its dynamic type is
// comparable; a struct or array holding an interface is left out, since its
// value may hold an uncomparable one).
func hashableAny(a any) bool {
	t := reflect.TypeOf(a)
	if t == nil {
		return true
	}
	switch t.Kind() {
	case reflect.Struct, reflect.Array, reflect.Interface:
		return t.Comparable() && !holdsIface(t, 0)
	}
	return t.Comparable()
}

func holdsIface(t reflect.Type, d int) bool {
	if d > 4 {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Array:
		return holdsIface(t.Elem(), d+1)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if holdsIface(t.Field(i).Type, d+1) {
				return true
			}
		}
	}
	return false
}
