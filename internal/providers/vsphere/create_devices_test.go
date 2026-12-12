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

package vsphere

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// createSpecRecorder records the config spec of the CloneVM_Task or
// CreateVM_Task that makes a VM.
type createSpecRecorder struct {
	soap.RoundTripper
	spec *types.VirtualMachineConfigSpec
}

func (r *createSpecRecorder) RoundTrip(ctx context.Context, req, res soap.HasFault) error {
	switch body := req.(type) {
	case *methods.CloneVM_TaskBody:
		r.spec = body.Req.Spec.Config
	case *methods.CreateVM_TaskBody:
		r.spec = &body.Req.Config
	}
	return r.RoundTripper.RoundTrip(ctx, req, res)
}

// TestCreate_KeepsEveryRequestedDevice: the vTPM, the network adapter and the
// imported disk with its controller all reach vCenter, whichever of them the
// VM asks for together.
func TestCreate_KeepsEveryRequestedDevice(t *testing.T) {
	const (
		tpm        = "vTPM"
		nic        = "network adapter"
		controller = "SCSI controller"
		disk       = "disk"

		plainClass   = `{"CPU":1,"MemoryMiB":512}`
		tpmClass     = `{"CPU":1,"MemoryMiB":512,"Firmware":"UEFI","SecurityProfile":{"TPMEnabled":true}}`
		networksJSON = `[{"NetworkName":"VM Network"}]`
	)
	tests := []struct {
		name     string
		class    string
		networks string
		imported bool
		want     []string
	}{
		{name: "clone, network only", class: plainClass, networks: networksJSON, want: []string{nic}},
		{name: "clone, vTPM only", class: tpmClass, want: []string{tpm}},
		{name: "clone, vTPM and network", class: tpmClass, networks: networksJSON, want: []string{tpm, nic}},
		{name: "imported disk, vTPM and network", class: tpmClass, networks: networksJSON, imported: true, want: []string{tpm, nic, controller, disk}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newOwnershipSim(t)
			req := &providerv1.CreateRequest{Name: "web", ImageJson: simTemplateJ, Owner: ownerNamed(ownerTeamA, "web")}
			if tt.imported {
				req.ImageJson = makeOwnMigratedDisk(t, p, "web")
			}
			req.ClassJson = tt.class
			req.NetworksJson = tt.networks
			recorder := &createSpecRecorder{RoundTripper: p.client.RoundTripper}
			p.client.RoundTripper = recorder

			_, err := p.Create(context.Background(), req)
			require.NoError(t, err)
			require.NotNil(t, recorder.spec)

			var got []string
			keys := map[string]int32{}
			for _, dc := range recorder.spec.DeviceChange {
				change := dc.GetVirtualDeviceConfigSpec()
				assert.Equal(t, types.VirtualDeviceConfigSpecOperationAdd, change.Operation)
				kind := ""
				switch change.Device.(type) {
				case *types.VirtualTPM:
					kind = tpm
				case *types.VirtualVmxnet3:
					kind = nic
				case *types.VirtualLsiLogicController:
					kind = controller
				case *types.VirtualDisk:
					kind = disk
				default:
					t.Fatalf("unexpected device %T", change.Device)
				}
				got = append(got, kind)
				keys[kind] = change.Device.GetVirtualDevice().Key
			}
			assert.ElementsMatch(t, tt.want, got)

			// vSphere takes unique negative integers as temporary keys.
			if tpmKey, ok := keys[tpm]; ok {
				assert.Negative(t, tpmKey)
				for kind, key := range keys {
					if kind != tpm {
						assert.NotEqual(t, tpmKey, key, "the vTPM and the %s share a temporary key", kind)
					}
				}
			}
		})
	}
}
