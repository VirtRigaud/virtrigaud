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

package systemd

import (
	"context"
	"sync"
	"time"
)

// shutdownReadTimeout bounds one reading of systemd's state.
const shutdownReadTimeout = 3 * time.Second

// ShutdownWatch tells the agent whether the host is shutting down, so that it
// takes on no new operation then. The unit ordering stops the agent before
// the VMs are stopped; this is the second line, for an agent that systemd has
// not stopped yet. A reading is cached for ttl, and a host that has begun to
// shut down is not read again (it does not come back). A state that cannot be
// read counts as "not shutting down": the guard must never refuse operations
// on a host whose systemd cannot be asked, and the shutdown unit's own check,
// which fails closed, is what stops VMs.
type ShutdownWatch struct {
	m   Manager
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	at      time.Time
	checked bool
	down    bool
}

// NewShutdownWatch returns a ShutdownWatch that reads m at most once per ttl.
func NewShutdownWatch(m Manager, ttl time.Duration) *ShutdownWatch {
	return &ShutdownWatch{m: m, ttl: ttl, now: time.Now}
}

// ShuttingDown reports whether the host is shutting down, as last read
// (see ShutdownWatch).
func (w *ShutdownWatch) ShuttingDown(ctx context.Context) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return true
	}
	if now := w.now(); w.checked && now.Sub(w.at) < w.ttl {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, shutdownReadTimeout)
	defer cancel()
	down, err := ShutdownInProgress(rctx, w.m)
	w.at, w.checked = w.now(), true
	if err != nil {
		return false
	}
	w.down = down
	return down
}
