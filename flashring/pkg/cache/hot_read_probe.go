package cache

import (
	"strconv"
	"sync/atomic"

	"github.com/Meesho/BharatMLStack/flashring/pkg/metrics"
)

// hotReadProbeSizes are the cache capacities under test, in entries. At a
// 2 KiB mean entry they stand for roughly 0.25, 1, 4, 8 and 16 GiB of cached
// values. Powers of two: a slot is picked by masking. At most 8 sizes: lookup
// reports them as bits of a uint8.
var hotReadProbeSizes = [...]int{1 << 17, 1 << 19, 1 << 21, 1 << 22, 1 << 23}

// hotReadProbe estimates how many disk reads an in-memory cache of recently
// read entries would have served, without building one. Each size under test
// is a direct-mapped table of key hashes. Like the cache it models, it is
// looked up when a read is issued and filled when the read succeeds: a key
// whose disk read succeeds takes its slot, and a later disk read of that key
// is a hit if the slot still holds it at lookup. So a read that fails, a key
// repeated within one batch and a key whose earlier read is still in flight
// are not hits. The hit counts are a direct-mapped estimate, not a bound on
// what an LRU of the same size would serve: one slot per hash evicts a key
// sooner than an LRU when another key collides with it, and keeps it longer
// when none does. Puts are ignored, which models a cache that is refreshed
// on Put and survives rewrites. It holds 4 bytes per entry, about 61 MB in
// all.
type hotReadProbe struct {
	tables [len(hotReadProbeSizes)][]atomic.Uint32
	tags   [len(hotReadProbeSizes)][]string
}

func newHotReadProbe() *hotReadProbe {
	p := &hotReadProbe{}
	for i, n := range hotReadProbeSizes {
		p.tables[i] = make([]atomic.Uint32, n)
		p.tags[i] = metrics.BuildTag(metrics.NewTag(metrics.TAG_CACHE_ENTRIES, strconv.Itoa(n)))
	}
	return p
}

// slot returns the table-i slot for the key hashed to h, and the value that
// marks it as held: h itself, or 1 when h is 0, which marks an empty slot.
func (p *hotReadProbe) slot(i int, h uint32) (*atomic.Uint32, uint32) {
	if h == 0 {
		h = 1
	}
	return &p.tables[i][h&uint32(len(p.tables[i])-1)], h
}

// lookup reports which sizes hold the key hashed to h, as bit i for size i.
// It changes nothing. A nil probe holds nothing.
func (p *hotReadProbe) lookup(h uint32) (held uint8) {
	if p == nil {
		return 0
	}
	for i := range p.tables {
		if slot, v := p.slot(i, h); slot.Load() == v {
			held |= 1 << i
		}
	}
	return held
}

// admit records a successful disk read of the key hashed to h, given what
// lookup reported when the read was issued: it adds one to hits[i] for every
// size that held the key and stores the key in the rest. A nil probe does
// nothing.
func (p *hotReadProbe) admit(h uint32, held uint8, hits *[len(hotReadProbeSizes)]int64) {
	if p == nil {
		return
	}
	for i := range p.tables {
		if held&(1<<i) != 0 {
			hits[i]++
			continue
		}
		slot, v := p.slot(i, h)
		slot.Store(v)
	}
}

// emit sends one batch's totals. A nil probe does nothing.
func (p *hotReadProbe) emit(reads int64, hits *[len(hotReadProbeSizes)]int64) {
	if p == nil || reads == 0 {
		return
	}
	metrics.Count(metrics.KEY_HOT_READ_PROBE_READS, reads, []string{})
	for i, n := range hits {
		if n > 0 {
			metrics.Count(metrics.KEY_HOT_READ_PROBE_HITS, n, p.tags[i])
		}
	}
}
