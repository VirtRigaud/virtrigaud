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

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Step deadlines of the storage plans: a Create's covers the image download
// (the cache's own total timeout for its size cap), a copy of that size at
// the degraded copy rate, and a margin; a Delete's covers the kill and the
// removal.
const (
	storageCopyBytesPerSecond = 50 << 20
	storageCreateMargin       = 5 * time.Minute
	storageDeleteDeadline     = 15 * time.Minute
	// storageMaintEvery is the period of the cache eviction, the trash
	// collection and the deep scrub.
	storageMaintEvery = time.Hour
)

// storageExecutor is an executor that runs on the agent's local storage (the
// fakestorage and cloudhypervisor executors): the agent attaches its
// bindings and its store to it before the operation store's recovery.
type storageExecutor interface {
	config.Executor
	AttachStorage(m *binding.Manager, j *journal.Store) error
}

// vmmExecutor is a storage executor whose VMs are real processes started
// through the host helpers (the cloudhypervisor executor): it needs their
// VMM implementation, and its bindings the real fence.
type vmmExecutor interface {
	AttachVMM(v chexec.VMM) error
}

// residueLeavesExecutor is an executor whose residue scan lists the VM
// scope's leaves (the cloudhypervisor executor).
type residueLeavesExecutor interface {
	AttachResidueLeaves(l chexec.LeafLister)
}

// maintainer is an executor with a background maintenance loop (the
// cloudhypervisor executor's serial output trim), run until the storage
// closes.
type maintainer interface {
	RunMaintenance(ctx context.Context)
}

// tempSweeper is an executor that removes, once at start, the temporary
// files a crash left in its state directory (the cloudhypervisor executor).
type tempSweeper interface {
	SweepTemps() (int, error)
}

// sweepExecutorTemps runs the executor's start-up sweep, when it has one. It
// runs with the state directory locked and before the operation store's
// recovery, so no step writes meanwhile. A failure is logged and does not
// stop the start: what is left is swept at the next start, and nothing ever
// reads a temporary name.
func sweepExecutorTemps(exec storageExecutor, log logr.Logger) {
	sw, ok := exec.(tempSweeper)
	if !ok {
		return
	}
	n, err := sw.SweepTemps()
	if err != nil {
		log.Error(err, "the executor's temporary files were not all removed; the rest are removed at the next start", "removed", n)
		return
	}
	if n > 0 {
		log.Info("removed temporary files a crash left in the executor's state directory", "removed", n)
	}
}

// newCHVMM returns the cloudhypervisor executor's VMM implementation over
// the host helpers: the vmm helper's VM leaves and VMM spawns, the VMM scan,
// and the real fence f for the leaf's emptiness and its confirmed kills.
// A VMM is spawned only onto the default pool, through the VM scope's spawn
// gate (the scope watcher's, once it runs).
var newCHVMM = func(h *hostHelpers, f *vmmfence.Scope, sc *config.StorageConfig) (chexec.VMM, error) {
	if h == nil || f == nil || sc == nil {
		return nil, chexec.ErrNoVMM
	}
	if err := checkCHFirmware(sc); err != nil {
		return nil, err
	}
	ch, ok := h.vmm.(chHelper)
	if !ok {
		return nil, fmt.Errorf("%w: the vmm helper cannot create VM leaves or spawn VMMs", chexec.ErrNoVMM)
	}
	mounts := map[string]string{}
	for _, p := range sc.Pools {
		mounts[p.Name] = p.Path
	}
	gate := func() helper.PoolGate {
		if h.watcher == nil {
			return nil
		}
		return spawnGate{w: h.watcher, mounts: mounts}
	}
	return newCHVMMOver(ch, f, gate, sc.DefaultPool)
}

// checkCHFirmware refuses a cloudhypervisor executor whose firmware is not
// the launcher profile's firmware path: the launcher verifies that file and
// Landlock lets the VMM read no other, so a vm.create naming another would
// only fail at boot.
func checkCHFirmware(sc *config.StorageConfig) error {
	if guard.Off(guard.CHFirmwareProfilePath) {
		return nil
	}
	if sc.CloudHypervisor == nil || sc.CloudHypervisor.Firmware != profile.CloudHypervisorFirmwarePath {
		return fmt.Errorf("cloudHypervisor.firmware must be %s, the launcher profile's firmware", profile.CloudHypervisorFirmwarePath)
	}
	return nil
}

