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

package answersigner

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
)

// RunOptions configures Run.
type RunOptions struct {
	// SocketPath is the Unix socket to serve; its directory must pass
	// signer.CheckSocketDir for OwnerUID.
	SocketPath string
	// KeyFile is the host answer key file, owned by OwnerUID and private to
	// it.
	KeyFile string
	// OwnerUID is the answer signer's own uid.
	OwnerUID uint32
	// AgentUID is the only uid served.
	AgentUID uint32
	// SignsPerSecond, SignBurst and LogInterval are the ServerOptions of the
	// same names.
	SignsPerSecond float64
	// SignBurst is the burst size.
	SignBurst int
	// LogInterval is the period of the activity summary.
	LogInterval time.Duration
	// Notifier receives READY when the signer serves (nil sends nothing).
	Notifier systemd.Notifier
	// Log receives structured events.
	Log logr.Logger
	// Probe looks at the host for the check that KeyFile's directory is on
	// persistent storage (nil: hostcheck.System).
	Probe hostcheck.Probe
}

// Run loads the host answer key, serves the socket and runs until ctx ends
// or a stop signal arrives. It refuses to start, serving nothing, when the
// key file's directory is not on persistent storage, or when the socket
// directory or the key file is not private as required. The key is never
// reloaded: a new answer key is a new enrolment (see the package
// documentation of the transition), so the process is restarted for it.
func Run(ctx context.Context, o RunOptions, signals <-chan os.Signal) error {
	if o.AgentUID == o.OwnerUID {
		return errors.New("run answer signer: the agent's user is the answer signer's user")
	}
	probe := o.Probe
	if probe == nil {
		probe = hostcheck.System{}
	}
	if err := hostcheck.CheckSignerKeyDirPersistent(probe, o.KeyFile); err != nil {
		return fmt.Errorf("run answer signer: %w", err)
	}
	if err := signer.CheckSocketDir(filepath.Dir(o.SocketPath), o.OwnerUID); err != nil {
		return fmt.Errorf("run answer signer: %w", err)
	}
	key, err := signer.LoadKey(o.KeyFile, o.OwnerUID)
	if err != nil {
		return fmt.Errorf("run answer signer: %w", err)
	}
	srv, err := NewServer(ServerOptions{Key: key, AllowedUID: o.AgentUID, Log: o.Log, SignsPerSecond: o.SignsPerSecond,
		SignBurst: o.SignBurst, LogInterval: o.LogInterval})
	if err != nil {
		return fmt.Errorf("run answer signer: %w", err)
	}
	lis, err := signer.Listen(o.SocketPath)
	if err != nil {
		return fmt.Errorf("run answer signer: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, lis) }()
	o.Log.Info("answer signer serving", "agentUid", o.AgentUID)
	if o.Notifier != nil {
		_ = o.Notifier.Notify(systemd.NotifyReady)
	}
	for {
		select {
		case err := <-served:
			if err != nil {
				return fmt.Errorf("run answer signer: %w", err)
			}
			return nil
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			o.Log.Info("stop requested", "signal", sig.String())
			cancel()
			if err := <-served; err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("run answer signer: %w", err)
			}
			return nil
		}
	}
}

// Keygen makes the host answer key at keyFile for an enrolment (it never
// replaces one: an existing key is loaded and its public half returned, so
// running it again for a new enrolment record keeps the key) and writes the
// public key, PKIX PEM, to a new file publicOut (mode 0644: it is public),
// unless publicOut is empty. Run it as the answer signer's user, uid.
func Keygen(keyFile, publicOut string, uid uint32) (*ecdsa.PublicKey, bool, error) {
	key, created, err := signer.CreateKey(keyFile, uid)
	if err != nil {
		return nil, false, fmt.Errorf("host answer key: %w", err)
	}
	if publicOut == "" {
		return &key.PublicKey, created, nil
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, false, fmt.Errorf("encode the host answer public key: %w", err)
	}
	f, err := os.OpenFile(publicOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302,G304 -- a public key; O_EXCL never replaces a file or follows a link
	if err != nil {
		return nil, false, fmt.Errorf("create %s: %w", publicOut, err)
	}
	if err := pem.Encode(f, &pem.Block{Type: "PUBLIC KEY", Bytes: der}); err != nil {
		_ = f.Close()
		_ = os.Remove(publicOut)
		return nil, false, fmt.Errorf("write %s: %w", publicOut, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(publicOut)
		return nil, false, fmt.Errorf("close %s: %w", publicOut, err)
	}
	return &key.PublicKey, created, nil
}
