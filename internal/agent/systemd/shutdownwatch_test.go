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

package systemd_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
)

// scriptedManager answers with the state set by the test and counts reads.
type scriptedManager struct {
	state atomic.Value // string
	err   atomic.Bool
	reads atomic.Int32
}

func (m *scriptedManager) SystemState(context.Context) (string, error) {
	m.reads.Add(1)
	if m.err.Load() {
		return "", errors.New("bus unreachable")
	}
	st, _ := m.state.Load().(string)
	return st, nil
}

func (m *scriptedManager) Jobs(context.Context) ([]systemd.Job, error) { return nil, nil }

// TestShutdownWatch pins the agent's second line of defence: a reading is
// cached for its ttl, a host that began to shut down stays so without another
// read, and a state that cannot be read never counts as a shutdown.
func TestShutdownWatch(t *testing.T) {
	ctx := context.Background()

	t.Run("cached within ttl, latched once down", func(t *testing.T) {
		m := &scriptedManager{}
		m.state.Store("running")
		w := systemd.NewShutdownWatch(m, time.Hour)
		assert.False(t, w.ShuttingDown(ctx))
		m.state.Store("stopping")
		assert.False(t, w.ShuttingDown(ctx), "the cached reading answers within the ttl")
		assert.EqualValues(t, 1, m.reads.Load())

		w = systemd.NewShutdownWatch(m, 0)
		assert.True(t, w.ShuttingDown(ctx))
		m.state.Store("running")
		reads := m.reads.Load()
		assert.True(t, w.ShuttingDown(ctx), "a host that began to shut down does not come back")
		assert.Equal(t, reads, m.reads.Load(), "and is not read again")
	})

	t.Run("unreadable state is not a shutdown", func(t *testing.T) {
		m := &scriptedManager{}
		m.state.Store("stopping")
		m.err.Store(true)
		w := systemd.NewShutdownWatch(m, 0)
		assert.False(t, w.ShuttingDown(ctx))
		m.err.Store(false)
		assert.True(t, w.ShuttingDown(ctx), "read again after the ttl, and found down")
	})
}

// TestShutdownWatchLogsAnUnreadableState: a failed reading is reported, but
// at most once a minute, never once per operation.
func TestShutdownWatchLogsAnUnreadableState(t *testing.T) {
	m := &scriptedManager{}
	m.state.Store("running")
	m.err.Store(true)
	w := systemd.NewShutdownWatch(m, 0)
	var logged atomic.Int32
	w.OnReadError(func(error) { logged.Add(1) })
	for i := 0; i < 5; i++ {
		assert.False(t, w.ShuttingDown(context.Background()))
	}
	assert.EqualValues(t, 1, logged.Load())
}