// agentStorage is the local storage of a development agent that runs a
// storage executor: the pools, the image cache and the disk bindings,
// started in the recovery order (after continuity, before the operation
// store's recovery), with the pool administration socket, the maintenance
// loop and the storage compaction. Nil (any other executor) does nothing.
type agentStorage struct {
	d     *daemon
	sc    *config.StorageConfig
	exec  storageExecutor
	fence vmmfence.Fence
	// helpers are the identified host helpers (--dev-host-helper=storage),
	// nil otherwise.
	helpers *hostHelpers
	// netAttached is set once the executor has its network backend.
	netAttached bool
	// netIDs records the interface indexes of the physical networks'
	// bridges as the agent attached to them (nil: none is checked).
	netIDs *bridgeIdentities
	// netCaps reports the anti-spoofing capabilities the net helper
	// enforces now (set with the network backend).
	netCaps func(context.Context) []string
	// netAllows reports whether the net helper's configuration allows an
	// access VLAN on a bridge (nil: none).
	netAllows func(bridge string, vlan uint16) bool
	// netAllowNet is the network section the allow-list is read from (the
	// helper configuration the agent adopted: see refreshNetAllows), and
	// netAllowDigest the digest of that configuration (nil: none is
	// adopted, no access VLAN is listed). The digest is touched by the
	// network report's goroutine only (after attach).
	netAllowNet    atomic.Pointer[hsconfig.Network]
	netAllowDigest []byte
	// netLiveCaps reports the anti-spoofing capabilities from the net
	// helper's latest TAP_LIST answer, without waiting (set with the
	// network backend).
	netLiveCaps func() []string
	// killHelpersAtStart is set when preAttest ran before the scope
	// watcher: start kills the orphan helpers after its first pass.
	killHelpersAtStart bool

	locks    *fsx.Root
	pools    *pool.Manager
	cache    *cache.Cache
	bindings *binding.Manager
	// pressure collects the pools whose create was refused for want of
	// space, for a prompt, bounded eviction pass (maintain).
	pressure *spacePressure

	stop      context.CancelFunc
	adminDone chan struct{}
	maintDone chan struct{}
	// execDone ends with the executor's maintenance loop (nil: none).
	execDone chan struct{}
	admin    *pool.AdminServer

	// reporter keeps the storage report's snapshot, set once the storage
	// is started and cleared when it is closed.
	reporter   atomic.Pointer[storageReporter]
	reportDone chan struct{}

	// netReport keeps the network report's snapshot, set once the network
	// is attached and cleared when the storage is closed.
	netReport     atomic.Pointer[netReports]
	netReportDone chan struct{}

	// residue keeps the residue snapshots of an executor that scans its
	// residue, set once the storage is started and cleared when it is
	// closed.
	residue     atomic.Pointer[residueCollector]
	residueDone chan struct{}
}

// newStorage returns the agent's storage when its executor is a storage
// executor, nil otherwise.
func (d *daemon) newStorage(helpers *hostHelpers) (*agentStorage, error) {
	exec, ok := d.o.Executor.(storageExecutor)
	if !ok {
		return nil, nil
	}
	sc, err := d.o.Config.LoadStorageConfig()
	if err != nil {
		return nil, err
	}
	fence, err := storageFence(d.o.Config.Executor, exec, helpers, sc)
	if err != nil {
		return nil, err
	}
	d.attachOutputs(exec)
	return &agentStorage{d: d, sc: sc, exec: exec, fence: fence, helpers: helpers}, nil
}

// outputExecutor is an executor whose VMs' output pipes outlive an agent
// restart in systemd's file descriptor store (the cloudhypervisor executor).
type outputExecutor interface {
	AttachOutputs(store chexec.OutputStore, held []chexec.HeldOutput, log logr.Logger) (kept, dropped int)
}

// attachOutputs gives an output executor the file descriptor store (the
// notifier, when it is one) and the descriptors systemd gave back; the
// executor takes its VMs' pipes and closes and drops the rest. Without a
// store, the pipes live only in the agent: a restart ends a running VMM's
// output (its writes then fail with EPIPE).
func (d *daemon) attachOutputs(exec any) {
	ox, ok := exec.(outputExecutor)
	if !ok {
		return
	}
	store, _ := d.notifier.(chexec.OutputStore)
	held := make([]chexec.HeldOutput, 0, len(d.o.HeldFDs))
	for _, h := range d.o.HeldFDs {
		held = append(held, chexec.HeldOutput{Name: h.Name, File: h.File})
	}
	d.o.HeldFDs = nil
	kept, dropped := ox.AttachOutputs(store, held, d.log)
	d.log.Info("VM output pipes", "fdStore", store != nil, "kept", kept, "dropped", dropped)
}

