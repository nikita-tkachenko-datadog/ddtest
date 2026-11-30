// Copyright 2017 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Copied from cmd/internal/edit in Go 1.27
// (https://github.com/golang/go/blob/go1.27.2/src/cmd/internal/edit/edit.go).

package linecov

import (
	"fmt"
	"sort"
)

// editBuffer is a queue of edits to apply to a given byte slice.
type editBuffer struct {
	old []byte
	q   edits
}

// An edit records a single text modification: change the bytes in [start,end) to new.
type edit struct {
	start int
	end   int
	new   string
}

// An edits is a list of edits that is sortable by start offset, breaking ties by end offset.
type edits []edit

func (x edits) Len() int      { return len(x) }
func (x edits) Swap(i, j int) { x[i], x[j] = x[j], x[i] }
func (x edits) Less(i, j int) bool {
	if x[i].start != x[j].start {
		return x[i].start < x[j].start
	}
	return x[i].end < x[j].end
}

func newEditBuffer(data []byte) *editBuffer {
	return &editBuffer{old: data}
}

func (b *editBuffer) Insert(pos int, new string) {
	if pos < 0 || pos > len(b.old) {
		panic("invalid edit position")
	}
	b.q = append(b.q, edit{pos, pos, new})
}

// Bytes returns a new byte slice containing the original data with the queued
// edits applied.
func (b *editBuffer) Bytes() []byte {
	// Breaking ties by ending position allows insertions at point x to be
	// applied before a replacement of the text at [x, y).
	sort.Stable(b.q)

	var new []byte
	offset := 0
	for i, e := range b.q {
		if e.start < offset {
			e0 := b.q[i-1]
			panic(fmt.Sprintf("overlapping edits: [%d,%d)->%q, [%d,%d)->%q", e0.start, e0.end, e0.new, e.start, e.end, e.new))
		}
		new = append(new, b.old[offset:e.start]...)
		offset = e.end
		new = append(new, e.new...)
	}
	new = append(new, b.old[offset:]...)
	return new
}

// debugf logs a debug message. The runner sets it when the build logs debug
// output.
var debugf = func(format string, args ...any) {}

// SetDebug sets the function that logs debug messages.
func SetDebug(f func(format string, args ...any)) {
	if f != nil {
		debugf = f
	}
}
