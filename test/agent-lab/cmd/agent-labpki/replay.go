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

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantcapture"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/capread"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// replayUsage is the usage of the replay subcommands.
const replayUsage = "usage: agent-labpki replay mint|send [flags]"

// replay is the grant replay tool: it captures an operation's signed
// envelope and delivers the same bytes again, later, so that a lab can see
// what the agent answers to an old grant:
//
//	agent-labpki replay mint -dir DIR -out FILE -kind create|delete|power-off [-vm NAME] [-op HEX] [-binding HEX]
//	agent-labpki replay send -dir DIR -addr HOST:PORT -in FILE [-wait 30s]
//
// mint writes a capture of a freshly minted envelope (request bytes and a
// grant signed under the lab anchor, exactly as burst mints them) without
// sending it. A development manager's --dev-grant-capture-dir writes the same
// files for the operations it sends, which is how a grant minted before a host
// fence is captured; send takes either.
//
// send delivers the captured envelope unchanged, with the RPC it was sent
// with, as the lab Provider, and prints one JSON line: the answer or the
// refusal's gRPC code, reason and message, and, when the host accepted it (a
// first delivery, or a re-delivery it knows), the task and its final outcome.
// Exit status is 0 whatever the host answered; only a failure of the tool
// itself exits non-zero.
func replay(args []string) error {
	if len(args) == 0 {
		return errors.New(replayUsage)
	}
	switch args[0] {
	case "mint":
		return replayMint(args[1:])
	case "send":
		return replaySend(args[1:])
	default:
		return fmt.Errorf("unknown replay command %q; %s", args[0], replayUsage)
	}
}

// replayKinds are the kinds mint can build.
var replayKinds = map[string]providerv1.OperationKind{
	"create":    providerv1.OperationKind_OPERATION_KIND_CREATE,
	"delete":    providerv1.OperationKind_OPERATION_KIND_DELETE,
	"power-off": providerv1.OperationKind_OPERATION_KIND_POWER_OFF,
}

// replayMint writes the capture of one freshly minted envelope.
func replayMint(args []string) error {
	fs := flag.NewFlagSet("replay mint", flag.ContinueOnError)
	dir := fs.String("dir", "", "the directory gen wrote")
	out := fs.String("out", "", "the capture file to write (must not exist)")
	kindName := fs.String("kind", "create", "create, delete or power-off")
	vm := fs.String("vm", "replay-vm", "the VM uid")
	opHex := fs.String("op", "", "the operation id, 16 bytes in hex (default: random)")
	bindingHex := fs.String("binding", "", "the binding id, 16 bytes in hex (default: random)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	kind, ok := replayKinds[*kindName]
	if !ok || *out == "" || *dir == "" {
		return errors.New("replay mint: -dir, -out and a -kind of create, delete or power-off are required")
	}
	opID, err := idOrRandom(*opHex)
	if err != nil {
		return fmt.Errorf("replay mint: -op: %w", err)
	}
	binding, err := idOrRandom(*bindingHex)
	if err != nil {
		return fmt.Errorf("replay mint: -binding: %w", err)
	}
	rec, err := labpki.LoadRecord(*dir)
	if err != nil {
		return err
	}
	grants, err := loadGrantSigner(*dir, rec.InstallID)
	if err != nil {
		return err
	}
	row, ok := grantverify.RowFor(kind)
	if !ok {
		return fmt.Errorf("replay mint: no request type for %s", kind)
	}
	owner := &providerv1.ObjectIdentity{Uid: *vm, Namespace: "ns", Name: "vm"}
	var req proto.Message
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE:
		req = &providerv1.CreateRequest{Name: "vm", TargetHostId: rec.Host, Owner: owner}
	case providerv1.OperationKind_OPERATION_KIND_DELETE:
		req = &providerv1.DeleteRequest{Id: *vm, TargetHostId: rec.Host, Owner: owner}
	default:
		req = &providerv1.PowerRequest{Id: *vm, Op: row.FixedPowerOp, TargetHostId: rec.Host, Owner: owner}
	}
	reqBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return fmt.Errorf("replay mint: marshal request: %w", err)
	}
	epoch := operation.Epoch{Counter: 1, Holder: randomID()}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g, err := operation.MintOperationGrant(ctx, grants, operation.MintRequest{
		Identity: operation.Identity{ProviderUID: rec.ProviderUID, HostID: rec.Host, EnrolmentID: rec.EnrolmentID,
			Epoch: epoch, VMUID: *vm, BindingID: binding, OpID: opID, Kind: kind, Attempt: 1, MintEpoch: epoch},
		DigestSalt: append(randomID(), randomID()...), Request: reqBytes, IssuedAt: time.Now(), GrantVersion: operation.LedgerGrantVersion,
	})
	if err != nil {
		return fmt.Errorf("replay mint: mint grant: %w", err)
	}
	c, err := grantcapture.NewRecord(row.FullMethod, &providerv1.OperationEnvelope{Request: reqBytes, Grant: g}, time.Now())
	if err != nil {
		return err
	}
	data, err := c.Encode()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Clean(*out), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("replay mint: create %s: %w", *out, err)
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(fmt.Errorf("replay mint: write %s: %w", *out, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("replay mint: close %s: %w", *out, err)
	}
	fmt.Println(hex.EncodeToString(opID))
	return nil
}

