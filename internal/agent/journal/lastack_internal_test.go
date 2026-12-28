/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package journal

import (
	"encoding/binary"
	"testing"
)

// The heads kept in memory are bounded, contiguous, and end at the last
// acknowledged position.
func TestLastAckHeadsBounded(t *testing.T) {
	headOf := func(seq uint64) (h [32]byte) {
		binary.BigEndian.PutUint64(h[:], seq)
		return h
	}
	l := lastAck{valid: true, pos: Position{Seq: 7}, firstHead: 7}
	const last = 7 + 5*rememberedHeads
	for seq := uint64(8); seq <= last; seq++ {
		l.push(Position{Seq: seq, Head: headOf(seq)}, nil)
		if len(l.heads) >= 2*rememberedHeads || l.firstHead+uint64(len(l.heads))-1 != seq {
			t.Fatalf("at %d: %d heads from %d", seq, len(l.heads), l.firstHead)
		}
	}
	r := Remembered{Position: l.pos, heads: l.heads, firstHead: l.firstHead}
	for seq := uint64(last - rememberedHeads + 1); seq <= last; seq++ {
		if h, ok := r.HeadAt(seq); !ok || h != headOf(seq) {
			t.Fatalf("head at %d = %x (%v)", seq, h, ok)
		}
	}
	if _, ok := r.HeadAt(8); ok {
		t.Fatal("the first head is still kept")
	}
}
