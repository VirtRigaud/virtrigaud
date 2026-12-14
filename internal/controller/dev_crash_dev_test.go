//go:build virtrigaud_dev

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

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// TestParseDevCrash_DevBuild: a development build accepts <point>[:<n>] for
// every crash point, and refuses an unknown point or a bad count.
func TestParseDevCrash_DevBuild(t *testing.T) {
	c, err := ParseDevCrash("")
	require.NoError(t, err)
	assert.Nil(t, c, "an empty value arms nothing")
	for _, name := range DevCrashPointNames() {
		c, err := ParseDevCrash(name)
		require.NoError(t, err, name)
		assert.Equal(t, name+":1", c.String())
	}
	c, err = ParseDevCrash("after-send:3")
	require.NoError(t, err)
	assert.Equal(t, "after-send:3", c.String())
	for _, bad := range []string{"after-sent", "AFTER-SEND", "after-send:", "after-send:0", "after-send:-1", "after-send:+2",
		"after-send:02", "after-send:x", "after-send:1:2", ":1", "after-send:1000001"} {
		_, err := ParseDevCrash(bad)
		assert.Error(t, err, bad)
	}
}

// TestArmDevCrash_ExitsOnTheNthHit: the armed hook exits with
// DevCrashExitCode the n-th time its point is reached, and never at another
// point or another hit.
func TestArmDevCrash_ExitsOnTheNthHit(t *testing.T) {
	c, err := ParseDevCrash("after-send:2")
	require.NoError(t, err)
	var codes []int
	r := &VirtualMachineReconciler{}
	r.ArmDevCrash(c, func(code int) { codes = append(codes, code) })
	ctx := t.Context()
	assert.False(t, r.operationCrashed(ctx, crashAfterPrepared))
	assert.False(t, r.operationCrashed(ctx, crashAfterSend), "first hit")
	assert.Empty(t, codes)
	assert.True(t, r.operationCrashed(ctx, crashAfterSend), "second hit")
	assert.Equal(t, []int{DevCrashExitCode}, codes)
	assert.False(t, r.operationCrashed(ctx, crashAfterSend), "once only")
	assert.Len(t, codes, 1)
}

// TestArmDevCrash_StopsARealReconcile: armed at after-prepared, a reconcile
// that prepares a power attempt exits there, with the marker Prepared and
// nothing sent.
func TestArmDevCrash_StopsARealReconcile(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "Off"
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	c, err := ParseDevCrash(string(crashAfterPrepared))
	require.NoError(t, err)
	var codes []int
	r.ArmDevCrash(c, func(code int) { codes = append(codes, code) })
	_, _ = r.Reconcile(t.Context(), req)
	assert.Equal(t, []int{DevCrashExitCode}, codes)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhasePrepared, a.Phase)
	assert.Equal(t, 0, countKind(stub, contracts.OperationKindPowerOn), "nothing sent")
}