// storageFence returns the fence of the bindings of executor name: the
// development fence for an executor of fake VMs (it serves only the
// fakestorage executor), and for an executor of real VMMs the real fence
// over the host helpers' VM scope, once its VMM implementation is attached.
// It refuses an executor of real VMMs without the host helpers or without a
// VMM implementation: such an executor never runs on a fence that cannot
// see its VMMs, nor without its VMMs.
func storageFence(name string, exec storageExecutor, helpers *hostHelpers, sc *config.StorageConfig) (vmmfence.Fence, error) {
	vx, real := exec.(vmmExecutor)
	if !real {
		return vmmfence.NewDev(name)
	}
	if helpers == nil || helpers.vmm == nil {
		return nil, fmt.Errorf("the %s executor needs the host helpers (--%s=%s)", name, config.FlagDevHostHelper, config.HostHelperStorage)
	}
	f, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: helpers.vmm, Source: watcherSource{h: helpers}})
	if err != nil {
		return nil, err
	}
	v, err := newCHVMM(helpers, f, sc)
	if err != nil {
		return nil, fmt.Errorf("the %s executor's VMM: %w", name, err)
	}
	if err := vx.AttachVMM(v); err != nil {
		return nil, fmt.Errorf("the %s executor's VMM: %w", name, err)
	}
	// The residue scan lists the VM scope's leaves from the same verified
	// scope the fence reads.
	if rx, ok := exec.(residueLeavesExecutor); ok {
		rx.AttachResidueLeaves(f)
	}
	return f, nil
}

// watcherSource is the VM scope watcher's verified scope, read when the
// fence asks: the watcher starts with the storage, after the fence is
// built. Before it exists, no scope is verified.
type watcherSource struct{ h *hostHelpers }

// VerifiedScope implements vmmfence.ScopeSource.
func (w watcherSource) VerifiedScope() (uint64, bool) {
	if w.h == nil || w.h.watcher == nil {
		return 0, false
	}
	return w.h.watcher.VerifiedScope()
}

// journalOptions adds the storage buckets and schema to the store's options.
func (s *agentStorage) journalOptions(o journal.Options) journal.Options {
	if s == nil {
		return o
	}
	return storage.JournalOptions(o)
}

// beforeDiscard is the operation store's discard hook: a retired enrolment's
// held storage operations are folded into their bindings first.
func (s *agentStorage) beforeDiscard(journalOf func() *journal.Store) func(ctx context.Context, enrolmentID []byte) error {
	if s == nil {
		return nil
	}
	return storage.BeforeDiscard(journalOf, storage.FoldOptions{Referenced: s.referenced})
}

// stepDeadlines returns the per-kind step deadlines with the storage plans'
// defaults for the kinds the caller did not set.
func (s *agentStorage) stepDeadlines(set map[providerv1.OperationKind]time.Duration) map[providerv1.OperationKind]time.Duration {
	if s == nil {
		return set
	}
	out := map[providerv1.OperationKind]time.Duration{}
	for k, v := range set {
		out[k] = v
	}
	maxBytes := s.sc.MaxImageBytes
	if maxBytes == 0 {
		maxBytes = cache.DefaultMaxImageBytes
	}
	create := cache.DefaultTotalTimeout(maxBytes) + time.Duration(maxBytes/storageCopyBytesPerSecond)*time.Second + storageCreateMargin
	if _, ok := out[providerv1.OperationKind_OPERATION_KIND_CREATE]; !ok {
		out[providerv1.OperationKind_OPERATION_KIND_CREATE] = create
	}
	if _, ok := out[providerv1.OperationKind_OPERATION_KIND_DELETE]; !ok {
		out[providerv1.OperationKind_OPERATION_KIND_DELETE] = storageDeleteDeadline
	}
	return out
}

