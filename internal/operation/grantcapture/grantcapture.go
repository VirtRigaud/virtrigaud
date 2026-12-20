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

// Package grantcapture is the file format of a captured operation delivery:
// the signed envelope (request bytes and grant) a manager sent for one
// operation, kept byte for byte so that a test tool can deliver it again
// later. A development manager writes captures (--dev-grant-capture-dir; a
// release build has no writer), and the lab's replay tool reads them. The
// package holds the format only: it neither signs nor sends anything.
//
// A capture holds a signed grant, which authorises its operation until the
// grant expires: it is written with mode 0600 into a directory only its owner
// can use, and it is for test hosts.
package grantcapture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// FileSuffix ends the name of every capture file.
const FileSuffix = ".grant.json"

// maxCaptureBytes bounds a capture file Read accepts.
const maxCaptureBytes = 8 << 20

// ErrCapture marks an unusable capture (unreadable, malformed or empty).
var ErrCapture = errors.New("grant capture")

// Record is one captured delivery.
type Record struct {
	// FullMethod is the Provider RPC the envelope was sent with, for example
	// "/provider.v1.Provider/Delete".
	FullMethod string `json:"fullMethod"`
	// CapturedAt is when the manager sent the delivery.
	CapturedAt time.Time `json:"capturedAt"`
	// Envelope is the proto-marshalled providerv1.OperationEnvelope the
	// manager sent: the request bytes and the signed grant, unchanged.
	Envelope []byte `json:"envelope"`
}

// NewRecord captures env, sent with fullMethod at time at.
func NewRecord(fullMethod string, env *providerv1.OperationEnvelope, at time.Time) (Record, error) {
	if fullMethod == "" || env == nil || env.GetGrant() == nil {
		return Record{}, fmt.Errorf("%w: a method and an envelope with a grant are required", ErrCapture)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(env)
	if err != nil {
		return Record{}, fmt.Errorf("%w: marshal the envelope: %w", ErrCapture, err)
	}
	return Record{FullMethod: fullMethod, CapturedAt: at.UTC(), Envelope: raw}, nil
}

// Decode returns the captured envelope.
func (r Record) Decode() (*providerv1.OperationEnvelope, error) {
	env := &providerv1.OperationEnvelope{}
	if err := proto.Unmarshal(r.Envelope, env); err != nil {
		return nil, fmt.Errorf("%w: decode the envelope: %w", ErrCapture, err)
	}
	if env.GetGrant() == nil {
		return nil, fmt.Errorf("%w: the envelope carries no grant", ErrCapture)
	}
	return env, nil
}

// Encode returns the capture's file content.
func (r Record) Encode() ([]byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %w", ErrCapture, err)
	}
	return append(b, '\n'), nil
}

// FileName is the name a capture of r is stored under: its time, its RPC and
// a prefix of the digest of its grant, so that captures sort by time and one
// grant is never stored twice under two names.
func (r Record) FileName() string {
	method := r.FullMethod[strings.LastIndex(r.FullMethod, "/")+1:]
	sum := sha256.Sum256(r.Envelope)
	return fmt.Sprintf("%s-%s-%s%s", r.CapturedAt.UTC().Format("20060102T150405.000000000Z"), strings.ToLower(method),
		hex.EncodeToString(sum[:6]), FileSuffix)
}

// Read reads the capture in path.
func Read(path string) (Record, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Record{}, fmt.Errorf("%w: %w", ErrCapture, err)
	}
	if !st.Mode().IsRegular() || st.Size() > maxCaptureBytes {
		return Record{}, fmt.Errorf("%w: %s is not a regular file of at most %d bytes", ErrCapture, path, maxCaptureBytes)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is the operator's own argument
	if err != nil {
		return Record{}, fmt.Errorf("%w: %w", ErrCapture, err)
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, fmt.Errorf("%w: decode %s: %w", ErrCapture, path, err)
	}
	if r.FullMethod == "" {
		return Record{}, fmt.Errorf("%w: %s names no method", ErrCapture, path)
	}
	if _, err := r.Decode(); err != nil {
		return Record{}, err
	}
	return r, nil
}
