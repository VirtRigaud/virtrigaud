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

package server

import (
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestPollNowRetriesInterrupted: an interrupted poll is made again, and its
// result or any other error is returned as it is.
func TestPollNowRetriesInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		err  error
	}{
		{name: "nothing ready"},
		{name: "ready", n: 1},
		{name: "another error", n: -1, err: unix.EINVAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			n, err := pollNow(func(_ []unix.PollFd, timeout int) (int, error) {
				if timeout != 0 {
					t.Fatalf("polled with timeout %d, want 0", timeout)
				}
				if calls++; calls <= 2 {
					return -1, unix.EINTR
				}
				return tc.n, tc.err
			}, nil)
			if n != tc.n || !errors.Is(err, tc.err) || calls != 3 {
				t.Fatalf("got %d, %v after %d calls; want %d, %v after 3", n, err, calls, tc.n, tc.err)
			}
		})
	}
}

// signalThreads sends SIGURG, the signal the Go runtime preempts its threads
// with, to every thread of the test until the test ends.
func signalThreads(t *testing.T) {
	t.Helper()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			tasks, _ := os.ReadDir("/proc/self/task")
			for _, e := range tasks {
				if tid, err := strconv.Atoi(e.Name()); err == nil {
					_ = unix.Tgkill(os.Getpid(), tid, unix.SIGURG)
				}
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped })
}

// TestWaitReadableOutlivesSignals: signals do not end the wait for a
// process that still runs: an adopted VMM would be forgotten while it runs.
func TestWaitReadableOutlivesSignals(t *testing.T) {
	signalThreads(t)
	early := 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		f, err := eventPidfd(0)
		if err != nil {
			t.Fatal(err)
		}
		var closing atomic.Bool
		ended := make(chan bool, 1)
		go func() {
			waitReadable(f)
			ended <- !closing.Load()
		}()
		time.Sleep(50 * time.Microsecond)
		closing.Store(true)
		_ = f.Close()
		if <-ended {
			early++
		}
	}
	if early != 0 {
		t.Fatalf("the wait ended %d times with nothing to read", early)
	}
}

// TestPeerGoneOutlivesSignals: signals do not make a connected requester
// look gone, and one that hung up still does.
func TestPeerGoneOutlivesSignals(t *testing.T) {
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn, peer := os.NewFile(uintptr(p[0]), "conn"), os.NewFile(uintptr(p[1]), "peer")
	defer func() { _ = conn.Close() }()
	defer func() { _ = peer.Close() }()
	signalThreads(t)
	gone := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		if peerGone(conn) {
			gone++
		}
	}
	if gone != 0 {
		t.Fatalf("a connected requester was reported gone %d times", gone)
	}
	_ = peer.Close()
	if !peerGone(conn) {
		t.Fatal("a requester that hung up is not reported gone")
	}
}