// preAttest kills every helper leaf before the store is attested: it needs
// no commit, so orphan helpers stop even while the host waits for the
// manager.
//
// Over the host helpers the real fence acts only on the VM scope the scope
// watcher verified, and the watcher's first pass runs when the storage
// starts (start): asked before it, the fence waited its whole scope wait
// and answered unknown ("the VM scope is not verified") on every start, and
// no orphan helper was killed. The kill then runs in start instead, right
// after the watcher's first pass and before anything there can start a
// helper.
func (s *agentStorage) preAttest(ctx context.Context) {
	if s == nil {
		return
	}
	if s.helpers != nil && s.helpers.watcher == nil {
		s.killHelpersAtStart = true
		s.d.log.Info("orphan storage helpers are killed once the VM scope is verified, when the storage starts")
		return
	}
	s.killOrphanHelpers(ctx)
}

// killOrphanHelpers kills every helper leaf and waits until each is empty.
func (s *agentStorage) killOrphanHelpers(ctx context.Context) {
	if err := s.fence.KillHelpers(ctx, nil); err != nil {
		s.d.log.Error(err, "the orphan storage helpers could not be killed")
	}
}

// fenceEvidence is the pool layer's adoption evidence from the fence.
type fenceEvidence struct{ f vmmfence.Fence }

func (e fenceEvidence) ScopeQuiet(context.Context) (bool, error) { return true, nil }

func (e fenceEvidence) LeafEmpty(ctx context.Context, vmUID string) (bool, error) {
	return e.f.Absent(ctx, vmUID)
}