// idOrRandom decodes a 16-byte hex identifier, or draws one when s is empty.
func idOrRandom(s string) ([]byte, error) {
	if s == "" {
		return randomID(), nil
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return nil, fmt.Errorf("%q is not 16 bytes of hex", s)
	}
	return b, nil
}

// replayResult is send's output line.
type replayResult struct {
	// Method is the RPC the capture was delivered with.
	Method string `json:"method"`
	// Accepted reports whether the host answered without an error: the
	// operation was accepted or is known.
	Accepted bool `json:"accepted"`
	// Code is the gRPC status code of a refusal.
	Code string `json:"code,omitempty"`
	// Reason is the refusal's ErrorInfo reason, for example STALE_EPOCH.
	Reason string `json:"reason,omitempty"`
	// Message is the refusal's message.
	Message string `json:"message,omitempty"`
	// Task is the accepted operation's task.
	Task string `json:"task,omitempty"`
	// Outcome is the task's outcome once it ended, or RUNNING after -wait.
	Outcome string `json:"outcome,omitempty"`
	// OutcomeReason is the task's outcome reason.
	OutcomeReason string `json:"outcomeReason,omitempty"`
}

// replaySend delivers a capture again and prints the answer.
func replaySend(args []string) error {
	fs := flag.NewFlagSet("replay send", flag.ContinueOnError)
	dir := fs.String("dir", "", "the directory gen wrote (the Provider identity)")
	addr := fs.String("addr", "127.0.0.1:9460", "the agent's address")
	in := fs.String("in", "", "the capture file")
	wait := fs.Duration("wait", 30*time.Second, "how long to wait for an accepted operation's task to end")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *in == "" {
		return errors.New("replay send: -dir and -in are required")
	}
	rec, err := grantcapture.Read(*in)
	if err != nil {
		return err
	}
	env, err := capread.Decode(rec)
	if err != nil {
		return err
	}
	cc, err := dial(*dir, *addr)
	if err != nil {
		return err
	}
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), *wait+30*time.Second)
	defer cancel()
	res, err := deliver(ctx, cc, rec.FullMethod, env, *wait)
	if err != nil {
		return err
	}
	line, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("encode the result: %w", err)
	}
	fmt.Println(string(line))
	return nil
}

// deliver sends env with method and, when the host accepts it, follows its
// task for up to wait.
func deliver(ctx context.Context, cc *grpc.ClientConn, method string, env *providerv1.OperationEnvelope,
	wait time.Duration) (replayResult, error) {
	cl := providerv1.NewProviderClient(cc)
	res := replayResult{Method: method}
	var task *providerv1.TaskRef
	var err error
	switch method {
	case providerv1.Provider_Create_FullMethodName:
		var r *providerv1.CreateResponse
		r, err = cl.Create(ctx, &providerv1.CreateRequest{OperationEnvelope: env})
		task = r.GetTask()
	case providerv1.Provider_Delete_FullMethodName:
		var r *providerv1.TaskResponse
		r, err = cl.Delete(ctx, &providerv1.DeleteRequest{OperationEnvelope: env})
		task = r.GetTask()
	case providerv1.Provider_Power_FullMethodName:
		var r *providerv1.TaskResponse
		r, err = cl.Power(ctx, &providerv1.PowerRequest{OperationEnvelope: env})
		task = r.GetTask()
	case providerv1.Provider_Reconfigure_FullMethodName:
		var r *providerv1.TaskResponse
		r, err = cl.Reconfigure(ctx, &providerv1.ReconfigureRequest{OperationEnvelope: env})
		task = r.GetTask()
	default:
		return res, fmt.Errorf("replay send: the capture names %q, which the tool cannot deliver", method)
	}
	if err != nil {
		st, ok := status.FromError(err)
		if !ok {
			return res, fmt.Errorf("replay send: %w", err)
		}
		res.Code, res.Message = st.Code().String(), st.Message()
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok {
				res.Reason = info.GetReason()
			}
		}
		return res, nil
	}
	res.Accepted = true
	if task == nil {
		return res, nil
	}
	res.Task = task.GetId()
	deadline := time.Now().Add(wait)
	for {
		st, err := cl.TaskStatus(ctx, &providerv1.TaskStatusRequest{Task: &providerv1.TaskRef{Id: task.GetId()}})
		if err != nil {
			return res, fmt.Errorf("replay send: task status: %w", err)
		}
		res.Outcome, res.OutcomeReason = st.GetOutcome().String(), st.GetOutcomeReason()
		if st.GetOutcome() != providerv1.TaskOutcome_TASK_OUTCOME_RUNNING || !time.Now().Before(deadline) {
			return res, nil
		}
		select {
		case <-ctx.Done():
			return res, fmt.Errorf("replay send: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}
