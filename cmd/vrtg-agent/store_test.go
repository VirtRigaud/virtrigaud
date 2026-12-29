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

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck/hostchecktest"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/setaside"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
)

// quarantinedHost is an enrolment environment whose state directory holds a
// quarantined store of another, earlier enrolment, with the request and
// certificate of a re-key.
type quarantinedHost struct {
	*enrollEnv
	csr, cert string
	scope     error
}

func newQuarantinedHost(t *testing.T) *quarantinedHost {
	t.Helper()
	h := &quarantinedHost{enrollEnv: newEnrollEnv(t)}
	h.rec.StartEpoch = 7
	h.uris = hostidentity.RequestURIs(h.pki.HostURI, h.rec)
	ctx := context.Background()
	st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: none.Executor{}})
	require.NoError(t, err)
	require.NoError(t, st.EstablishContinuity(ctx))
	require.NoError(t, st.Enrol(ctx, opstore.Enrolment{ID: bytes16(0x70), ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName,
		InstallID: bytes16(0x50), StartEpoch: 6}))
	st.Journal().Quarantine(journal.LostIOError, "test")
	require.NoError(t, st.Close())
	h.csr = filepath.Join(h.workDir, "host.csr")
	code, msg := h.run(h.csrArgs(h.csr))
	require.Equal(t, 0, code, msg)
	h.serveSigner(t)
	h.cert = h.issue(t, h.csr, hostidentitytest.IssueOptions{})
	return h
}

func (h *quarantinedHost) store(args []string) (int, string) {
	var stdout, stderr bytes.Buffer
	log := funcr.New(func(_, a string) { _, _ = stderr.WriteString(a + "\n") }, funcr.Options{})
	code := storeWith(args, log, &stdout, &stderr, h.deps, func() error { return h.scope })
	return code, stdout.String() + stderr.String()
}

func (h *quarantinedHost) setAsideArgs(extra ...string) []string {
	return append(append([]string{"set-aside"}, h.installArgs(h.csr, h.cert)[1:]...), extra...)
}

// TestStoreSetAsideThenInstall: enroll install refuses the quarantined store
// and names the command; the command moves the store; the same flags then
// install the certificate.
func TestStoreSetAsideThenInstall(t *testing.T) {
	h := newQuarantinedHost(t)
	crt := filepath.Join(h.stateDir, config.PKIDirName, trust.FileHostCert)
	for _, replace := range []bool{false, true} {
		err := h.install(replace)
		assert.ErrorIs(t, err, setaside.ErrQuarantined)
		assert.ErrorContains(t, err, "vrtg-agent store set-aside")
	}
	_, err := os.Lstat(crt)
	assert.True(t, os.IsNotExist(err), "nothing is installed on a quarantined store")

	code, msg := h.store(h.setAsideArgs("--dry-run"))
	require.Equal(t, 0, code, msg)
	assert.Contains(t, msg, "nothing was changed")
	assert.FileExists(t, filepath.Join(h.stateDir, journal.StoreFile))

	code, msg = h.store(h.setAsideArgs("--dry-run", setaside.UnreadableFlag))
	require.Equal(t, 0, code, msg)
	assert.Contains(t, msg, setaside.UnreadableFlag+" changed nothing", "the flag exists and is no use here")

	code, msg = h.store(h.setAsideArgs())
	require.Equal(t, 0, code, msg)
	assert.NoFileExists(t, filepath.Join(h.stateDir, journal.StoreFile))
	archives, err := filepath.Glob(filepath.Join(h.stateDir, setaside.ArchiveRoot, "*", journal.StoreFile))
	require.NoError(t, err)
	require.Len(t, archives, 1)
	assert.Contains(t, msg, filepath.Dir(archives[0]), "the output names the archive")
	assert.Contains(t, msg, "enroll install --replace", "and what comes next")
	assert.Contains(t, msg, "pool adopt")

	code, msg = h.run(h.installArgs(h.csr, h.cert, "--replace"))
	require.Equal(t, 0, code, msg)
	assert.FileExists(t, crt)
	code, msg = h.store(h.setAsideArgs())
	require.Equal(t, 0, code, msg)
	assert.Contains(t, msg, "nothing left to do")
}