// ensureLockFile creates the binding lock file under the state directory
// once; it is never unlinked.
func ensureLockFile(stateDir string) error {
	dir := filepath.Join(stateDir, "locks")
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fd, err := unix.Open(filepath.Join(stateDir, binding.DefaultLockFile), unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// start opens the pools (their start-up checks and epoch rule), the image
// cache and the bindings, attaches the executor, and runs the storage
// recovery of every pool whose checks passed (the cache's, then the
// bindings'), then marks recovery done. It runs after continuity is
// established and before the operation store's recovery, which then reads
// the storage outcomes. The administration socket and the maintenance loop
// start afterwards.
func (s *agentStorage) start(ctx context.Context, st *opstore.Store) error {
	if s == nil {
		return nil
	}
	d := s.d
	log := d.log.WithName("storage")
	j := st.Journal()
	var cfgs []pool.Config
	for _, p := range s.sc.Pools {
		cfgs = append(cfgs, pool.Config{Name: p.Name, Path: p.Path})
	}
	profile := pool.Profile(s.sc.Profile)
	// The host helpers (--dev-host-helper=storage): the scope watcher's
	// first pass runs now, after every helper identified; the filesystem
	// helper sets the bindings' project quotas and labels.
	hooks, err := s.helpers.storageHooks(s.sc, os.Geteuid())
	if err != nil {
		return fmt.Errorf("the host helpers' storage wiring: %w", err)
	}
	if err := s.helpers.startWatcher(ctx, j); err != nil {
		return fmt.Errorf("the VM scope watcher: %w", err)
	}
	if s.killHelpersAtStart {
		s.killHelpersAtStart = false
		s.killOrphanHelpers(ctx)
	}
	pm, err := pool.Open(ctx, pool.Options{Journal: j, Pools: cfgs, Profile: profile, Evidence: fenceEvidence{f: s.fence},
		QuotasApplied: hooks.quota != nil,
		StateDir:      d.o.Config.StateDir, Log: log.WithName("pool"),
		Audit: func(ev pool.AuditEvent) {
			log.Info("pool audit", "event", ev.Event, "pool", ev.Pool, "result", ev.Result, "reason", string(ev.Reason), "detail", ev.Detail)
		}})
	if err != nil {
		return fmt.Errorf("open the storage pools: %w", err)
	}
	s.pools = pm
	// The qcow2 converter (--dev-host-helper=storage only): built after the
	// scope watcher's first pass, with the real spawn gate.
	conv, err := s.converter()
	if err != nil {
		return fmt.Errorf("the image converter: %w", err)
	}
	var srcs []cache.Source
	for _, is := range s.sc.ImageSources {
		srcs = append(srcs, cache.Source{ID: is.ID, Scheme: is.Scheme, Host: is.Host, Port: is.Port, PathPrefix: is.PathPrefix, AllowedCIDRs: is.AllowedCIDRs})
	}
	allow, err := cache.NewAllowList(srcs)
	if err != nil {
		return fmt.Errorf("the image source allow-list: %w", err)
	}
	if s.cache, err = cache.Open(ctx, cache.Options{Journal: j, Pools: pm, Fetcher: cache.NewFetcher(cache.FetchOptions{Allow: allow, MaxBytes: s.sc.MaxImageBytes}),
		Converter: conv, MaxVirtualBytes: s.sc.MaxVirtualBytes, AgentUID: -1, Log: log.WithName("cache"),
		Audit: func(ev cache.AuditEvent) {
			log.Info("cache audit", "event", ev.Event, "pool", ev.Pool, "op", ev.Op, "digest", ev.Digest, "source", ev.Source, "reason", ev.Reason)
		}}); err != nil {
		return fmt.Errorf("open the image cache: %w", err)
	}
	if err := ensureLockFile(d.o.Config.StateDir); err != nil {
		return fmt.Errorf("the binding lock file: %w", err)
	}
	if s.locks, err = fsx.OpenRoot(d.o.Config.StateDir, fsx.Options{}); err != nil {
		return fmt.Errorf("open the state directory: %w", err)
	}
	var labeler fsx.Labeler
	if hooks.labeler != nil {
		labeler = hooks.labeler
	}
	s.pressure = newSpacePressure(storageSpaceEvictEvery)
	if s.bindings, err = binding.Open(ctx, binding.Options{Journal: j, OnInsufficientSpace: s.pressure.note, Pools: pm, Images: s.cache, Fence: s.fence, Locks: s.locks,
		AgentUID: -1, Log: log.WithName("bindings"),
		Quota: hooks.quota, ProjectIDs: hooks.projects, QuotaMaxBytes: hooks.maxBytes, RequireQuota: requireQuota(s.sc), Labeler: labeler, LabelFor: hooks.labelFor,
		Audit: func(ev binding.AuditEvent) {
			log.Info("binding audit", "event", ev.Event, "pool", ev.Pool, "vm", ev.VM, "binding", ev.Binding, "op", ev.Op, "reason", ev.Reason)
		}}); err != nil {
		return fmt.Errorf("open the disk bindings: %w", err)
	}
	if err := s.exec.AttachStorage(s.bindings, j); err != nil {
		return fmt.Errorf("attach the storage to the executor: %w", err)
	}
	// The store is open (the state directory locked) and no step has run.
	sweepExecutorTemps(s.exec, log.WithName("executor"))
	if err := s.attachNetwork(ctx, log.WithName("network")); err != nil {
		return fmt.Errorf("the VM network: %w", err)
	}
	pm.SetGrowResumer(s.bindings.ResumeGrow)
	for _, ps := range pm.Status() {
		if ps.Reason != pool.ReasonRecovering {
			log.Info("storage pool not ready; its bindings are held", "pool", ps.Name, "reason", string(ps.Reason), "detail", ps.Detail)
			continue
		}
		if err := recoverPool(ctx, pm, s.cache, s.cache, s.bindings, ps.Name); err != nil {
			log.Error(err, "storage recovery failed; the pool stays not ready and recovery is retried", "pool", ps.Name)
		}
	}
	pm.RecoveryDone()
	// The network's recovery, before the operation store's: no step of a
	// VM runs while its NICs are reconciled.
	s.reconcileNetwork(ctx, log.WithName("network"))
	sctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.stop = stop
	rep := newStorageReporter(s.sc, pm, s.cache, j, time.Now, log.WithName("report"))
	rep.changes = pm.StatusChanges()
	rep.refresh(sctx)
	s.reporter.Store(rep)
	s.reportDone = make(chan struct{})
	go func() {
		defer close(s.reportDone)
		rep.run(sctx)
	}()
	s.startNetReport(sctx, log.WithName("network"))
	s.startResidue(sctx, st, log.WithName("residue"))
	socket := s.sc.AdminSocket
	if socket == "" {
		socket = pool.DefaultAdminSocket
	}
	if adm, err := pm.ListenAdmin(socket); err != nil {
		log.Error(err, "the pool administration socket is not available")
	} else {
		s.admin = adm
		s.adminDone = make(chan struct{})
		go func() {
			defer close(s.adminDone)
			_ = adm.Serve(sctx)
		}()
	}
	s.maintDone = make(chan struct{})
	go func() {
		defer close(s.maintDone)
		s.maintain(sctx)
	}()
	if m, ok := s.exec.(maintainer); ok {
		s.execDone = make(chan struct{})
		go func() {
			defer close(s.execDone)
			m.RunMaintenance(sctx)
		}()
	}
	return nil
}

// poolRecovery is what recoverPool needs from the pool layer; *pool.Manager
// satisfies it.
type poolRecovery interface {
	MarkRecoveryFailed(name, detail string)
	MarkRecovered(name string)
	VerifyPass(name string) (uint64, bool)
	FinishVerifyPass(ctx context.Context, name string, request uint64) error
}

// passScrubber is the image cache's deep scrub of a verification pass;
// *cache.Cache satisfies it.
type passScrubber interface {
	PassScrub(ctx context.Context, pool string) (cache.ScrubResult, error)
}

// recoverer is a storage layer's start-up recovery of one pool.
type recoverer interface {
	Recover(ctx context.Context, pool string) error
}

// recoverAgain is the bindings' runtime recovery of a pool whose recovery
// failed (it kills only that pool's helpers).
type recoverAgain struct{ b *binding.Manager }

func (r recoverAgain) Recover(ctx context.Context, pool string) error {
	return r.b.RecoverAgain(ctx, pool)
}

// Details of a failed pool recovery.
const (
	recoveryFailedCache    = "image_cache"
	recoveryFailedBindings = "bindings"
	recoveryFailedScrub    = "verify_pass_scrub"
	recoveryFailedPass     = "verify_pass"
)

// recoverPool runs the image cache's recovery of the pool, then the
// bindings'. When either fails, or the bindings' recovery leaves an
// operation it could not resolve (it returns an error), the pool is kept not
// ready (RECOVERY_FAILED) and the error returned; nothing runs on it until a
// later recovery succeeds. A recovery that succeeds on a pool that had
// failed makes it ready again.
//
// When the pool owes a verification pass (an acknowledged fsync fault, a
// re-registration), the recovery is the pass: the bindings' recovery
// verifies every binding held for reverification again (releasing those
// that verify), then every cache entry is deep-scrubbed, and only then is
// the request the pass started under ended, so that the pool may become
// ready. A pass that fails anywhere keeps the pool not ready and runs again.
func recoverPool(ctx context.Context, pm poolRecovery, cache recoverer, scrub passScrubber, bindings recoverer, name string) error {
	fail := func(detail string, err error) error {
		if !guard.Off(guard.StorageRecoveryFailureHoldsPool) {
			pm.MarkRecoveryFailed(name, detail)
		}
		return err
	}
	request, owes := pm.VerifyPass(name)
	if err := cache.Recover(ctx, name); err != nil {
		return fail(recoveryFailedCache, fmt.Errorf("image cache recovery: %w", err))
	}
	if err := bindings.Recover(ctx, name); err != nil {
		return fail(recoveryFailedBindings, fmt.Errorf("binding recovery: %w", err))
	}
	if owes {
		if !guard.Off(guard.StorageVerifyPassScrubs) {
			if _, err := scrub.PassScrub(ctx, name); err != nil {
				return fail(recoveryFailedScrub, fmt.Errorf("verification pass scrub: %w", err))
			}
		}
		if !guard.Off(guard.StorageVerifyPassEnds) {
			if err := pm.FinishVerifyPass(ctx, name, request); err != nil {
				return fail(recoveryFailedPass, fmt.Errorf("end the verification pass: %w", err))
			}
		}
	}
	pm.MarkRecovered(name)
	return nil
}

// Retry bounds of a failed pool recovery, and of the grows held for a
// retryable reason: each runs again after storageRetryFirst, doubling up to
// storageRetryMax between attempts while it keeps failing, for as long as
// the agent runs. An operator's pool command (ack-fault, reregister,
// resume-grow) acts at once on its own.
const (
	storageRetryFirst = time.Minute
	storageRetryMax   = 30 * time.Minute
	// storageGrowRetryPass bounds one retry pass of held grows over every
	// pool.
	storageGrowRetryPass = 5 * time.Minute
)

// owesRecovery reports a pool whose recovery must run (again): it failed,
// or the pool owes a verification pass.
func owesRecovery(ps pool.Status) bool {
	return ps.Reason == pool.ReasonRecoveryFailed || (ps.VerifyPass && ps.Reason == pool.ReasonRecovering)
}

// passDue reports a pool whose verification pass runs as soon as one is
// requested: it owes a pass and its checks passed, including a pool whose
// previous pass failed or was superseded by the newer request (it does not
// wait for the recovery backoff).
func passDue(ps pool.Status) bool {
	return ps.VerifyPass && (ps.Reason == pool.ReasonRecovering || ps.Reason == pool.ReasonRecoveryFailed)
}

// readyNote is the log message after a recovery or a pass that succeeded:
// the pool may still not be ready (another pass is owed, a repair pending).
func readyNote(pm *pool.Manager, name, done string) string {
	if st, ok := pm.PoolStatus(name); ok && st.Ready {
		return done + "; the pool is ready"
	}
	return done + "; the pool is not ready yet"
}

// growRetrier is the bindings' retry of held grows; *binding.Manager
// satisfies it.
type growRetrier interface {
	RetryHeldGrows(ctx context.Context, pool string, limit int) (binding.GrowRetryResult, error)
}

// retryHeldGrows runs again, on each ready pool, at most
// binding.DefaultGrowRetryBatch grows held for a retryable reason. It
// reports whether to back off: a grow was held again, or a retry failed.
// A pass that left grows for later (the batch bound) with none held again
// does not back off.
func retryHeldGrows(ctx context.Context, pools []pool.Status, r growRetrier, log logr.Logger) bool {
	// One pass is bounded as a whole, so that the loop's eviction, trash
	// collection, scrub and recovery retries keep running.
	ctx, cancel := context.WithTimeout(ctx, storageGrowRetryPass)
	defer cancel()
	backoff := false
	for _, ps := range pools {
		if !ps.Ready || ctx.Err() != nil {
			continue
		}
		res, err := r.RetryHeldGrows(ctx, ps.Name, binding.DefaultGrowRetryBatch)
		if ctx.Err() != nil {
			log.Info("a retry pass of held grows reached its deadline; the rest waits for the next pass", "pool", ps.Name, "deadline", storageGrowRetryPass)
		}
		if err != nil && ctx.Err() == nil {
			log.Error(err, "a retry of held grows failed", "pool", ps.Name)
			backoff = true
		}
		if res.Tried > 0 {
			log.Info("held grows run again", "pool", ps.Name, "tried", res.Tried, "resolved", res.Resolved, "more", res.More)
		}
		if res.Tried > res.Resolved {
			backoff = true
		}
	}
	return backoff
}

// nextRetryWait is the wait before the next retry: doubled up to
// storageRetryMax after a pass that backs off, storageRetryFirst otherwise.
func nextRetryWait(cur time.Duration, backoff bool) time.Duration {
	if backoff {
		return min(2*cur, storageRetryMax)
	}
	return storageRetryFirst
}

// maintain evicts, collects trash and scrubs each ready pool every period,
// runs a verification pass as soon as one is requested, runs a failed pool
// recovery (or pass) again on its backoff, and runs grows held for a
// retryable reason again on their own backoff, until ctx ends.
func (s *agentStorage) maintain(ctx context.Context) {
	log := s.d.log.WithName("storage")
	t := time.NewTicker(storageMaintEvery)
	defer t.Stop()
	retryWait := storageRetryFirst
	retry := time.NewTimer(retryWait)
	defer retry.Stop()
	growWait := storageRetryFirst
	growRetry := time.NewTimer(growWait)
	defer growRetry.Stop()
	// spaceRetry fires when a pool asked for again within its period may
	// be evicted for.
	spaceRetry := time.NewTimer(time.Hour)
	spaceRetry.Stop()
	defer spaceRetry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.pressure.wake:
			s.evictUnderPressure(ctx, log, spaceRetry)
			continue
		case <-spaceRetry.C:
			s.evictUnderPressure(ctx, log, spaceRetry)
			continue
		case <-s.pools.VerifyWake():
			for _, ps := range s.pools.Status() {
				if !passDue(ps) || ctx.Err() != nil {
					continue
				}
				if err := recoverPool(ctx, s.pools, s.cache, s.cache, recoverAgain{s.bindings}, ps.Name); err != nil {
					log.Error(err, "the verification pass failed; retried later", "pool", ps.Name, "after", retryWait)
				} else {
					log.Info(readyNote(s.pools, ps.Name, "the verification pass ended"), "pool", ps.Name)
				}
			}
			s.kickReport()
		case <-growRetry.C:
			growWait = nextRetryWait(growWait, retryHeldGrows(ctx, s.pools.Status(), s.bindings, log))
			growRetry.Reset(growWait)
			continue
		case <-retry.C:
			failed := false
			for _, ps := range s.pools.Status() {
				if !owesRecovery(ps) || ctx.Err() != nil {
					continue
				}
				if err := recoverPool(ctx, s.pools, s.cache, s.cache, recoverAgain{s.bindings}, ps.Name); err != nil {
					failed = true
					log.Error(err, "storage recovery failed again; retried later", "pool", ps.Name, "after", retryWait)
				} else {
					log.Info(readyNote(s.pools, ps.Name, "storage recovery succeeded"), "pool", ps.Name)
				}
			}
			retryWait = nextRetryWait(retryWait, failed)
			retry.Reset(retryWait)
			s.kickReport()
			continue
		case <-t.C:
		}
		for _, ps := range s.pools.Status() {
			if !ps.Ready || ctx.Err() != nil {
				continue
			}
			if _, err := s.cache.Evict(ctx, ps.Name); err != nil && ctx.Err() == nil {
				log.Error(err, "cache eviction failed", "pool", ps.Name)
			}
			if _, err := s.cache.CollectTrash(ctx, ps.Name); err != nil && ctx.Err() == nil {
				log.Error(err, "cache trash collection failed", "pool", ps.Name)
			}
			if _, err := s.bindings.CollectTrash(ctx, ps.Name); err != nil && ctx.Err() == nil {
				log.Error(err, "binding trash collection failed", "pool", ps.Name)
			}
			if _, err := s.cache.Scrub(ctx, ps.Name); err != nil && ctx.Err() == nil {
				log.Error(err, "cache scrub failed", "pool", ps.Name)
			}
		}
	}
}

