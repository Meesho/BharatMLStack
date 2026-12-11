package cache

import (
	"fmt"
	"math"
	"math/bits"
	"sync"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

// readCacheMinSegment is the least memory one shard's share of the read
// cache may have: room for sixteen of the largest records (64 KiB).
const readCacheMinSegment = 1 << 20

// readCache keeps records MGet has just read from disk in memory, so that a
// read of the same record a moment later skips the disk.
//
// A record is keyed by its shard and its offset in the shard's log. The log
// is append-only and a memtable id is never reused, so the bytes at an offset
// never change: a cached record cannot go stale. Whether a key still lives at
// that offset is the index's answer, as it is for a disk read: a Put moves
// the key to a new offset, a Delete or an expiry removes it, and MGet only
// asks the cache for the offset the index has just returned.
//
// Each shard has a segment: a two-way table from offset to the record's
// place in the arena, and the arena itself, a byte ring whose oldest records
// are overwritten first. Tables and arenas are cut from one mapping outside
// the Go heap, so the configured size is the cache's whole footprint and none
// of it counts towards GOMEMLIMIT or the garbage collector's pacing.
type readCache struct {
	mem      []byte // the mapping every table and arena is cut from
	shift    uint   // 64 - log2(slots per segment)
	segments []readCacheSegment
}

type readCacheSegment struct {
	mu    sync.RWMutex
	arena []byte          // nil once closed
	slots []readCacheSlot // a view of mapped memory, not of the Go heap; nil once closed
	head  uint64          // bytes ever written, never reset; the write index is head % len(arena)
}

type readCacheSlot struct {
	fileOffset int64
	pos        uint64 // value of head when the record was written
	length     uint16 // 0 marks an empty slot
}

// newReadCache maps size bytes, split evenly between shards. Each shard's
// share holds its table first, then its arena.
func newReadCache(size int64, shards int) (*readCache, error) {
	segment := (size / int64(shards)) &^ (blockSize - 1)
	if segment < readCacheMinSegment {
		return nil, ErrReadCacheSizeTooSmall
	}
	// One slot per 1 to 2 KiB of segment: at a 2 KiB mean record that is one
	// to two slots per record. A record may sit in either slot of a pair and
	// a put evicts the older of the two, so a record is usually evicted by
	// the arena wrapping, not by another record taking its slot. The table
	// takes about 2% of the segment, rounded up to whole blocks so the arena
	// stays aligned.
	slotBits := bits.Len64(uint64(segment)/1024) - 1
	table := (int64(unsafe.Sizeof(readCacheSlot{}))<<slotBits + blockSize - 1) &^ (blockSize - 1)
	mem, err := unix.Mmap(-1, 0, int(segment)*shards, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("map %d bytes for the read cache: %w", segment*int64(shards), err)
	}
	rc := &readCache{mem: mem, shift: uint(64 - slotBits), segments: make([]readCacheSegment, shards)}
	for i := range rc.segments {
		lo, hi := int64(i)*segment, int64(i+1)*segment
		// The mapping is page-aligned and zero-filled: lo is a valid address
		// for a slot, and every slot starts out empty.
		rc.segments[i].slots = unsafe.Slice((*readCacheSlot)(unsafe.Pointer(&mem[lo])), 1<<slotBits)
		rc.segments[i].arena = mem[lo+table : hi : hi]
	}
	return rc, nil
}

// slot returns one slot of the pair a record at fileOffset may sit in; the
// other is slot ^ 1.
func (rc *readCache) slot(fileOffset int64) uint64 {
	h := uint64(fileOffset) * 0x9E3779B97F4A7C15
	h ^= h >> 32 // one multiply alone maps offsets a Fibonacci number apart to one slot
	return (h * 0x9E3779B97F4A7C15) >> rc.shift
}

// get returns a copy of the length-byte record at fileOffset in shard's log,
// or nil if the cache does not hold it. A nil cache holds nothing.
func (rc *readCache) get(shard uint32, fileOffset int64, length uint16) []byte {
	if rc == nil || length == 0 {
		return nil
	}
	s := &rc.segments[shard]
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.arena == nil {
		return nil
	}
	at := rc.slot(fileOffset)
	size := uint64(len(s.arena))
	for _, slot := range [2]readCacheSlot{s.slots[at], s.slots[at^1]} {
		// The record is intact until the writer has gone a full lap past it.
		if slot.length != length || slot.fileOffset != fileOffset || s.head-slot.pos > size {
			continue
		}
		i := slot.pos % size
		out := make([]byte, length)
		copy(out, s.arena[i:i+uint64(length)])
		return out
	}
	return nil
}

// put stores record, the bytes at fileOffset in shard's log, overwriting the
// oldest records in the shard's arena. A nil or closed cache stores nothing.
func (rc *readCache) put(shard uint32, fileOffset int64, record []byte) {
	if rc == nil {
		return
	}
	s := &rc.segments[shard]
	n := uint64(len(record))
	s.mu.Lock()
	defer s.mu.Unlock()
	size := uint64(len(s.arena))
	if n == 0 || n > size || n > math.MaxUint16 {
		return
	}
	i := s.head % size
	if i+n > size { // a record is stored in one piece: skip the arena's tail
		s.head += size - i
		i = 0
	}
	copy(s.arena[i:], record)
	// Take the slot already holding this offset, else an empty one, else the
	// one whose record is older: the ring overwrites that record first.
	at := rc.slot(fileOffset)
	victim, other := &s.slots[at], &s.slots[at^1]
	holds := func(sl *readCacheSlot) bool { return sl.length != 0 && sl.fileOffset == fileOffset }
	if !holds(victim) && (holds(other) || other.length == 0 || (victim.length != 0 && other.pos < victim.pos)) {
		victim = other
	}
	*victim = readCacheSlot{fileOffset: fileOffset, pos: s.head, length: uint16(n)}
	s.head += n
}

// close unmaps the tables and arenas. Later gets miss and later puts are
// dropped.
func (rc *readCache) close() {
	if rc == nil {
		return
	}
	for i := range rc.segments {
		s := &rc.segments[i]
		s.mu.Lock()
		s.arena = nil
		s.slots = nil
		s.mu.Unlock()
	}
	if err := unix.Munmap(rc.mem); err != nil {
		log.Warn().Err(err).Msg("unmap read cache")
	}
}
