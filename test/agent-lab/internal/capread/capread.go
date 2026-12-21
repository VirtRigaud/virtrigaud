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

// Package capread turns a captured operation delivery back into the envelope
// the manager sent, for the lab's replay tool. It only reads: it mints no
// grant and signs nothing, and it lives outside internal/ so that the
// repository's guard on envelope construction stays closed to the product code.
package capread

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantcapture"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Decode returns the envelope a capture holds, byte for byte as captured.
func Decode(r grantcapture.Record) (*providerv1.OperationEnvelope, error) {
	env := &providerv1.OperationEnvelope{}
	if err := proto.Unmarshal(r.Envelope, env); err != nil {
		return nil, fmt.Errorf("%w: decode the envelope: %w", grantcapture.ErrCapture, err)
	}
	if env.GetGrant() == nil {
		return nil, fmt.Errorf("%w: the envelope carries no grant", grantcapture.ErrCapture)
	}
	return env, nil
}