// evictUnderPressure runs the eviction pass the pools whose create was
// refused for want of space ask for (at most once per period each), and
// arms retry for a pool asked for again before its period ended.
func (s *agentStorage) evictUnderPressure(ctx context.Context, log logr.Logger, retry *time.Timer) {
	now := time.Now()
	reqs := s.pressure.due(now)
	var ready []spaceRequest
	for _, r := range reqs {
		if st, ok := s.pools.PoolStatus(r.pool); ok && st.Ready {
			ready = append(ready, r)
		}
	}
	evictForSpace(ctx, s.cache, ready, log)
	if wait := s.pressure.deferred(time.Now()); wait > 0 {
		retry.Reset(wait)
	}
	s.kickReport()
}

// referenced reports whether a pool entry still carries an operation id
// (cache or bindings). It reads without the pool lock: an entry carrying a
// finished operation's id is never created after that operation's terminal,
// so a stale read can only keep a record longer, never drop one an entry
// still needs.
func (s *agentStorage) referenced(ctx context.Context, poolName string, opID []byte) (bool, error) {
	if s.cache == nil || s.bindings == nil {
		return true, nil
	}
	if ok, err := s.cache.Referenced(ctx, poolName, opID); err != nil || ok {
		return true, err
	}
	return s.bindings.Referenced(ctx, poolName, opID)
}

