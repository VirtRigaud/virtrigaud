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

package grpc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantcapture"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// grantCaptureDir is the directory delivered envelopes are captured into
// ("" before SetGrantCaptureDir, and for a manager without the flag).
var grantCaptureDir atomic.Value

// GrantCaptureCompiled reports whether the grant capture is compiled into
// this build: true, because it was built with the virtrigaud_dev tag.
const GrantCaptureCompiled = true

// SetGrantCaptureDir makes every signed operation this process sends also be
// written, as sent, to a capture file in dir (grantcapture), so that a lab
// tool can deliver the same grant again later. dir must be an existing
// directory that only its owner can use (mode 0700); an empty dir turns the
// capture off.
func SetGrantCaptureDir(dir string) error {
	if dir == "" {
		grantCaptureDir.Store("")
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("grant capture directory %q: %w", dir, err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("grant capture directory: %w", err)
	}
	if !st.IsDir() {
		return fmt.Errorf("grant capture directory %s is not a directory", abs)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("grant capture directory %s has mode %o: a capture holds a signed grant, so only its owner may use the directory (0700)",
			abs, st.Mode().Perm())
	}
	grantCaptureDir.Store(abs)
	return nil
}

// captureDelivery writes the envelope the manager is about to send with
// fullMethod, when a capture directory is set. A capture that cannot be
// written is logged and does not stop the delivery: a capture is a lab
// convenience, never part of the operation.
func captureDelivery(ctx context.Context, fullMethod string, env *providerv1.OperationEnvelope) {
	dir, _ := grantCaptureDir.Load().(string)
	if dir == "" {
		return
	}
	logger := log.FromContext(ctx)
	rec, err := grantcapture.NewRecord(fullMethod, env, time.Now())
	if err == nil {
		err = writeCapture(dir, rec)
	}
	if err != nil {
		logger.Error(err, "DEVELOPMENT: grant capture failed; the delivery goes on", "dir", dir)
		return
	}
	logger.Info("DEVELOPMENT: captured an operation delivery", "method", fullMethod, "file", rec.FileName())
}

// writeCapture stores rec in dir, never overwriting a file.
func writeCapture(dir string, rec grantcapture.Record) (retErr error) {
	data, err := rec.Encode()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, rec.FileName()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- dir is validated by SetGrantCaptureDir
	if err != nil {
		return fmt.Errorf("create capture: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write capture: %w", err)
	}
	return f.Sync()
}
