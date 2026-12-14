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

package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// providerSecretText is a provider error text that quotes secrets: what the
// manager must never copy into a condition, an event or a log.
const providerSecretText = "clone failed: GET https://admin:provpw42@vcenter.example/sdk?token=provtok42 " +
	"Authorization: Bearer provbearer42provbearer42 password=provpass42"

var providerSecrets = []string{"provpw42", "provtok42", "provbearer42", "provpass42"}

func assertNoProviderSecret(t *testing.T, text string) {
	t.Helper()
	for _, s := range providerSecrets {
		assert.NotContains(t, text, s)
	}
	assert.Contains(t, text, "[REDACTED]")
}

// A provider's status message is redacted in the mapped error's text, the
// gRPC status read from it and its cause chain's text, whatever the code;
// the code, the details and the typed category are kept.
func TestMapGRPCError_RedactsTheProviderMessage(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.InvalidArgument, codes.AlreadyExists, codes.FailedPrecondition,
		codes.Unavailable, codes.Unimplemented, codes.Internal, codes.Unknown} {
		mapped := (&Client{}).mapGRPCError("create", status.Error(code, providerSecretText))
		assertNoProviderSecret(t, mapped.Error())
		assert.Contains(t, mapped.Error(), "clone failed: GET https://[REDACTED]@vcenter.example/sdk?token=[REDACTED]")
		if code == codes.Unimplemented {
			// Typed NotSupported, without the status.
			continue
		}
		st, ok := status.FromError(mapped)
		require.True(t, ok, code.String())
		assert.Equal(t, code, st.Code(), code.String())
		assertNoProviderSecret(t, st.Message())
	}

	withInfo, err := status.New(codes.Unavailable, providerSecretText).WithDetails(
		&errdetails.ErrorInfo{Reason: contracts.CreateNotPerformedReason, Domain: contracts.ErrorInfoDomain})
	require.NoError(t, err)
	mapped := (&Client{}).mapGRPCError("create", withInfo.Err())
	assertNoProviderSecret(t, mapped.Error())
	assert.True(t, contracts.IsCreateNotPerformed(mapped), "the ErrorInfo reason is still read")
	assert.True(t, contracts.IsRetryable(mapped), "the category is kept")
	st, _ := status.FromError(mapped)
	assert.Len(t, st.Details(), 1, "the details are kept")

	notSent := &requestNotSentError{err: status.Error(codes.Unavailable, providerSecretText)}
	mapped = (&Client{}).mapGRPCError("create", notSent)
	assertNoProviderSecret(t, mapped.Error())
	assert.ErrorIs(t, mapped, contracts.ErrRequestNotSent, "the transport's marker is still seen")

	clean := status.Error(codes.Internal, "imported disk not found")
	assert.Equal(t, "create failed: imported disk not found", (&Client{}).mapGRPCError("create", clean).Error(),
		"a text without a secret is unchanged")
}

// A provider's task error is redacted before it reaches TaskStatus.Error
// (and so the VM's conditions), with and without a typed outcome.
func TestReadTaskStatus_RedactsTheProviderError(t *testing.T) {
	for _, resp := range []*providerv1.TaskStatusResponse{
		{Done: true, Error: providerSecretText},
		{Done: true, Error: providerSecretText, Outcome: providerv1.TaskOutcome_TASK_OUTCOME_FAILED_CLEAN},
		{Done: true, Error: providerSecretText, Outcome: providerv1.TaskOutcome_TASK_OUTCOME_FAILED_DIRTY},
		{Done: true, Error: providerSecretText, Outcome: providerv1.TaskOutcome_TASK_OUTCOME_RETIRED},
		{Done: true, Error: providerSecretText, Outcome: providerv1.TaskOutcome_TASK_OUTCOME_CANCELLED},
		{Done: true, Error: providerSecretText, Outcome: providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED},
	} {
		st := readTaskStatus(resp)
		assertNoProviderSecret(t, st.Error)
		assert.True(t, strings.Contains(st.Error, "clone failed"), "the diagnosis is kept: %q", st.Error)
	}
	assert.Equal(t, "disk full", readTaskStatus(&providerv1.TaskStatusResponse{Done: true, Error: "disk full"}).Error)
}

// validateClient answers Validate with a refusal whose message is msg.
type validateClient struct {
	providerv1.ProviderClient
	msg string
}

func (v validateClient) Validate(context.Context, *providerv1.ValidateRequest, ...grpc.CallOption) (*providerv1.ValidateResponse, error) {
	return &providerv1.ValidateResponse{Ok: false, Message: v.msg}, nil
}

// A provider's validation message (logged on every retry) is redacted and
// bounded.
func TestValidate_RedactsTheProviderMessage(t *testing.T) {
	err := (&Client{client: validateClient{msg: providerSecretText}}).Validate(context.Background())
	require.Error(t, err)
	assertNoProviderSecret(t, err.Error())
	assert.Contains(t, err.Error(), "provider validation failed: clone failed")

	err = (&Client{client: validateClient{msg: strings.Repeat("a=", 2<<20)}}).Validate(context.Background())
	require.Error(t, err)
	assert.LessOrEqual(t, len(err.Error()), len("provider validation failed: ")+maxProviderTextBytes)
}

// A large provider text (a gRPC message may hold megabytes) costs a bounded
// scan, is bounded and still redacted.
func TestProviderText_Large(t *testing.T) {
	in := providerSecretText + " " + strings.Repeat("a=", 2<<20)
	start := time.Now()
	for range 10 {
		got := providerText(in)
		assertNoProviderSecret(t, got)
		assert.LessOrEqual(t, len(got), maxProviderTextBytes)
		assert.True(t, strings.HasSuffix(got, providerTextCut))
	}
	assert.Less(t, time.Since(start), 2*time.Second, "ten 4 MiB texts")

	mapped := (&Client{}).mapGRPCError("create", status.Error(codes.Internal, in))
	assertNoProviderSecret(t, mapped.Error())
	assert.Less(t, len(mapped.Error()), 2*maxProviderTextBytes)
	st, ok := status.FromError(mapped)
	require.True(t, ok)
	// status.FromError of a wrapped status prefixes the wrapper's text.
	assert.LessOrEqual(t, len(st.Message()), len("create failed: ")+maxProviderTextBytes)

	long := readTaskStatus(&providerv1.TaskStatusResponse{Done: true, Error: in})
	assertNoProviderSecret(t, long.Error)
	assert.LessOrEqual(t, len(long.Error), maxProviderTextBytes)
}
