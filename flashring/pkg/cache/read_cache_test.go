package cache

import (
	"bytes"
	"sync"
	"testing"
	"unsafe"
)

// newReadCacheForTest gives each of 4 shards the minimum 1 MiB segment.
func newReadCacheForTest(t *testing.T) *readCache {
	t.Helper()
	rc, err := newReadCache(4*readCacheMinSegment, 4)
	if err != nil {
		t.Fatalf("newReadCache: %v", err)
	}
	t.Cleanup(rc.close)
	return rc
}

func record(fill byte, n int) []byte { return bytes.Repeat([]byte{fill}, n) }

func TestReadCache_GetReturnsWhatWasPutAtThatShardOffsetAndLength(t *testing.T) {
	rc := newReadCacheForTest(t)
	rec := record('a', 1000)
	rc.put(1, 4096, rec)

	got := rc.get(1, 4096, 1000)
	if !bytes.Equal(got, rec) {
		t.Fatalf("get = %d bytes, want the 1000 put", len(got))
	}
	got[0] = 'z' // the caller owns the copy
	if again := rc.get(1, 4096, 1000); !bytes.Equal(again, rec) {
		t.Fatal("changing a returned record changed the cached one")
	}

	for name, miss := range map[string][]byte{
		"another offset": rc.get(1, 8192, 1000),
		"another length": rc.get(1, 4096, 999),
		"another shard":  rc.get(2, 4096, 1000),
		"zero length":    rc.get(1, 4096, 0),
	} {
		if miss != nil {
			t.Errorf("%s: get returned %d bytes, want a miss", name, len(miss))
		}
	}
}

// The arena is a ring: once a segment's worth of newer records has been
// written, the oldest is gone, and what get returns is never a newer
// record's bytes.
func TestReadCache_OldestRecordsAreOverwrittenFirst(t *testing.T) {
	rc := newReadCacheForTest(t)
	const n = 1024
	total := 2 * readCacheMinSegment / n // two laps of shard 0's arena
	for i := 0; i < total; i++ {
		rc.put(0, int64(i)*n, record(byte(i), n))
	}

	if got := rc.get(0, 0, n); got != nil {
		t.Fatal("the first record survived two laps of the arena")
	}
	held := 0
	for i := 0; i < total; i++ {
		got := rc.get(0, int64(i)*n, n)
		if got == nil {
			continue
		}
		held++
		if !bytes.Equal(got, record(byte(i), n)) {
			t.Fatalf("record %d came back with another record's bytes", i)
		}
	}
	if last := rc.get(0, int64(total-1)*n, n); last == nil {
		t.Fatal("the newest record is not held")
	}
	if held == 0 || held > readCacheMinSegment/n {
		t.Fatalf("%d records held, want between 1 and the %d that fit", held, readCacheMinSegment/n)
	}
}

// A record that would run past the end of the arena starts again at its
// beginning, so it always comes back whole.
func TestReadCache_RecordIsNeverSplitAcrossTheArenaEnd(t *testing.T) {
	rc := newReadCacheForTest(t)
	const first = 60000 // 17 of these leave a tail too short for the next record
	for i := 0; i < readCacheMinSegment/first; i++ {
		rc.put(0, int64(i)*first, record('a', first))
	}
	straddler := record('b', 60000)
	rc.put(0, 1<<30, straddler)

	if got := rc.get(0, 1<<30, 60000); !bytes.Equal(got, straddler) {
		t.Fatalf("record written at the arena's tail came back as %d bytes, want it whole", len(got))
	}
	if got := rc.get(0, 0, first); got != nil {
		t.Fatal("the record the straddler overwrote is still served")
	}
}

func TestReadCache_OversizeNilAndClosedStoreNothing(t *testing.T) {
	rc := newReadCacheForTest(t)
	rc.put(0, 0, record('a', 1<<16)) // one byte past the largest record length
	if got := rc.get(0, 0, 1); got != nil {
		t.Fatal("a record too long for a uint16 length was stored")
	}

	var none *readCache
	none.put(0, 0, record('a', 10))
	if none.get(0, 0, 10) != nil {
		t.Fatal("nil cache returned a record")
	}
	none.close()

	closed, err := newReadCache(4*readCacheMinSegment, 4)
	if err != nil {
		t.Fatalf("newReadCache: %v", err)
	}
	closed.put(0, 0, record('a', 10))
	closed.close()
	if closed.get(0, 0, 10) != nil {
		t.Fatal("closed cache returned a record")
	}
	if s := &closed.segments[0]; s.arena != nil || s.slots != nil {
		t.Fatal("closed cache still points into the unmapped memory")
	}
	closed.put(0, 0, record('a', 10)) // must not touch the unmapped arena
}

