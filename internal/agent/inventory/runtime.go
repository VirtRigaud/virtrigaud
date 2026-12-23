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

package inventory

import (
	"context"
	"crypto/sha256"
	"slices"
	"time"
)

// RuntimeFile names a file the host's workloads run from that the privileged
// host helper checks and hashes, because the agent cannot read it.
type RuntimeFile string

// The runtime files.
const (
	// RuntimeLauncher is the workload launcher.
	RuntimeLauncher RuntimeFile = "launcher"
	// RuntimeCloudHypervisor is the Cloud Hypervisor binary.
	RuntimeCloudHypervisor RuntimeFile = "cloud-hypervisor"
	// RuntimeFirmware is the firmware Cloud Hypervisor boots.
	RuntimeFirmware RuntimeFile = "firmware"
	// RuntimeQemuImg is the static qemu-img.
	RuntimeQemuImg RuntimeFile = "qemu-img"
)

// RuntimeState is what the helper found of a runtime file.
type RuntimeState int

const (
	// RuntimeUnknown: nothing is known about the file. It is neither good
	// nor absent.
	RuntimeUnknown RuntimeState = iota
	// RuntimeAbsent: the file does not exist.
	RuntimeAbsent
	// RuntimeRefused: the launcher would refuse the file, or the helper
	// refuses to start the launcher.
	RuntimeRefused
	// RuntimeOK: the file is installed as the launcher wants it. That does
	// not say it is the right build: only its digest can.
	RuntimeOK
)

// RuntimeResult is the helper's answer about one runtime file.
type RuntimeResult struct {
	// State is what the helper found.
	State RuntimeState
	// SHA256 is the file's digest (RuntimeOK only).
	SHA256 []byte
	// Transient marks a refusal, or an unknown file, that a restart of the
	// helper or the end of an installation settles: the helper is asked again.
	Transient bool
}

// RuntimeSource asks the privileged host helper about the runtime files.
type RuntimeSource interface {
	// CheckRuntime returns the helper's answer. A file the answer does not
	// name is unknown, and an error, whatever it is, makes every file
	// unknown. It returns by ctx's deadline.
	CheckRuntime(ctx context.Context) (map[RuntimeFile]RuntimeResult, error)
}

// Bounds of asking the helper in one collection.
const (
	// runtimeRetryWindow is how long after the first request the helper is
	// asked again while it gives no usable answer, so that its restart does
	// not make the host's components unhealthy.
	runtimeRetryWindow = 10 * time.Second
	// runtimeRetryPause separates two requests; the helper serves one a
	// second.
	runtimeRetryPause = 2 * time.Second
	// runtimeCallMax bounds the last request: the helper's own bound for
	// reading and hashing its files.
	runtimeCallMax = 15 * time.Second
)

// askRuntime asks the helper about the runtime files, again after a pause
// while it gives no answer or a transient refusal, until the retry window has
// passed. nil means that nothing is known. It runs in the background
// collection, so no answer to a request waits for it, and it takes at most the
// window and one call. The only error is ctx's.
func (e *env) askRuntime(ctx context.Context) (map[RuntimeFile]RuntimeResult, error) {
	asks := slices.ContainsFunc(e.catalog, func(c CatalogEntry) bool {
		return slices.ContainsFunc(c.Files, func(f CatalogFile) bool { return f.Runtime != "" })
	})
	if e.runtime == nil || !asks {
		return nil, nil
	}
	actx, cancel := context.WithTimeout(ctx, e.runtimeWindow+runtimeCallMax)
	defer cancel()
	began := time.Now()
	for {
		res, err := e.runtime.CheckRuntime(actx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			res = nil // whatever came with it is no answer
		} else if !anyTransient(res) {
			return res, nil
		}
		if time.Since(began)+e.runtimePause > e.runtimeWindow {
			return res, nil
		}
		t := time.NewTimer(e.runtimePause)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// anyTransient reports whether some result may be settled soon.
func anyTransient(res map[RuntimeFile]RuntimeResult) bool {
	for _, r := range res {
		if r.Transient {
			return true
		}
	}
	return false
}

// inspectRuntimeFile adds the helper's answer about f to s.
func (e *env) inspectRuntimeFile(s *fileSums, f CatalogFile, r RuntimeResult) {
	switch {
	case r.State == RuntimeAbsent:
		s.missing = s.missing || !f.Optional
	case r.State == RuntimeRefused:
		s.present, s.refused = true, true
	case r.State == RuntimeOK && len(r.SHA256) == sha256.Size:
		s.add(f.Name, slices.Clone(r.SHA256))
	default:
		s.unknown = true
		// Without the helper the agent can still see whether something is
		// there, and reports it when no manifest declares it. What it cannot
		// rule out is there.
		if _, _, err := e.fs.Lstat(f.Path); !isNotExist(err) {
			s.present = true
		}
	}
}
