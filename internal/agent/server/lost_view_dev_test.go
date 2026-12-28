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

package server_test

import (
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestLostView_FencingGrantsUnsigned is TestLostView_AuthorityGrantsUnsigned
// for the authority grants of a host in fencing mode.
func TestLostView_FencingGrantsUnsigned(t *testing.T) {
	e := newFencingEnv(t, func(o *server.Options) { o.AnswersPerSecond, o.AnswerBurst = 1000, 1000 })
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	pos := e.store.Position()

	activate := commonV3(e, providerv1.GrantKind_GRANT_KIND_ACTIVATE, termEpoch())
	activate.EalSeq, activate.AttestationId = 1, c
	activateGrant := signV3(t, e, activate)

	timeSync := commonV3(e, providerv1.GrantKind_GRANT_KIND_TIME_SYNC, termEpoch())
	timeSync.SingleUseNonce = e.timeChallenge(t).GetChallengeNonce()
	timeGrant := signV3(t, e, timeSync)

	// A quarantine of another store: refused by a healthy store, so that it does
	// not quarantine it.
	admin := commonV3(e, providerv1.GrantKind_GRANT_KIND_ADMIN, termEpoch())
	admin.TargetNamespace, admin.RequestUid, admin.Action, admin.SpecDigest = "tenant-a", "req-1", grantverify.AdminActionQuarantine, make([]byte, 32)
	otherStore := pos.StoreID
	otherStore[0] ^= 1
	admin.SingleUseNonce, admin.Precondition, admin.EalSeq = nonce(0x24), &providerv1.GrantPrecondition{StoreId: otherStore[:]}, 5
	adminGrant := signV3(t, e, admin)

	e.unsignedAfterLoss([]authorityCall{
		{"Activate", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x33), Grant: activateGrant})
		}},
		{"TimeSync", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x52), Grant: timeGrant})
		}},
		{"Admin", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x37), Grant: adminGrant})
		}},
	})
}
