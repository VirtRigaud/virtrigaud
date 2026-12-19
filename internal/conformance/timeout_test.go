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

package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestTimeRunningOut checks that a read failing because the deadline is too
// close (client-go's rate limiter refuses such a wait without wrapping
// context.DeadlineExceeded) is recognised, so it does not replace the last
// observation.
func TestTimeRunningOut(t *testing.T) {
	assert.False(t, timeRunningOut(context.Background(), time.Second), "no deadline")

	far, cancelFar := context.WithTimeout(context.Background(), time.Minute)
	defer cancelFar()
	assert.False(t, timeRunningOut(far, time.Second), "deadline well ahead")

	near, cancelNear := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelNear()
	assert.True(t, timeRunningOut(near, time.Second), "deadline closer than one interval")

	done, cancel := context.WithCancel(context.Background())
	cancel()
	assert.True(t, timeRunningOut(done, time.Second), "context done")
}

// TestInterruptedStepError: a step that failed because the run was
// interrupted says so, whatever call it was in; a step that failed for
// another reason, or ended by a timeout, keeps its error.
func TestInterruptedStepError(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	timedOut, cancelTimed := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelTimed()
	<-timedOut.Done()
	start := time.Now()

	wrapped := fmt.Errorf("create VirtualMachine ns/vm: %w", context.Canceled)
	got := interruptedStepError(canceled, "create-vm", start, wrapped)
	assert.ErrorIs(t, got, context.Canceled)
	assert.Contains(t, got.Error(), "interrupted after")
	assert.Contains(t, got.Error(), "in step create-vm")

	textOnly := errors.New("create VirtualMachine ns/vm: client rate limiter Wait returned an error: context canceled")
	assert.Contains(t, interruptedStepError(canceled, "create-vm", start, textOnly).Error(), "interrupted after")

	already := errors.New("interrupted after 3s waiting for Ready on VirtualMachine/vm; last seen: x")
	assert.Equal(t, already, interruptedStepError(canceled, "wait", start, already), "a wait already says it")

	other := errors.New("create VirtualMachine ns/vm: forbidden")
	assert.Equal(t, other, interruptedStepError(canceled, "create-vm", start, other), "not the interruption's error")
	assert.Equal(t, wrapped, interruptedStepError(timedOut, "create-vm", start, wrapped), "a timeout is not an interrupt")
	assert.Equal(t, wrapped, interruptedStepError(context.Background(), "create-vm", start, wrapped), "the run was not interrupted")
	assert.NoError(t, interruptedStepError(canceled, "create-vm", start, nil))
}
