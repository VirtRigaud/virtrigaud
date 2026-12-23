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
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// goodRuntime is a well-formed CHECK_RUNTIME answer.
func goodRuntime() *pb.RuntimeReport {
	r := &pb.RuntimeReport{}
	for _, f := range role.RuntimeFiles() {
		r.Files = append(r.Files, &pb.RuntimeFileResult{File: f, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_OK, Sha256: make([]byte, 32)})
	}
	return r
}

// TestClientCheckRuntime: the verb goes to the vmm role; only a complete,
// ordered and consistent report is accepted; a helper that does not know the
// verb gives ErrNotSupported, and any other refusal does not.
func TestClientCheckRuntime(t *testing.T) {
	uid0, label := rootServer("")
	check := func(t *testing.T, answer func(req *pb.Request) *pb.Response) ([]RuntimeFile, error) {
		t.Helper()
		f := startFake(t, func(r role.Role, req *pb.Request) *pb.Response {
			if r != role.VMM || req.GetCheckRuntime() == nil {
				t.Errorf("role %s got %v", r, req)
			}
			return answer(req)
		})
		return New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label}).CheckRuntime(context.Background())
	}
	report := func(mod func(*pb.RuntimeReport)) func(*pb.Request) *pb.Response {
		return func(req *pb.Request) *pb.Response {
			r := goodRuntime()
			mod(r)
			return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK, Result: &pb.Response_Runtime{Runtime: r}}
		}
	}
	got, err := check(t, report(func(*pb.RuntimeReport) {}))
	if err != nil || len(got) != len(role.RuntimeFiles()) {
		t.Fatalf("CheckRuntime = %v, %v", got, err)
	}
	for name, mod := range map[string]func(*pb.RuntimeReport){
		"missing file": func(r *pb.RuntimeReport) { r.Files = r.Files[:3] },
		"extra file":   func(r *pb.RuntimeReport) { r.Files = append(r.Files, r.Files[0]) },
		"other order":  func(r *pb.RuntimeReport) { r.Files[0], r.Files[1] = r.Files[1], r.Files[0] },
		"no state":     func(r *pb.RuntimeReport) { r.Files[2].State = pb.RuntimeFileState_RUNTIME_FILE_STATE_UNSPECIFIED },
		"short digest": func(r *pb.RuntimeReport) { r.Files[2].Sha256 = make([]byte, 16) },
		"refused with a digest": func(r *pb.RuntimeReport) {
			r.Files[3].State, r.Files[3].Reason = pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, pb.RuntimeFileReason_RUNTIME_FILE_REASON_MODE
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := check(t, report(mod)); !errors.Is(err, ErrProtocol) || got != nil {
				t.Errorf("CheckRuntime = %v, %v", got, err)
			}
		})
	}
	if _, err := check(t, func(req *pb.Request) *pb.Response {
		return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK}
	}); !errors.Is(err, ErrProtocol) {
		t.Errorf("no report: %v", err)
	}

	for name, tc := range map[string]struct {
		resp        *pb.Response
		noID        bool
		unsupported bool
	}{
		// A helper older than the verb cannot decode the request, so its
		// answer names no request id.
		"older helper":     {resp: &pb.Response{Status: pb.Status_BAD_REQUEST, Reason: role.ReasonDecode}, noID: true, unsupported: true},
		"verb not served":  {resp: &pb.Response{Status: pb.Status_NOT_IMPLEMENTED, Reason: role.ReasonNotImplemented}, unsupported: true},
		"rate limited":     {resp: &pb.Response{Status: pb.Status_BUSY, Reason: role.ReasonRateLimited}},
		"check running":    {resp: &pb.Response{Status: pb.Status_BUSY, Reason: role.ReasonCheckRunning}},
		"timeout":          {resp: &pb.Response{Status: pb.Status_TIMEOUT, Reason: role.ReasonDeadline}},
		"peer refused":     {resp: &pb.Response{Status: pb.Status_PEER_REFUSED, Reason: role.ReasonUnit}},
		"other request id": {resp: &pb.Response{RequestId: make([]byte, 16), Status: pb.Status_BAD_REQUEST, Reason: role.ReasonDecode}, noID: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := check(t, func(req *pb.Request) *pb.Response {
				id := tc.resp.GetRequestId()
				if !tc.noID {
					id = req.GetRequestId()
				}
				return &pb.Response{RequestId: id, Status: tc.resp.GetStatus(), Reason: tc.resp.GetReason()}
			})
			if err == nil || errors.Is(err, ErrNotSupported) != tc.unsupported {
				t.Errorf("%v, unsupported want %v", err, tc.unsupported)
			}
			if !tc.unsupported && !tc.noID && !IsStatus(err, tc.resp.GetStatus(), tc.resp.GetReason()) {
				t.Errorf("%v is not the helper's status", err)
			}
		})
	}

	// Every other verb still takes an answer without a request id for a
	// malformed one.
	f := startFake(t, func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_BAD_REQUEST, Reason: role.ReasonDecode}
	})
	if _, err := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label}).ScanVMM(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Errorf("SCAN_VMM: %v", err)
	}
}
