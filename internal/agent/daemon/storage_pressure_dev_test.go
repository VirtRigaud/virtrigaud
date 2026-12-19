//go:build virtrigaud_dev && linux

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

package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A refusal for space wakes the loop at once, a pool is handed out at most
// once per period, a request made within the period stays pending (and says
// how long to wait), and the largest need of the refusals is kept.
func TestSpacePressureRateLimit(t *testing.T) {
	p := newSpacePressure(time.Minute)
	now := time.Unix(1_800_000_000, 0)
	require.Empty(t, p.due(now), "nothing asked for")
	require.Zero(t, p.deferred(now))

	p.note("default", 10)
	p.note("default", 30)
	p.note("default", 20)
	select {
	case <-p.wake:
	default:
		t.Fatal("a refusal for space must wake the maintenance loop")
	}
	require.Equal(t, []spaceRequest{{pool: "default", need: 30}}, p.due(now), "the largest need is kept")
	require.Empty(t, p.due(now), "handed out once")

	// Asked for again within the period: kept, not handed out.
	p.note("default", 5)
	p.note("spare", 7)
	assert.Equal(t, []spaceRequest{{pool: "spare", need: 7}}, p.due(now.Add(10*time.Second)), "another pool has its own period")
	assert.Empty(t, p.due(now.Add(59*time.Second)))
	assert.Equal(t, time.Second, p.deferred(now.Add(59*time.Second)))
	assert.Equal(t, []spaceRequest{{pool: "default", need: 5}}, p.due(now.Add(time.Minute)))
	assert.Zero(t, p.deferred(now.Add(time.Minute)))

	// A flood of refusals never blocks.
	for i := 0; i < 1000; i++ {
		p.note("default", uint64(i))
	}
}

type fakeEvicter struct {
	evicted []spaceRequest
	trash   []string
	err     error
}

func (f *fakeEvicter) EvictForSpace(_ context.Context, pool string, need uint64) (int, error) {
	f.evicted = append(f.evicted, spaceRequest{pool: pool, need: need})
	return 1, f.err
}

func (f *fakeEvicter) CollectTrash(_ context.Context, pool string) (int, error) {
	f.trash = append(f.trash, pool)
	return 0, nil
}

// A pass evicts and collects the trash of each pool asked for, and an error
// of one pool does not stop the others; a context that has ended stops it.
func TestEvictForSpacePass(t *testing.T) {
	f := &fakeEvicter{err: errors.New("fake")}
	evictForSpace(context.Background(), f, []spaceRequest{{"a", 1}, {"b", 2}}, logr.Discard())
	assert.Equal(t, []spaceRequest{{"a", 1}, {"b", 2}}, f.evicted)
	assert.Equal(t, []string{"a", "b"}, f.trash)

	f = &fakeEvicter{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	evictForSpace(ctx, f, []spaceRequest{{"a", 1}}, logr.Discard())
	assert.Empty(t, f.evicted, "an ended context runs nothing")
}
