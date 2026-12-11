package cache

import "testing"

// read plays one successful disk read of h through the probe.
func (p *hotReadProbe) read(h uint32, hits *[len(hotReadProbeSizes)]int64) {
	p.admit(h, p.lookup(h), hits)
}

func TestHotReadProbe_CountsRepeatReadsUntilSlotIsTaken(t *testing.T) {
	p := newHotReadProbe()
	var hits [len(hotReadProbeSizes)]int64
	const h = uint32(0xABCDE)

	p.read(h, &hits)
	if hits != [len(hotReadProbeSizes)]int64{} {
		t.Fatalf("first read counted as a hit: %v", hits)
	}

	p.read(h, &hits)
	if want := [len(hotReadProbeSizes)]int64{1, 1, 1, 1, 1, 1}; hits != want {
		t.Fatalf("repeat read: hits = %v, want %v", hits, want)
	}

	// A hash that shares h's slot in the smallest table only evicts it there.
	p.read(h+uint32(hotReadProbeSizes[0]), &hits)
	p.read(h, &hits)
	if want := [len(hotReadProbeSizes)]int64{1, 2, 2, 2, 2, 2}; hits != want {
		t.Fatalf("after eviction from the smallest table: hits = %v, want %v", hits, want)
	}
}

// A key is held only once a read of it has succeeded: a lookup alone admits
// nothing, so a failed read, a key repeated in one batch and a key whose
// earlier read is still in flight are all misses.
func TestHotReadProbe_OnlyASuccessfulReadAdmits(t *testing.T) {
	p := newHotReadProbe()
	var hits [len(hotReadProbeSizes)]int64

	for _, h := range []uint32{0xABCDE, 0} { // 0 is stored as 1
		first, second := p.lookup(h), p.lookup(h) // two reads issued, none done
		if first != 0 || second != 0 {
			t.Fatalf("h=%#x: lookups before any admit = %03b, %03b, want 0", h, first, second)
		}
		p.admit(h, first, &hits)
		p.admit(h, second, &hits)
		if hits != [len(hotReadProbeSizes)]int64{} {
			t.Fatalf("h=%#x: reads issued before the first finished counted as hits: %v", h, hits)
		}
		if all := uint8(1<<len(hotReadProbeSizes) - 1); p.lookup(h) != all {
			t.Fatalf("h=%#x: lookup after a successful read = %b, want %b", h, p.lookup(h), all)
		}
	}
}

func TestHotReadProbe_Nil_IsNoOp(t *testing.T) {
	var p *hotReadProbe
	var hits [len(hotReadProbeSizes)]int64
	p.admit(1, p.lookup(1), &hits)
	p.emit(1, &hits)
	if hits != [len(hotReadProbeSizes)]int64{} {
		t.Fatalf("nil probe counted hits: %v", hits)
	}
}
