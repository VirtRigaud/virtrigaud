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

package journaltest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// childEnv names the test a child process of InChild runs.
const childEnv = "VIRTRIGAUD_TEST_CHILD"

// The limits of a child process.
const (
	// childAddressSpace is what a child may map beyond what it has at its
	// start: a hard limit of the kernel, whatever loops.
	childAddressSpace = 2 << 30
	// childHeap is the heap at which its collector works harder.
	childHeap = 512 << 20
	// childStack ends an endless recursion.
	childStack = 64 << 20
)

// InChild runs the calling top-level test in a child process with a memory
// limit and a time limit, for a test that a regression could turn into an
// endless loop: neither a context nor recover ends one inside the process. In
// the child it sets the limits and returns true: the test does its work. In the
// parent it runs the child, fails the test when the child fails, and returns
// false: the test returns.
func InChild(t *testing.T, limit time.Duration) bool {
	t.Helper()
	if os.Getenv(childEnv) == t.Name() {
		debug.SetMemoryLimit(childHeap)
		debug.SetMaxStack(childStack)
		if err := LimitAddressSpace(childAddressSpace, 0); err != nil {
			t.Fatalf("limit the child's memory: %v", err)
		}
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1") // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput() // the context kills the child itself, by its process id
	switch {
	case ctx.Err() != nil:
		t.Errorf("the child was killed after %v: it hangs", limit)
	case err != nil:
		t.Errorf("the child failed: %v", err)
	case !strings.Contains(string(out), "--- PASS: "+t.Name()):
		t.Error("the child did not run the test")
	}
	if t.Failed() {
		const most = 6 << 10
		t.Logf("%s", out[:min(len(out), most)])
	}
	return false
}

// LimitAddressSpace limits this process to the address space it has plus
// more, up to hard (0: the same limit). (The race detector maps far more at its start than any fixed limit.)
func LimitAddressSpace(more, hard uint64) error {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return err
	}
	var pages uint64
	if _, err := fmt.Sscan(string(b), &pages); err != nil || pages == 0 {
		return errors.Join(errors.New("no address space size"), err)
	}
	l := pages*uint64(os.Getpagesize()) + more // #nosec G115 -- a page size is positive
	if hard == 0 {
		hard = l
	}
	return unix.Setrlimit(unix.RLIMIT_AS, &unix.Rlimit{Cur: min(l, hard), Max: hard})
}
