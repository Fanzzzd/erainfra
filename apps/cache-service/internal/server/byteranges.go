package server

import (
	"slices"
	"sort"
)

// byteRange is the bytes from start up to, but not including, end.
type byteRange struct{ start, end int64 }

// byteRanges is a set of bytes: sorted, and no two ranges touch.
type byteRanges []byteRange

// add puts the bytes from start up to end in the set. Bytes that are already
// there, as when a client sends a chunk again, count once.
func (b *byteRanges) add(start, end int64) {
	if start >= end {
		return
	}
	ranges := *b
	first := sort.Search(len(ranges), func(n int) bool { return ranges[n].end >= start })
	last := first
	for ; last < len(ranges) && ranges[last].start <= end; last++ {
		start = min(start, ranges[last].start)
		end = max(end, ranges[last].end)
	}
	*b = slices.Replace(ranges, first, last, byteRange{start: start, end: end})
}

// end is where the last byte in the set ends, zero when the set is empty.
func (b byteRanges) end() int64 {
	if len(b) == 0 {
		return 0
	}
	return b[len(b)-1].end
}

// gap is the first range before end that is not in the set.
func (b byteRanges) gap() (byteRange, bool) {
	switch {
	case len(b) > 0 && b[0].start > 0:
		return byteRange{end: b[0].start}, true
	case len(b) > 1:
		return byteRange{start: b[0].end, end: b[1].start}, true
	}
	return byteRange{}, false
}
