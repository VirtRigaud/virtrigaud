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
	"errors"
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

// TestOperation_ZeroNICAuthorization: an authorisation of no NICs (the
// manager's statement that the VM has none) is admitted for a Create that
// asks for no network, however that is spelled, and refused for one that
// asks for any; a zero-NIC Create without an authorisation is admitted as
// before, and an authorisation with NICs is admitted for a NIC Create.
func TestOperation_ZeroNICAuthorization(t *testing.T) {
	e := newOpsEnv(t)
	zero := func() *providerv1.NetworkAuthorization { return &providerv1.NetworkAuthorization{Version: 1} }

	for name, nets := range map[string]string{"empty": "", "null": "null", "empty list": " [] "} {
		req := createReq("vm-1", nil)
		req.NetworksJson = nets
		req.NetworkAuthorization = zero()
		o := e.newOp(kCreate, "vm-1", randID(), 1, req)
		task, err := e.send(o)
		if err != nil {
			t.Fatalf("zero-NIC Create (%s): %v", name, err)
		}
		if st := e.waitDone(task); st.GetOutcome() != providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED {
			t.Fatalf("zero-NIC Create (%s) status: %v", name, st)
		}
		e = newOpsEnv(t)
	}

	for name, nets := range map[string]string{
		"one network":  `[{"Name":"eth0"}]`,
		"undecodable":  `{`,
		"not an array": `{"Name":"eth0"}`,
	} {
		req := createReq("vm-1", nil)
		req.NetworksJson = nets
		req.NetworkAuthorization = zero()
		_, err := e.send(e.newOp(kCreate, "vm-1", randID(), 1, req))
		if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != grantverify.ReasonGrantMismatch {
			t.Fatalf("zero-NIC authorisation for a Create with %s: %v", name, err)
		}
		if _, ok := contracts.NetworkAuthorizationRefusal(err); !ok {
			t.Fatalf("%s: the refusal does not name its network cause: %v", name, err)
		}
	}
	if n := e.exec.total(); n != 0 {
		t.Fatalf("effects = %d after refusals, want 0", n)
	}

	// No authorisation at all, no networks: admitted as before.
	req := createReq("vm-1", nil)
	o := e.newOp(kCreate, "vm-1", randID(), 1, req)
	task, err := e.send(o)
	if err != nil {
		t.Fatalf("Create without authorisation: %v", err)
	}
	if st := e.waitDone(task); st.GetOutcome() != providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED {
		t.Fatalf("status: %v", st)
	}
	// A power-on of that VM may carry the zero-NIC authorisation.
	on := powerReq("vm-1", providerv1.PowerOp_POWER_OP_ON)
	on.NetworkAuthorization = zero()
	if _, err := e.send(e.newOp(kOn, "vm-1", o.id.BindingID, 1, on)); err != nil {
		t.Fatalf("power-on with a zero-NIC authorisation: %v", err)
	}
}

// TestOperation_RequireNetworkAuthorization: an agent that requires network
// authorisations refuses, definitely and with a network cause, a Create that
// asks for NICs and carries none; nothing is run. A zero-NIC Create without
// an authorisation, and any Create with a valid authorisation, are admitted;
// an agent not configured to require one admits the unauthorised Create as
// before (the legacy behaviour).
func TestOperation_RequireNetworkAuthorization(t *testing.T) {
	nets := `[{"Name":"eth0"}]`
	require := func(o *server.Options) { o.RequireNetworkAuthorization = true }

	e := newOpsEnv(t, require)
	req := createReq("vm-1", nil)
	req.NetworksJson = nets
	_, err := e.send(e.newOp(kCreate, "vm-1", randID(), 1, req))
	if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != grantverify.ReasonGrantMismatch {
		t.Fatalf("unauthorised Create with NICs: %v", err)
	}
	if _, ok := contracts.NetworkAuthorizationRefusal(err); !ok {
		t.Fatalf("the refusal does not name its network cause: %v", err)
	}
	if n := e.exec.total(); n != 0 {
		t.Fatalf("effects = %d after the refusal, want 0", n)
	}
	for name, n := range map[string]string{"empty": "", "null": "null", "empty list": "[]"} {
		e = newOpsEnv(t, require)
		zero := createReq("vm-2", nil)
		zero.NetworksJson = n
		if _, err := e.send(e.newOp(kCreate, "vm-2", randID(), 1, zero)); err != nil {
			t.Fatalf("zero-NIC Create without authorisation (%s): %v", name, err)
		}
	}
	// A present authorisation is checked as always, and admitted when valid.
	e = newOpsEnv(t, require)
	ok := createReq("vm-3", nil)
	ok.NetworksJson = nets
	ok.NetworkAuthorization = noneNICAuth()
	if _, err := e.send(e.newOp(kCreate, "vm-3", randID(), 1, ok)); err != nil {
		t.Fatalf("authorised Create: %v", err)
	}

	// Legacy: not required, so the unauthorised Create is admitted.
	e = newOpsEnv(t)
	legacy := createReq("vm-4", nil)
	legacy.NetworksJson = nets
	if _, err := e.send(e.newOp(kCreate, "vm-4", randID(), 1, legacy)); err != nil {
		t.Fatalf("legacy unauthorised Create: %v", err)
	}
}

// TestOperation_RequireNetworkAuthorizationPower: when the host holds NICs of
// the VM's placement, a power-on or reboot without a network authorisation is
// refused at admission, definitely and with the network cause; one with an
// authorisation, a VM without NICs, a source that cannot answer, and an agent
// that does not require authorisations are admitted as before.
func TestOperation_RequireNetworkAuthorizationPower(t *testing.T) {
	nic := []*providerv1.NICState{{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 1}}}
	for name, tc := range map[string]struct {
		nics    []*providerv1.NICState
		err     error
		require bool
		auth    bool
		refused bool
	}{
		"NICs, no authorisation": {nics: nic, require: true, refused: true},
		"NICs, authorisation":    {nics: nic, require: true, auth: true},
		"no NICs":                {require: true},
		"source cannot answer":   {err: errors.New("no state"), require: true},
		"legacy agent":           {nics: nic},
	} {
		for _, kind := range []providerv1.OperationKind{kOn, providerv1.OperationKind_OPERATION_KIND_REBOOT} {
			src := &fakeVMNetwork{nics: tc.nics, err: tc.err}
			e := newOpsEnv(t, func(o *server.Options) { o.VMNetwork = src; o.RequireNetworkAuthorization = tc.require })
			pop := providerv1.PowerOp_POWER_OP_ON
			if kind != kOn {
				pop = providerv1.PowerOp_POWER_OP_REBOOT
			}
			req := powerReq("vm-1", pop)
			if tc.auth {
				req.NetworkAuthorization = noneNICAuth()
			}
			create := e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil))
			task, err := e.send(create)
			if err != nil {
				t.Fatalf("%s: Create: %v", name, err)
			}
			e.waitDone(task)
			before := e.exec.total()
			_, err = e.send(e.newOp(kind, "vm-1", create.id.BindingID, 1, req))
			if tc.refused {
				if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != grantverify.ReasonGrantMismatch {
					t.Fatalf("%s %v: %v", name, kind, err)
				}
				if _, ok := contracts.NetworkAuthorizationRefusal(err); !ok {
					t.Fatalf("%s %v: no network cause: %v", name, kind, err)
				}
				if n := e.exec.total(); n != before {
					t.Fatalf("%s %v: effects = %d, want %d", name, kind, n, before)
				}
			} else if err != nil {
				t.Fatalf("%s %v: %v", name, kind, err)
			}
		}
	}
}
