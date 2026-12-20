//go:build !virtrigaud_dev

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
	"errors"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// GrantCaptureCompiled reports whether the grant capture is compiled into
// this build: false, because it was built without the virtrigaud_dev tag (a
// release build).
const GrantCaptureCompiled = false

// errGrantCaptureNotCompiled is SetGrantCaptureDir's refusal in a release
// build.
var errGrantCaptureNotCompiled = errors.New("the grant capture is not compiled into this build (it needs the virtrigaud_dev build tag)")

// SetGrantCaptureDir refuses any directory in a release build: nothing is
// ever captured. An empty dir is accepted and does nothing.
func SetGrantCaptureDir(dir string) error {
	if dir != "" {
		return errGrantCaptureNotCompiled
	}
	return nil
}

// captureDelivery captures nothing in a release build.
func captureDelivery(context.Context, string, *providerv1.OperationEnvelope) {}
