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

package client

import (
	"context"
	"errors"
	"fmt"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// ErrNotSupported is returned for a helper that is older than the verb asked,
// or does not serve it. Nothing was checked: it says nothing about the host's files.
var ErrNotSupported = errors.New("the host helper does not support this request")

// RuntimeFile is the vmm helper's check of one file its workloads run from.
type RuntimeFile struct {
	// File names the file.
	File pb.RuntimeFile
	// State is what the check found.
	State pb.RuntimeFileState
	// Reason is why the file is refused (State REFUSED only).
	Reason pb.RuntimeFileReason
	// SHA256 is the file's digest (State OK only; nil otherwise). The
	// helper compared the launcher's with the digest it pins; it compared
	// no other.
	SHA256 []byte
}

// CheckRuntime asks the vmm role to check the launcher, Cloud Hypervisor, its
// firmware and qemu-img (CHECK_RUNTIME). It returns one entry per file, in
// the order of role.RuntimeFiles, and refuses any other answer with
// ErrProtocol. A helper that does not know the verb gives ErrNotSupported; a
// rate-limited or concurrent request a *StatusError with status BUSY.
func (c *Client) CheckRuntime(ctx context.Context) ([]RuntimeFile, error) {
	resp, err := c.call(ctx, role.VMM, &pb.Request{Verb: &pb.Request_CheckRuntime{CheckRuntime: &pb.CheckRuntime{}}})
	switch {
	case errors.Is(err, errRequestUndecoded),
		IsStatus(err, pb.Status_BAD_REQUEST, role.ReasonDecode),
		IsStatus(err, pb.Status_NOT_IMPLEMENTED, ""):
		// The request has no content, so a helper that cannot decode it
		// does not know its verb.
		return nil, fmt.Errorf("check runtime: %w: %w", ErrNotSupported, err)
	case err != nil:
		return nil, err
	}
	want, got := role.RuntimeFiles(), resp.GetRuntime().GetFiles()
	if len(got) != len(want) {
		return nil, fmt.Errorf("check runtime: %d files answered, want %d: %w", len(got), len(want), ErrProtocol)
	}
	out := make([]RuntimeFile, 0, len(got))
	for i, f := range got {
		if f.GetFile() != want[i] || !role.ValidRuntimeResult(f) {
			return nil, fmt.Errorf("check runtime: entry %d is not an answer about %s: %w", i, want[i], ErrProtocol)
		}
		out = append(out, RuntimeFile{File: f.GetFile(), State: f.GetState(), Reason: f.GetReason(), SHA256: f.GetSha256()})
	}
	return out, nil
}
