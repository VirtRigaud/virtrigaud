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

package journal_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// TestAppendBuckets_FillPagesAndKeepRecords: a bucket of
// Options.AppendBuckets written in key order ends with its pages nearly full
// (a bucket written the same way without the option ends at about half), and
// so does the chain; the records, the chain and a reopen are the same as
// without it.
func TestAppendBuckets_FillPagesAndKeepRecords(t *testing.T) {
	const seqBucket, n = "seq", 3000
	e := newEnv(t)
	e.opts.Buckets = []string{testBucket, seqBucket}
	e.opts.AppendBuckets = []string{seqBucket}
	s := e.ready()
	ctx := context.Background()
	val := bytes.Repeat([]byte{7}, 120)
	for i := 0; i < n; i++ {
		k := binary.BigEndian.AppendUint64(nil, uint64(i))
		if _, err := s.Update(ctx, func(tx *journal.Tx) error {
			if err := tx.Put(seqBucket, k, val); err != nil {
				return err
			}
			return tx.Put(testBucket, k, val)
		}); err != nil {
			t.Fatal(err)
		}
	}
	st := s.BucketStats()
	fill := func(name string) float64 {
		return float64(st[name].InUse) / float64(st[name].Allocated)
	}
	if f := fill(seqBucket); f < 0.9 {
		t.Errorf("append bucket pages %.0f%% full, want at least 90%%", 100*f)
	}
	if f := fill(testBucket); f > 0.7 {
		t.Errorf("a bucket without the option is %.0f%% full: the test no longer shows the default split", 100*f)
	}
	if f := fill("journal.chain"); f < 0.9 {
		t.Errorf("chain pages %.0f%% full, want at least 90%%", 100*f)
	}
	if err := s.Scrub(ctx); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = e.ready()
	if err := s.View(ctx, func(tx *journal.Tx) error {
		for _, b := range []string{seqBucket, testBucket} {
			got := 0
			if err := tx.ForEach(b, nil, func(k, v []byte) error {
				if binary.BigEndian.Uint64(k) != uint64(got) || !bytes.Equal(v, val) {
					t.Fatalf("%s: record %d differs", b, got)
				}
				got++
				return nil
			}); err != nil {
				return err
			}
			if got != n {
				t.Fatalf("%s: %d records after reopen, want %d", b, got, n)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Scrub(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestAppendBuckets_MustBeClientBuckets: an append bucket that is not one of
// Options.Buckets is refused at open.
func TestAppendBuckets_MustBeClientBuckets(t *testing.T) {
	e := newEnv(t)
	e.opts.AppendBuckets = []string{"other"}
	o := e.opts
	o.Dir, o.FS = e.dir, e.mem
	if _, err := journal.Open(context.Background(), o); err == nil || !strings.Contains(err.Error(), "not a client bucket") {
		t.Fatalf("open with a foreign append bucket: %v", err)
	}
}