// The configured size is everything the cache holds: each shard's table and
// arena together fill its share of the mapping, and the table lives in the
// mapping, not on the Go heap.
func TestNewReadCache_SizeCoversTablesAndArenas(t *testing.T) {
	const shards = 4
	for _, segment := range []int64{readCacheMinSegment, 160 << 20} {
		rc, err := newReadCache(shards*segment, shards)
		if err != nil {
			t.Fatalf("newReadCache: %v", err)
		}
		if int64(len(rc.mem)) != shards*segment {
			t.Fatalf("mapped %d bytes, want %d", len(rc.mem), shards*segment)
		}
		memLo := uintptr(unsafe.Pointer(&rc.mem[0]))
		memHi := memLo + uintptr(len(rc.mem))
		for i := range rc.segments {
			s := &rc.segments[i]
			tableBytes := int64(len(s.slots)) * int64(unsafe.Sizeof(readCacheSlot{}))
			if used := tableBytes + int64(len(s.arena)); used > segment || used < segment-blockSize {
				t.Fatalf("segment %d: table %d + arena %d = %d bytes, want the %d-byte share (less block rounding)",
					i, tableBytes, len(s.arena), used, segment)
			}
			if tableBytes*20 > segment { // the table is overhead: keep it under 5%
				t.Fatalf("segment %d: table is %d of %d bytes", i, tableBytes, segment)
			}
			first := uintptr(unsafe.Pointer(&s.slots[0]))
			if first < memLo || first+uintptr(tableBytes) > memHi {
				t.Fatalf("segment %d: table is outside the mapping", i)
			}
			if arena := uintptr(unsafe.Pointer(&s.arena[0])); arena < first+uintptr(tableBytes) {
				t.Fatalf("segment %d: arena overlaps the table", i)
			}
		}
		rc.close()
	}
}

func TestNewReadCache_RejectsLessThanOneMiBPerShard(t *testing.T) {
	if _, err := newReadCache(4*readCacheMinSegment-1, 4); err != ErrReadCacheSizeTooSmall {
		t.Fatalf("err = %v, want ErrReadCacheSizeTooSmall", err)
	}
}

// Readers and writers on one shard at once: every record a reader gets is
// the one written for that offset. Run under -race.
func TestReadCache_ConcurrentPutAndGet(t *testing.T) {
	rc := newReadCacheForTest(t)
	const n, records = 512, 8192 // 4 MiB through a 1 MiB arena
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < records; i++ {
				rc.put(0, int64(i)*n, record(byte(i), n))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < records; i++ {
				if got := rc.get(0, int64(i)*n, n); got != nil && !bytes.Equal(got, record(byte(i), n)) {
					t.Errorf("record %d came back with another record's bytes", i)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Two records whose offsets hash to the same slot pair are both kept; a
// third evicts the oldest of them.
func TestReadCache_SlotPairKeepsTwoRecordsAndEvictsTheOlder(t *testing.T) {
	rc := newReadCacheForTest(t)
	pair := rc.slot(0) >> 1
	var offs []int64
	for off := int64(0); len(offs) < 3; off += 4096 {
		if rc.slot(off)>>1 == pair {
			offs = append(offs, off)
		}
	}
	for i, off := range offs[:2] {
		rc.put(0, off, record(byte('a'+i), 100))
	}
	rc.put(0, offs[0], record('a', 100)) // a repeat put takes no second slot
	for i, off := range offs[:2] {
		if got := rc.get(0, off, 100); !bytes.Equal(got, record(byte('a'+i), 100)) {
			t.Fatalf("record %d of the pair: get returned %d bytes, want 100", i, len(got))
		}
	}

	// offs[1] is now the older of the two: offs[0] was put again after it.
	rc.put(0, offs[2], record('c', 100))
	if got := rc.get(0, offs[1], 100); got != nil {
		t.Error("the older record of a full pair survived a third put")
	}
	for _, off := range []int64{offs[0], offs[2]} {
		if rc.get(0, off, 100) == nil {
			t.Errorf("offset %d: miss, want the newer records of the pair kept", off)
		}
	}
}

// Offsets a fixed stride apart, as fixed-length records are, spread over the
// table. A single multiply puts strides that are Fibonacci numbers (1597,
// 2584) on a handful of slots.
func TestReadCache_FixedStrideOffsetsSpreadAcrossSlots(t *testing.T) {
	rc := newReadCacheForTest(t)
	slots := len(rc.segments[0].slots)
	for _, stride := range []int64{1597, 2584, 4096} {
		seen := make(map[uint64]bool)
		for k := int64(0); k < int64(slots)/2; k++ {
			seen[rc.slot(k*stride)] = true
		}
		// Uniform hashing fills about 39% of the slots at this load.
		if len(seen) < slots*3/10 {
			t.Errorf("stride %d: %d offsets landed on %d of %d slots", stride, slots/2, len(seen), slots)
		}
	}
}
