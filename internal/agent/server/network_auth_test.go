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

package server_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func noneNICAuth() *providerv1.NetworkAuthorization {
	return &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", CatalogEntry: "lab",
		PhysicalNetwork: "lab", Mtu: 1500, GuestMtu: 1500, AntiSpoof: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE}}}
}

// TestOperation_NetworkAuthorizationAdmission: a signed Create or power-on
// whose network authorisation this agent cannot realise exactly is refused
// definitely (GRANT_MISMATCH) before admission: nothing is recorded or run.
// One it can realise is admitted; a power-off may carry none.
func TestOperation_NetworkAuthorizationAdmission(t *testing.T) {
	e := newOpsEnv(t)
	strict := noneNICAuth()
	strict.Nics[0].AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT
	vlan := noneNICAuth()
	vlan.Nics[0].AccessVlan = 120

	for name, a := range map[string]*providerv1.NetworkAuthorization{"strict": strict, "vlan": vlan} {
		req := createReq("vm-1", nil)
		req.NetworkAuthorization = a
		o := e.newOp(kCreate, "vm-1", randID(), 1, req)
		_, err := e.send(o)
		if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != grantverify.ReasonGrantMismatch {
			t.Fatalf("%s Create: %v", name, err)
		}
		// The manager reads the cause (contracts.NetworkAuthorizationRefusal)
		// and stops delivering the same authorisation again.
		if _, ok := contracts.NetworkAuthorizationRefusal(err); !ok {
			t.Fatalf("%s Create: the refusal does not name its network cause: %v", name, err)
		}
	}
	if n := e.exec.total(); n != 0 {
		t.Fatalf("effects = %d after refusals, want 0", n)
	}

	req := createReq("vm-1", nil)
	req.NetworkAuthorization = noneNICAuth()
	o := e.newOp(kCreate, "vm-1", randID(), 1, req)
	task, err := e.send(o)
	if err != nil {
		t.Fatalf("realisable Create: %v", err)
	}
	if st := e.waitDone(task); st.GetOutcome() != providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED {
		t.Fatalf("status: %v", st)
	}

	on := powerReq("vm-1", providerv1.PowerOp_POWER_OP_ON)
	on.NetworkAuthorization = strict
	if _, err := e.send(e.newOp(kOn, "vm-1", o.id.BindingID, 1, on)); status.Code(err) != codes.FailedPrecondition ||
		reasonOf(err) != grantverify.ReasonGrantMismatch {
		t.Fatalf("strict power-on: %v", err)
	}
	off := powerReq("vm-1", providerv1.PowerOp_POWER_OP_OFF)
	off.NetworkAuthorization = noneNICAuth()
	if _, err := e.send(e.newOp(kOff, "vm-1", o.id.BindingID, 1, off)); status.Code(err) != codes.FailedPrecondition ||
		reasonOf(err) != grantverify.ReasonGrantMismatch {
		t.Fatalf("power-off with an authorisation: %v", err)
	}
}

// TestNetworkRefusalCauseMirrored: the agent's network refusal cause is the
// value the manager reads.
func TestNetworkRefusalCauseMirrored(t *testing.T) {
	if server.CauseNetworkNotRealisable != contracts.GrantMismatchCauseNetwork || server.MetadataCause != contracts.GrantMismatchCauseKey ||
		server.ErrorInfoDomain != contracts.ErrorInfoDomain {
		t.Fatal("the agent's network refusal cause, its key or its domain is not the manager's")
	}
}