// compact drops the storage records nothing needs any more, after the
// operation store's own compaction.
func (s *agentStorage) compact(ctx context.Context, j *journal.Store) (int, error) {
	if s == nil || s.bindings == nil {
		return 0, nil
	}
	res, err := storage.Compact(ctx, j, storage.CompactOptions{Referenced: s.referenced})
	return res.Ops + res.Internal + res.Tombstones + res.Discarded, err
}

// close stops the administration socket and the maintenance loop, waits
// for the running storage operations to reach a durable sub-step and for the
// image cache's downloads to stop, each bounded by ctx (the unit's stop
// timeout), and closes the pools.
func (s *agentStorage) close(ctx context.Context) {
	if s == nil {
		return
	}
	log := s.d.log.WithName("storage")
	s.reporter.Store(nil)
	s.netReport.Store(nil)
	s.residue.Store(nil)
	if s.stop != nil {
		s.stop()
	}
	s.helpers.stop(ctx)
	if s.admin != nil {
		_ = s.admin.Close()
	}
	for _, ch := range []chan struct{}{s.adminDone, s.maintDone, s.reportDone, s.netReportDone, s.residueDone, s.execDone} {
		if ch == nil {
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			log.Error(ctx.Err(), "a storage background task did not stop within the drain timeout; abandoned")
		}
	}
	bounded := func(what string, fn func()) bool {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
			return true
		case <-ctx.Done():
			log.Error(ctx.Err(), what+" did not finish within the drain timeout; abandoned to the next start's recovery")
			return false
		}
	}
	closed := true
	if s.bindings != nil {
		closed = bounded("the storage operations", s.bindings.Close)
	}
	if s.cache != nil {
		closed = bounded("the image cache", s.cache.Close) && closed
	}
	if closed && s.pools != nil {
		s.pools.Close()
	}
	if s.locks != nil {
		_ = s.locks.Close()
	}
}
