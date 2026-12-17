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

package linuxbridge

import (
	"context"
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// TestBridgeVerifierRefusesAReplacedBridge: a bridge that is not the one the
// agent attached to is never given a TAP (Prepare and Attach refuse with
// ErrBridgeChanged before the helper is asked anything) and its physical
// network is not ready; once it is the attached bridge again, both work.
func TestBridgeVerifierRefusesAReplacedBridge(t *testing.T) {
	f := newFakeHelper()
	b := newBackend(t, f)
	replaced := true
	b.SetBridgeVerifier(func(bridge string) error {
		if bridge != "vrtgbr0" {
			t.Errorf("verified bridge %q", bridge)
		}
		if replaced {
			return errors.New("another interface index")
		}
		return nil
	})
	ctx := context.Background()
	a := att(vm1, 1)
	if _, err := b.Prepare(ctx, a); !errors.Is(err, netlife.ErrBridgeChanged) {
		t.Fatalf("prepare on a replaced bridge: %v", err)
	}
	if err := b.Attach(ctx, a); !errors.Is(err, netlife.ErrBridgeChanged) {
		t.Fatalf("attach on a replaced bridge: %v", err)
	}
	if len(f.calls) != 0 || len(f.taps) != 0 {
		t.Fatalf("the helper was asked: %v", f.calls)
	}
	rs := b.CheckReadiness(ctx)
	if len(rs) != 1 || rs[0].Ready || rs[0].Reason == "" {
		t.Fatalf("readiness of a replaced bridge: %+v", rs)
	}
	replaced = false
	if _, err := b.Prepare(ctx, a); err != nil {
		t.Fatalf("prepare on the attached bridge: %v", err)
	}
	if rs := b.CheckReadiness(ctx); len(rs) != 1 || !rs[0].Ready {
		t.Fatalf("readiness: %+v", rs)
	}
	// Removing the verifier removes the check.
	b.SetBridgeVerifier(nil)
	replaced = true
	if err := b.Attach(ctx, a); err != nil {
		t.Fatalf("attach without a verifier: %v", err)
	}
}