// install runs enroll install's work for its error.
func (h *quarantinedHost) install(replace bool) error {
	cfg := &config.Config{StateDir: h.stateDir, SignerSocket: h.socket, SignerUser: self(), SignerKeyFile: h.keyFile}
	_, err := installCertificate(cfg, h.csr, h.cert, h.uris, replace, h.deps)
	return err
}

// TestStoreSetAsideRefusals: a refusal of the host checks, of the certificate
// or of the VM scope leaves the store where it is, a dry run too.
func TestStoreSetAsideRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(h *quarantinedHost) []string
		want string
	}{
		"a VM runs": {func(h *quarantinedHost) []string { h.scope = errors.New("a VM lives"); return h.setAsideArgs() }, "a VM lives"},
		"root": {func(h *quarantinedHost) []string {
			h.probe.Edit(func(f *hostchecktest.Fake) { f.UID = 0 })
			return h.setAsideArgs()
		}, "runs as root"},
		"another cgroup namespace": {func(h *quarantinedHost) []string {
			h.probe.Edit(func(f *hostchecktest.Fake) { f.Namespaces["cgroup"] = 1 })
			return h.setAsideArgs()
		}, "cgroup"},
		"no cgroup v2": {func(h *quarantinedHost) []string {
			h.probe.Edit(func(f *hostchecktest.Fake) { f.Mounts = f.Mounts[:1] })
			return h.setAsideArgs()
		}, "cgroup"},
		"state in memory": {func(h *quarantinedHost) []string {
			h.notPersistent(h.stateDir, hostcheck.Mount{FSType: "tmpfs", Source: "tmpfs"})
			return h.setAsideArgs()
		}, "persistent"},
		"another host's state": {func(h *quarantinedHost) []string {
			h.probe.Edit(func(f *hostchecktest.Fake) {
				f.Content[filepath.Join(h.stateDir, hostcheck.HostMarkerFile)] = []byte("spiffe://other")
			})
			return h.setAsideArgs()
		}, "names another host"},
		"a certificate of another CA": {func(h *quarantinedHost) []string {
			csr, err := os.ReadFile(h.csr)
			require.NoError(t, err)
			h.cert = filepath.Join(h.workDir, "foreign.pem")
			require.NoError(t, os.WriteFile(h.cert, hostidentitytest.NewCA(t).Issue(t, csr, hostidentitytest.IssueOptions{}), 0o600))
			return h.setAsideArgs()
		}, "certificate refused"},
		"a certificate in the state directory": {func(h *quarantinedHost) []string {
			b, err := os.ReadFile(h.cert)
			require.NoError(t, err)
			h.cert = filepath.Join(h.stateDir, "new.pem")
			require.NoError(t, os.WriteFile(h.cert, b, 0o600))
			return h.setAsideArgs()
		}, "put it elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newQuarantinedHost(t)
			args := tc.edit(h)
			for _, a := range [][]string{append(args[:len(args):len(args)], "--dry-run"), args} {
				code, msg := h.store(a)
				assert.Equal(t, 1, code, msg)
				assert.Contains(t, msg, tc.want)
			}
			assert.FileExists(t, filepath.Join(h.stateDir, journal.StoreFile))
			assert.NoDirExists(t, filepath.Join(h.stateDir, setaside.ArchiveRoot))
		})
	}
}

func TestStoreUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	run := func(args ...string) int {
		return storeWith(args, logr.Discard(), &stdout, &stderr, realEnrollDeps(), func() error { return nil })
	}
	assert.Equal(t, 2, run())
	assert.Equal(t, 2, run("release"), "there is no command that lifts a quarantine")
	assert.Equal(t, 0, run("help"))
	assert.Equal(t, 2, run("set-aside"), "the certificate is required")
	assert.Equal(t, 2, run("set-aside", "--csr=a", "--certificate=b", "--uri=c", "extra"))
	assert.True(t, strings.Contains(stdout.String(), "never lifted in place"))
}
