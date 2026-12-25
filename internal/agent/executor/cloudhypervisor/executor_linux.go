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

package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Name is the executor's name.
const Name = "cloudhypervisor"

// Step names.
const (
	// StepPrepareStorage prepares the binding's disks and seed.
	StepPrepareStorage = executor.StepPrepareStorage
	// StepLaunch verifies the binding for a boot, spawns the VMM and
	// creates the VM (Once).
	StepLaunch = "launch"
	// StepBoot boots the VM and releases the binding lock once the VMM
	// holds its own locks; a VMM the agent lost the handle of is launched
	// again first.
	StepBoot = "boot"
	// StepWaitRunning waits, bounded, until vm.info reports Running.
	StepWaitRunning = "wait-running"
	// StepStop presses the power button and waits, bounded, for the VMM to
	// exit; a guest that does not stop in time is left to the kill.
	StepStop = "stop"
	// StepKill kills the VM's leaf (Irreversible).
	StepKill = "kill"
	// StepStorageDelete removes the binding (Irreversible).
	StepStorageDelete = "storage-delete"
	// StepForget removes the VM record, its uid claim and its runtime
	// directory.
	StepForget = "forget"
	// StepPowerOff stops the VM at once (vmm.shutdown, then a kill).
	StepPowerOff = "power-off"
	// StepReboot reboots a running VM, or boots a stopped one.
	StepReboot = "reboot"
	// StepShutdown presses the power button and waits, bounded, for the
	// VMM to exit; a guest that does not stop in time fails the step.
	StepShutdown = "shutdown"
)

// Defaults of Options.
const (
	DefaultMaxVCPUs     = 16
	DefaultMaxMemoryMiB = 64 << 10
	DefaultSocketWait   = 10 * time.Second
	DefaultBootWait     = time.Minute
	DefaultShutdownWait = time.Minute
	DefaultPowerOffWait = 10 * time.Second
	DefaultLockWait     = 10 * time.Second
	DefaultPoll         = 200 * time.Millisecond
	// DefaultSerialTrimEvery is the period of the serial output trim.
	DefaultSerialTrimEvery = time.Second
	// DefaultSpawnRetries is how many more times a launch spawns a VMM
	// whose spawn was lost to the helper (ErrHelperLost) and whose leaf was
	// then confirmed empty.
	DefaultSpawnRetries = 3
	// DefaultSpawnRetryWait bounds the whole wait of a launch for the
	// helper to answer again across its spawn retries.
	DefaultSpawnRetryWait = 30 * time.Second
	// MaxSpawnRetries bounds Options.SpawnRetries.
	MaxSpawnRetries = 10
	// MaxSpawnRetryWait bounds Options.SpawnRetryWait.
	MaxSpawnRetryWait = 2 * time.Minute
	// spawnRetryBackoffMax caps one wait between two probes of the helper;
	// the first wait is Poll, and each next one doubles.
	spawnRetryBackoffMax = 5 * time.Second

	defaultVCPUs     = 1
	defaultMemoryMiB = 1024
	minMemoryMiB     = 128
	mib              = 1 << 20
	apiDirName       = "api"
	unixNoFollow     = unix.O_NOFOLLOW
)

var (
	// ErrNotAttached is returned by a step before the agent attached the
	// storage: the step's outcome is unknown, never "not performed".
	ErrNotAttached = errors.New("cloudhypervisor: storage not attached yet")
	// ErrShutdownTimeout is a graceful shutdown the guest did not finish in
	// time.
	ErrShutdownTimeout = errors.New("cloudhypervisor: the guest did not shut down in time")
	// errRequest reports a Create request this executor cannot serve. Its
	// text never quotes request content.
	errRequest = errors.New("cloudhypervisor: create request")
)

// Options configure the executor.
type Options struct {
	// StateDir is the executor's durable directory (VM records, uid
	// claims), inside the agent's state directory.
	StateDir string
	// RuntimeDir holds each VM's runtime directory (its API socket
	// directory and its serial output), named by its VM UID.
	RuntimeDir string
	// Pool is the pool every binding is placed on.
	Pool string
	// UIDBase and UIDCount are the VM unix uid range claims are made from.
	UIDBase, UIDCount uint32
	// Firmware is the firmware every VM boots.
	Firmware string
	// MaxVCPUs and MaxMemoryMiB bound a VM's size; zero means the
	// defaults.
	MaxVCPUs     uint32
	MaxMemoryMiB uint64
	// SerialMaxBytes bounds a VM's serial output; zero means
	// DefaultSerialMaxBytes.
	SerialMaxBytes int64
	// SerialRateBytes is the rate (bytes per second) a VM's serial output
	// and its VMM log are each written at; zero means
	// DefaultSerialRateBytes.
	SerialRateBytes int64
	// The bounded waits; zero means the defaults.
	SocketWait, BootWait, ShutdownWait, PowerOffWait, LockWait, Poll time.Duration
	// SerialTrimEvery is the period of RunMaintenance's trim.
	SerialTrimEvery time.Duration
	// SpawnRetries is how many more times a launch spawns after a spawn
	// lost to the helper whose leaf was confirmed empty (zero means
	// DefaultSpawnRetries, at most MaxSpawnRetries; negative means none).
	SpawnRetries int
	// SpawnRetryWait bounds a launch's whole wait for the helper across
	// its spawn retries (zero means DefaultSpawnRetryWait, at most
	// MaxSpawnRetryWait).
	SpawnRetryWait time.Duration
	// Client bounds the API calls.
	Client ClientOptions
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&o.SocketWait, DefaultSocketWait)
	set(&o.BootWait, DefaultBootWait)
	set(&o.ShutdownWait, DefaultShutdownWait)
	set(&o.PowerOffWait, DefaultPowerOffWait)
	set(&o.LockWait, DefaultLockWait)
	set(&o.Poll, DefaultPoll)
	set(&o.SerialTrimEvery, DefaultSerialTrimEvery)
	set(&o.SpawnRetryWait, DefaultSpawnRetryWait)
	o.SpawnRetryWait = min(o.SpawnRetryWait, MaxSpawnRetryWait)
	switch {
	case o.SpawnRetries == 0:
		o.SpawnRetries = DefaultSpawnRetries
	case o.SpawnRetries < 0:
		o.SpawnRetries = 0
	}
	o.SpawnRetries = min(o.SpawnRetries, MaxSpawnRetries)
	if o.MaxVCPUs == 0 {
		o.MaxVCPUs = DefaultMaxVCPUs
	}
	if o.MaxMemoryMiB == 0 {
		o.MaxMemoryMiB = DefaultMaxMemoryMiB
	}
	if o.SerialMaxBytes <= 0 {
		o.SerialMaxBytes = DefaultSerialMaxBytes
	}
	if o.SerialRateBytes <= 0 {
		o.SerialRateBytes = DefaultSerialRateBytes
	}
}

// held is a boot handle the launch step left for the boot step.
type held struct {
	op []byte
	h  BootHandle
}

// Executor is the cloud-hypervisor executor.
type Executor struct {
	o   Options
	rec *records

	mu      sync.Mutex
	storage Storage
	j       *journal.Store
	vmm     VMM
	held    map[string]*held
	// outputs keeps the VMs' output pipes outside the agent (nil: none).
	outputs OutputStore
	// log reports the output drains' waits and ends (discards before
	// AttachOutputs).
	log logr.Logger
	// net is the network backend and physnets the host's physical
	// networks, each with its access VLAN and MTU (nil: no network;
	// AttachNetworks).
	net      Network
	physnets map[string]Physnet
	// physnetStates reports the physical networks' current state (nil:
	// unknown, so no network authorisation is realised; SetPhysnetStates).
	physnetStates func() []*providerv1.PhysnetState
	// requireAuth refuses a Create that asks for NICs, and a power-on or
	// reboot of a VM that has some, when the request carries no network
	// authorisation (SetRequireNetworkAuthorization).
	requireAuth bool
	// vmLocks are the VMs' locks: every step holds its VM's, and the
	// network reconcile takes the ones that are free.
	vmLocks vmLocks
	// stopping: StopAll began; the network reconcile does nothing more.
	stopping atomic.Bool
	// claimsReported is set while the host-level "the uid claims cannot be
	// read" state has been logged (it is logged when it begins and when it
	// ends, not at every read).
	claimsReported atomic.Bool
	// leaves reads the VM scope's leaves for the residue scan (nil: none
	// attached, so no residue scan; AttachResidueLeaves).
	leaves LeafLister
	// mutations counts the actions that may change what a residue scan
	// lists (MutationSeq).
	mutations atomic.Uint64
}

// vmLocks are per-VM locks, each dropped once nobody holds or waits for it.
type vmLocks struct {
	mu sync.Mutex
	m  map[string]*vmLock
	// steps counts the locks given back: a change means a step may have
	// changed a VM's network since it was read.
	steps atomic.Uint64
}

// vmLock is one VM's lock: a token in a channel of one, so a wait for it
// ends with its context.
type vmLock struct {
	ch   chan struct{}
	refs int
}

// acquire takes vm's lock, waiting for it until ctx ends, or only when it
// is free (try); ok is false when try found it held or ctx ended first.
// release gives it back.
func (l *vmLocks) acquire(ctx context.Context, vm string, try bool) (release func(), ok bool) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*vmLock{}
	}
	x := l.m[vm]
	if x == nil {
		x = &vmLock{ch: make(chan struct{}, 1)}
		l.m[vm] = x
	}
	x.refs++
	l.mu.Unlock()
	drop := func() {
		l.mu.Lock()
		x.refs--
		if x.refs == 0 {
			delete(l.m, vm)
		}
		l.mu.Unlock()
	}
	if try {
		select {
		case x.ch <- struct{}{}:
		default:
			drop()
			return nil, false
		}
	} else {
		// A free lock is taken even after ctx ended (a step past its
		// deadline still cleans up); only the wait ends with ctx.
		select {
		case x.ch <- struct{}{}:
		default:
			select {
			case x.ch <- struct{}{}:
			case <-ctx.Done():
				drop()
				return nil, false
			}
		}
	}
	return func() { <-x.ch; l.steps.Add(1); drop() }, true
}

var (
	_ executor.Executor            = (*Executor)(nil)
	_ executor.Stopper             = (*Executor)(nil)
	_ executor.Describer           = (*Executor)(nil)
	_ executor.RequestOptional     = (*Executor)(nil)
	_ executor.StepRequestOptional = (*Executor)(nil)
	_ executor.TraceScanner        = (*Executor)(nil)
)

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }

// New returns the executor. It performs no step until the agent attached
// its storage (Attach or AttachStorage) and its VMM (AttachVMM).
func New(o Options) (*Executor, error) {
	o.defaults()
	switch {
	case !cleanAbs(o.StateDir) || !cleanAbs(o.RuntimeDir):
		return nil, errors.New("cloudhypervisor: the state and runtime directories must be clean absolute paths")
	case checkSocketPath(filepath.Join(o.RuntimeDir, strings.Repeat("v", 36), apiDirName, APISocketName)) != nil:
		return nil, errors.New("cloudhypervisor: the runtime directory is too long for a VM's API socket path")
	case !cleanAbs(o.Firmware):
		return nil, errors.New("cloudhypervisor: the firmware must be a clean absolute path")
	case o.Pool == "" || o.UIDCount == 0 || o.UIDBase == 0 || uint64(o.UIDBase)+uint64(o.UIDCount) > 1<<32-2:
		return nil, errors.New("cloudhypervisor: a pool and a non-empty VM uid range above 0 are required")
	}
	if euid := uint64(os.Geteuid()); euid >= uint64(o.UIDBase) && euid < uint64(o.UIDBase)+uint64(o.UIDCount) {
		return nil, errors.New("cloudhypervisor: the agent's uid is inside the VM uid range: a VMM must never run as the agent")
	}
	if err := checkFirmware(o.Firmware); err != nil {
		return nil, err
	}
	if err := checkParents(filepath.Dir(o.Firmware)); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the firmware: %w", err)
	}
	if err := checkParents(filepath.Dir(o.RuntimeDir)); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the runtime directory: %w", err)
	}
	if err := ownDir(o.RuntimeDir); err != nil {
		return nil, err
	}
	rec, err := newRecords(o.StateDir, o.UIDBase, o.UIDCount)
	if err != nil {
		return nil, err
	}
	return &Executor{o: o, rec: rec, held: map[string]*held{}}, nil
}

// checkParents checks dir and every directory above it, up to /, both as
// written and with its symbolic links resolved: each must be owned by root
// or the agent, and each directory not writable by group or others (a
// symbolic link's own mode means nothing; its directory is checked). No one
// else can then replace anything below them.
func checkParents(dir string) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	euid := uint32(os.Geteuid()) // #nosec G115 -- an euid fits
	for _, start := range []string{dir, real} {
		for p := start; ; p = filepath.Dir(p) {
			var st unix.Stat_t
			if err := unix.Lstat(p, &st); err != nil {
				return fmt.Errorf("stat %s: %w", p, err)
			}
			owned := st.Uid == 0 || st.Uid == euid
			kind := st.Mode & unix.S_IFMT
			if (!owned || (kind != unix.S_IFLNK && (kind != unix.S_IFDIR || st.Mode&0o022 != 0))) && !guard.Off(guard.CHPathParentsPrivate) {
				return fmt.Errorf("%s must be a directory owned by root or the agent and not writable by group or others", p)
			}
			if p == "/" {
				break
			}
		}
	}
	return nil
}

// checkFirmware refuses a firmware that is not a regular file owned by root
// and writable by no one else: every VM boots it.
func checkFirmware(path string) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("cloudhypervisor: the firmware: %w", err)
	}
	if (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Mode&0o022 != 0) && !guard.Off(guard.CHFirmwareRootOwned) {
		return errors.New("cloudhypervisor: the firmware must be a regular file owned by root and not writable by group or others")
	}
	return nil
}

// Attach gives the executor the storage and the store it reads step
// references from. The agent calls it after it opened the storage, before
// the operation store's recovery.
func (e *Executor) Attach(s Storage, j *journal.Store) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.storage, e.j = s, j
}

// SweepTemps removes the temporary files a crash left in the executor's
// state directory (a VM record's "<vm>.json.tmp", a uid claim's
// ".claim-<vm>"); it never removes a VM record or a uid claim. The agent
// calls it once, with its state directory locked (the operation store is
// open), before the operation store's recovery: no step runs before, so no
// write is in progress. It returns how many files it removed.
func (e *Executor) SweepTemps() (int, error) {
	return e.rec.sweepTemps()
}

// AttachStorage is Attach with the agent's bindings.
func (e *Executor) AttachStorage(m *binding.Manager, j *journal.Store) error {
	if m == nil || j == nil {
		return errors.New("cloudhypervisor: the bindings and the store are required")
	}
	e.Attach(ManagerStorage(m), j)
	return nil
}

// AttachVMM gives the executor its VMM implementation. A nil one is
// refused: the executor never runs without one.
func (e *Executor) AttachVMM(v VMM) error {
	if v == nil && !guard.Off(guard.CHVMMRequired) {
		return ErrNoVMM
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vmm = v
	return nil
}

// attached returns the storage, the store and the VMM; it refuses before
// the agent attached all three.
func (e *Executor) attached() (Storage, *journal.Store, VMM, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vmm == nil && !guard.Off(guard.CHVMMRequired) {
		return nil, nil, nil, ErrNoVMM
	}
	if e.storage == nil || e.j == nil {
		return nil, nil, nil, ErrNotAttached
	}
	return e.storage, e.j, e.vmm, nil
}

// vmmOnly returns the VMM; it refuses before the agent attached one.
func (e *Executor) vmmOnly() (VMM, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vmm == nil && !guard.Off(guard.CHVMMRequired) {
		return nil, ErrNoVMM
	}
	return e.vmm, nil
}

// takeHeld removes and returns vm's boot handle, if any.
func (e *Executor) takeHeld(vm string) *held {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.held[vm]
	delete(e.held, vm)
	return h
}

// hasHeld reports whether vm has a kept boot handle.
func (e *Executor) hasHeld(vm string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.held[vm] != nil
}

// putHeld keeps h as vm's boot handle.
func (e *Executor) putHeld(vm string, h *held) {
	if h == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held[vm] = h
}

// Plan implements executor.Executor.
func (e *Executor) Plan(kind providerv1.OperationKind) ([]executor.Step, error) {
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE:
		return []executor.Step{{Name: StepPrepareStorage}, {Name: StepLaunch, Once: true}, {Name: StepBoot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_DELETE:
		return []executor.Step{{Name: StepStop}, {Name: StepKill, Irreversible: true}, {Name: StepStorageDelete, Irreversible: true}, {Name: StepForget}}, nil
	case providerv1.OperationKind_OPERATION_KIND_POWER_ON:
		return []executor.Step{{Name: StepBoot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_POWER_OFF:
		return []executor.Step{{Name: StepPowerOff}}, nil
	case providerv1.OperationKind_OPERATION_KIND_REBOOT:
		return []executor.Step{{Name: StepReboot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_SHUTDOWN_GRACEFUL:
		return []executor.Step{{Name: StepShutdown}}, nil
	}
	return nil, fmt.Errorf("%s: %w", kind, executor.ErrUnsupportedKind)
}

// RunsWithoutRequest implements executor.RequestOptional: a Create needs its
// image, seed and size; every other kind runs from the VM record alone.
func (e *Executor) RunsWithoutRequest(kind providerv1.OperationKind) bool {
	return kind != providerv1.OperationKind_OPERATION_KIND_CREATE
}

// StepRunsWithoutRequest implements executor.StepRequestOptional: of a
// Create, the storage preparation and the launch read the request (the
// image, seed and shape); the boot and the wait read the VM record alone.
func (e *Executor) StepRunsWithoutRequest(kind providerv1.OperationKind, step string) bool {
	if kind != providerv1.OperationKind_OPERATION_KIND_CREATE {
		return true
	}
	return step == StepBoot || step == StepWaitRunning
}

// stepRef returns the storage reference of op's step: the step's index in
// the plan, and the enrolment of op's existing storage record or, without
// one, the active enrolment (a step runs only in it).
func (e *Executor) stepRef(ctx context.Context, j *journal.Store, op executor.Operation, step executor.Step) (binding.StepRef, error) {
	plan, err := e.Plan(op.Kind)
	if err != nil {
		return binding.StepRef{}, err
	}
	idx := -1
	for i, st := range plan {
		if st.Name == step.Name {
			idx = i
		}
	}
	if idx < 0 {
		return binding.StepRef{}, fmt.Errorf("cloudhypervisor: step %q is not in the %v plan", step.Name, op.Kind)
	}
	sub, err := storage.StepSubKey(idx)
	if err != nil {
		return binding.StepRef{}, err
	}
	ref := binding.StepRef{OpID: append([]byte(nil), op.OpID...), Step: sub}
	err = j.View(ctx, func(tx *journal.Tx) error {
		if err := tx.ForEach(storage.BucketOps, nil, func(k, _ []byte) error {
			r, s, err := storage.ParseOpKey(k)
			if err == nil && s == sub && bytes.Equal(r.OpID, op.OpID) {
				ref.EnrolmentID = r.EnrolmentID
			}
			return nil
		}); err != nil {
			return err
		}
		if ref.EnrolmentID != nil {
			return nil
		}
		act, _, ok, err := opstore.ActiveEnrolmentTx(tx)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("cloudhypervisor: no active enrolment")
		}
		ref.EnrolmentID = act
		return nil
	})
	return ref, err
}

// paths returns vm's runtime directory, API socket directory and API socket
// path, all derived from the VM UID under the runtime directory.
func (e *Executor) paths(vm string) (dir, apiDir, socket string, err error) {
	if !vmUIDRE.MatchString(vm) {
		return "", "", "", fmt.Errorf("cloudhypervisor: %q is not a VM UID", vm)
	}
	dir = filepath.Join(e.o.RuntimeDir, vm)
	apiDir = filepath.Join(dir, apiDirName)
	socket = filepath.Join(apiDir, APISocketName)
	if err := checkSocketPath(socket); err != nil {
		return "", "", "", err
	}
	return dir, apiDir, socket, nil
}

// client returns an API client of vm's VMM. Its connections must reach the
// listener the agent itself created (listenAPI).
func (e *Executor) client(vm string) (*Client, error) {
	_, _, socket, err := e.paths(vm)
	if err != nil {
		return nil, err
	}
	o := e.o.Client
	o.Peer = &Peer{UID: uint32(os.Geteuid())} // #nosec G115 -- an euid fits
	return NewClient(socket, o)
}

// ownDir creates dir (mode 0700) when it is missing and checks that it is a
// directory, not a symbolic link, owned by the agent and reachable by no
// one else.
func ownDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cloudhypervisor: create %s: %w", filepath.Base(dir), err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return fmt.Errorf("cloudhypervisor: stat %s: %w", filepath.Base(dir), err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != os.Geteuid() || st.Mode&0o077 != 0 {
		return fmt.Errorf("cloudhypervisor: %s is not a private directory of the agent", filepath.Base(dir))
	}
	return nil
}

// listenAPI binds and listens on the VMM's API socket in apiDir (removing a
// stale one first) and returns the listening descriptor, for the VMM. The
// socket file is the agent's, mode 0600.
func listenAPI(apiDir string) (*os.File, error) {
	sock := filepath.Join(apiDir, APISocketName)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cloudhypervisor: remove a stale API socket: %w", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: listen on the API socket: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sock, 0o600); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the API socket's mode: %w", err)
	}
	f, err := ln.File()
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the API socket's descriptor: %w", err)
	}
	return f, nil
}

// state is what the executor reads about vm's VMM: whether it is found and,
// when it is, vm.info's state ("" for a VMM without a VM).
type state struct {
	found bool
	state string
}

// running reports a booted VM.
func (s state) running() bool {
	return s.found && (s.state == StateRunning || s.state == StatePaused)
}

// find asks v for vm's VMM, expecting the uid vm claims (0 when it claims
// none, so any process in its leaf is unknown, never its VMM).
func (e *Executor) find(ctx context.Context, v VMM, vm string) (Process, bool, error) {
	uid, _, _, err := e.rec.claimOf(vm)
	if err != nil {
		return Process{}, false, err
	}
	return v.Find(ctx, vm, uid)
}

// read reads vm's VMM. An error means unknown.
func (e *Executor) read(ctx context.Context, v VMM, vm string) (state, error) {
	_, found, err := e.find(ctx, v, vm)
	if err != nil || !found {
		return state{}, err
	}
	c, err := e.client(vm)
	if err != nil {
		return state{}, err
	}
	defer c.Close()
	info, err := c.Info(ctx)
	if errors.Is(err, ErrNotCreated) {
		return state{found: true}, nil
	}
	if err != nil {
		return state{}, err
	}
	return state{found: true, state: info.State}, nil
}

// readSettled reads vm's VMM, and reads it again every Poll, within
// SocketWait, while the answer is unknown: a VMM scan can answer unknown
// for a moment (a start in flight: "ask again"), and a boot never decides
// on one such answer. The last error is returned when the wait ends.
func (e *Executor) readSettled(ctx context.Context, v VMM, vm string) (state, error) {
	st, err := e.read(ctx, v, vm)
	if err == nil || guard.Off(guard.CHBootReadSettles) {
		return st, err
	}
	wctx, cancel := context.WithTimeout(ctx, e.o.SocketWait)
	defer cancel()
	t := time.NewTicker(e.o.Poll)
	defer t.Stop()
	for {
		select {
		case <-wctx.Done():
			return state{}, err
		case <-t.C:
		}
		var rerr error
		if st, rerr = e.read(wctx, v, vm); rerr == nil {
			return st, nil
		}
		if wctx.Err() == nil {
			err = rerr
		}
	}
}

// Run implements executor.Executor.
func (e *Executor) Run(ctx context.Context, op executor.Operation, step executor.Step) error {
	// A step holds its VM's lock: the network reconcile leaves its NICs
	// to it.
	release, ok := e.vmLocks.acquire(ctx, op.VMUID, false)
	if !ok {
		return fmt.Errorf("cloudhypervisor: wait for VM %s's lock: %w", op.VMUID, ctx.Err())
	}
	defer release()
	// A step may change what a residue scan lists from its start to its end.
	e.mutated()
	defer e.mutated()
	switch step.Name {
	case StepPrepareStorage:
		return e.runPrepare(ctx, op, step)
	case StepLaunch:
		return e.runLaunch(ctx, op)
	case StepBoot:
		if err := e.checkPowerAuthorization(ctx, op); err != nil {
			return err
		}
		return e.ensureBooted(ctx, op)
	case StepWaitRunning:
		return e.waitRunningStep(ctx, op, step)
	case StepStop:
		return e.powerButton(ctx, op.VMUID, false)
	case StepShutdown:
		return e.powerButton(ctx, op.VMUID, true)
	case StepKill:
		// The helper is asked first: a kill lost with the helper would be in
		// doubt, and is never run again.
		if err := e.helperAnswers(ctx); err != nil {
			return err
		}
		err := e.kill(ctx, op.VMUID)
		if errors.Is(err, ErrKillNotSent) {
			// The kill is the step's first effect, and the store never runs
			// an irreversible step again unless it was not performed: no
			// earlier run of it can have killed.
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		return err
	case StepPowerOff:
		return e.powerOff(ctx, op.VMUID)
	case StepReboot:
		if err := e.checkPowerAuthorization(ctx, op); err != nil {
			return err
		}
		return e.reboot(ctx, op)
	case StepStorageDelete:
		s, j, _, err := e.attached()
		if err != nil {
			return err
		}
		// The delete kills the VM's leaf again after its intent is durable,
		// and holds the binding when it cannot: it does not begin without
		// the helper.
		if err := e.helperAnswers(ctx); err != nil {
			return err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return err
		}
		return s.DeleteBinding(ctx, ref, op.VMUID, op.BindingID)
	case StepForget:
		return e.forget(ctx, op)
	}
	return fmt.Errorf("%w: unknown step %q", executor.ErrNotPerformed, step.Name)
}

// helperAnswers asks the vmm helper for a sign of life before the effect of a
// step that must not be lost with it. Its error, only when the helper gives no
// answer, says that the step was not performed: it must be called before the
// step's first effect.
func (e *Executor) helperAnswers(ctx context.Context) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if err := v.Probe(ctx); errors.Is(err, executor.ErrHelperUnavailable) {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	return nil
}

// runPrepare claims the VM's uid, creates the VM's leaf and prepares its
// binding.
//
// The leaf is created here, before the once-only launch step's intent, so
// that the host's VM leaf cap is met while a refusal is still a clean
// failure: a Create refused at the cap (executor.ErrNoCapacity) ends
// FailedClean, the manager sends a new attempt after its backoff, and the
// leaf it holds from here on is never refused by the cap again (the launch
// re-limits it).
func (e *Executor) runPrepare(ctx context.Context, op executor.Operation, step executor.Step) error {
	s, j, v, err := e.attached()
	if err != nil {
		return err
	}
	ref, err := e.stepRef(ctx, j, op, step)
	if err != nil {
		return err
	}
	var spec *binding.BindingSpec
	var serr, lerr error
	var netConfig []byte
	claimed := false
	b := hex.EncodeToString(op.BindingID)
	if op.Payload != nil {
		_, mem, err := e.shape(op)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		// The uid claim is the first thing of a VM this host makes and
		// the last it removes (the leaf, binding, record, runtime
		// directory and TAPs come after it and go before it), so a VM
		// with none has nothing here: a fresh run.
		_, _, had, err := e.rec.claimOf(op.VMUID)
		e.noteClaimState()
		if err != nil {
			// A VM with nothing on this host at all (no record, no leaf,
			// no VMM, all of which a claim made by an earlier run
			// precedes) is refused clean, before any step, while the
			// claims cannot be read: whatever claim is unreadable is
			// reported as a host problem, not made worse by this VM's.
			if e.noTraceOfVM(ctx, op.VMUID) && !guard.Off(guard.CHUIDClaimsReadableGate) {
				return fmt.Errorf("%w: %w: %w", executor.ErrNotPerformed, errClaimsUnreadable, err)
			}
			// A claim that cannot be read may be this VM's own, with its
			// leaf or binding, from an earlier run: in doubt, never a clean
			// failure (Inspect decides, and holds the VM when it cannot).
			if guard.Off(guard.CHPrepareInspectClaim) {
				return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
			}
			return fmt.Errorf("cloudhypervisor: read the VM's uid claim: %w", err)
		}
		// Only a fresh run checks the host's current state here (the
		// NICs realisable now, their anti-spoofing enforced): its
		// refusal is a clean failure with nothing left, never a refusal
		// at the launch after the VMM was spawned. A run that finds a
		// claim (an earlier run of this step, perhaps cut short after it
		// claimed, made the leaf or prepared the binding) must never
		// report a clean failure, after which the manager sends no
		// Delete: it leaves the host checks to the launch, whose refusal
		// is a dirty failure that a Delete cleans up.
		fresh := !had || guard.Off(guard.CHNetAdmitFreshOnly)
		if fresh {
			if err := e.admitNetwork(ctx, op); err != nil {
				return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
			}
		}
		// A Create under a network authorisation configures the guest's NICs
		// through the seed's network-config; a request it cannot render is
		// refused before anything is claimed (the request alone decides
		// that for a run that is not fresh: the same at every run).
		nc, err := e.seedNetworkConfig(op, fresh)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		netConfig = nc
		uid, err := e.rec.claim(op.VMUID, b)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		claimed = !had
		spec, serr = fakestorage.BindingSpec(op, e.o.Pool, uid)
		if spec != nil && spec.Seed != nil {
			spec.Seed.NetworkConfig = netConfig
		}
		lerr = e.reserveLeaf(ctx, v, op.VMUID, uid, mem)
	}
	err = lerr
	if err == nil {
		err = s.PrepareBinding(ctx, ref, spec)
		if serr != nil && binding.ReasonOf(err) == binding.ReasonNoRequest {
			err = fmt.Errorf("%w: %w", executor.ErrNotPerformed, serr)
		}
		if binding.IsSpaceRefusal(err) {
			// A pool without the space the binding needs is a host with no
			// room for the VM now: a clean, retryable refusal that the
			// manager places elsewhere (executor.ErrNoCapacity), not a
			// plain not-performed retried on the same host.
			err = fmt.Errorf("%w: the pool has no space for the binding: %w", executor.ErrNoCapacity, err)
		}
	}
	if errors.Is(err, executor.ErrNotPerformed) && (claimed || guard.Off(guard.CHPrepareReleasesOwnClaim)) {
		// Nothing of the binding remains, and the uid was claimed by this
		// run: remove the leaf made for it and release it, or the clean
		// failure that follows (which forgets the placement, and after
		// which the manager sends no Delete) would leave them for ever (a
		// leaf counts against the host's VM leaf cap). A claim that was
		// already there, and its leaf, are never released here: they may
		// be a launched placement's. The leaf goes before the claim (as in
		// forget), and the helper removes it only while it is empty.
		if claimed && !guard.Off(guard.CHPrepareRemovesOwnLeaf) {
			if rerr := v.Remove(ctx, op.VMUID); rerr != nil {
				// The leaf (and so the claim) is left: report the step in
				// doubt rather than hide them.
				return fmt.Errorf("cloudhypervisor: remove the VM leaf of a binding not prepared (%v): %w", err, rerr)
			}
		}
		if rerr := e.rec.release(op.VMUID, b); rerr != nil {
			// The claim is left: report the step in doubt (no longer
			// definitely not performed) rather than hide the claim.
			return fmt.Errorf("cloudhypervisor: release the uid claim of a binding not prepared (%v): %w", err, rerr)
		}
	}
	if errors.Is(err, executor.ErrNoCapacity) && !claimed && !guard.Off(guard.CHCapacityOnlyOwnClaim) {
		// A claim made by an earlier run of the step (and maybe its
		// prepared binding) is kept on this host: the step is not
		// performed, but never with the capacity reason, which tells the
		// manager that nothing of the VM is left here and lets it place
		// the VM on another host.
		return fmt.Errorf("%w: the VM's uid claim of an earlier run is kept (%v)", executor.ErrNotPerformed, err)
	}
	return err
}

// reserveLeaf creates (or re-limits) vm's leaf for its claimed uid at the
// prepare step. Every failure is reported not performed (runPrepare removes
// a leaf the call may have made, with the claim it was made for); a cap
// refusal keeps executor.ErrNoCapacity.
func (e *Executor) reserveLeaf(ctx context.Context, v VMM, vm string, uid uint32, memoryMiB uint64) error {
	if guard.Off(guard.CHPrepareReservesLeaf) {
		return nil
	}
	if err := v.EnsureLeaf(ctx, vm, uid, memoryMiB); err != nil {
		return fmt.Errorf("%w: the VM leaf: %w", executor.ErrNotPerformed, err)
	}
	return nil
}

// classJSON is the part of the Create request's class this executor reads.
type classJSON struct {
	CPU       int32
	MemoryMiB int32
}

// shape is the VM's size from a Create request: the class's CPU and memory,
// with defaults for zero values, bounded by the options.
func (e *Executor) shape(op executor.Operation) (uint32, uint64, error) {
	var req providerv1.CreateRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return 0, 0, fmt.Errorf("%w: does not decode", errRequest)
	}
	var class classJSON
	if c := req.GetClassJson(); c != "" {
		if err := json.Unmarshal([]byte(c), &class); err != nil {
			return 0, 0, fmt.Errorf("%w: class does not decode", errRequest)
		}
	}
	vcpus, mem := int64(class.CPU), int64(class.MemoryMiB)
	if vcpus == 0 {
		vcpus = defaultVCPUs
	}
	if mem == 0 {
		mem = defaultMemoryMiB
	}
	if vcpus < 1 || vcpus > int64(e.o.MaxVCPUs) {
		return 0, 0, fmt.Errorf("%w: the vCPU count is outside [1, %d]", errRequest, e.o.MaxVCPUs)
	}
	if mem < minMemoryMiB || uint64(mem) > e.o.MaxMemoryMiB {
		return 0, 0, fmt.Errorf("%w: the memory size is outside [%d, %d] MiB", errRequest, minMemoryMiB, e.o.MaxMemoryMiB)
	}
	return uint32(vcpus), uint64(mem), nil
}

// runLaunch is the launch step: the VM record, the binding verified for a
// boot, the VMM spawned and vm.create. The boot handle is kept for the boot
// step. A failure after the spawn kills the VMM; once its leaf is seen
// empty, the handle is dropped and the step reports that it did nothing.
func (e *Executor) runLaunch(ctx context.Context, op executor.Operation) error {
	s, _, v, err := e.attached()
	if err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	if op.Payload == nil {
		return fmt.Errorf("%w: the create request bytes are not present", executor.ErrNotPerformed)
	}
	vcpus, mem, err := e.shape(op)
	if err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	b := hex.EncodeToString(op.BindingID)
	uid, c, ok, err := e.rec.claimOf(op.VMUID)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	case !ok || c.Binding != b:
		return fmt.Errorf("%w: the VM holds no uid for this placement", executor.ErrNotPerformed)
	}
	if _, found, err := e.find(ctx, v, op.VMUID); err != nil {
		return fmt.Errorf("%w: find the VMM: %w", executor.ErrNotPerformed, err)
	} else if found && !guard.Off(guard.CHLaunchRefusesLive) {
		return fmt.Errorf("%w: a VMM of VM %s already runs", executor.ErrNotPerformed, op.VMUID)
	}
	nics, err := e.nicIntent(op, true)
	if err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	// The net helper may have stopped filtering since the prepare step:
	// asked again before anything of the launch is recorded or spawned.
	if err := e.checkFilteringNow(ctx, recordedModes(nics)); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	// NICs an earlier launch recorded and this one does not ask for are
	// released first: the new record must never drop a TAP from sight.
	if err := e.releaseEarlierNICs(ctx, op.VMUID, b, nics); err != nil {
		return err
	}
	// The NICs are recorded before anything of them is made: a TAP is
	// always found again from the VM's record.
	requested := len(nics)
	rec := vmRecord{Binding: b, UnixUID: uid, VCPUs: vcpus, MemoryMiB: mem, LaunchOp: hex.EncodeToString(op.OpID), NICs: nics,
		RequestedNICs: &requested}
	if err := e.rec.write(op.VMUID, rec); err != nil {
		return err
	}
	h, err := e.bootSpawn(ctx, s, v, op, &rec)
	if err != nil {
		// A launch that did not happen (after every spawn retry) releases
		// the TAPs it may have made; one not released leaves it in doubt.
		if errors.Is(err, executor.ErrNotPerformed) {
			return e.releaseLaunchNICs(ctx, op.VMUID, err)
		}
		return err
	}
	e.putHeld(op.VMUID, &held{op: append([]byte(nil), op.OpID...), h: h})
	return nil
}

// spawnLost is the failure of a spawnCreate whose spawn was lost to the
// helper (ErrHelperLost): err is what the discard returned for it.
type spawnLost struct{ err error }

func (l *spawnLost) Error() string { return l.err.Error() }
func (l *spawnLost) Unwrap() error { return l.err }

// respawnable reports whether a failed spawnCreate may be spawned again: its
// spawn was lost to the helper (a lost connection or a helper restart) and
// its discard then killed the leaf and found no VMM in it, so the step's
// effect is definitely not there (errors.Is ErrNotPerformed). A spawn that
// may have run (the kill not confirmed, a VMM still found, any error that
// leaves the effect in doubt) is never spawned again.
func respawnable(err error) bool {
	var l *spawnLost
	if !errors.As(err, &l) && !guard.Off(guard.CHSpawnRetryHelperLost) {
		return false
	}
	return errors.Is(err, executor.ErrNotPerformed) || guard.Off(guard.CHSpawnRetryConfirmedEmpty)
}

// bootSpawn verifies op's binding for a boot, then spawns and creates its VM
// (spawnCreate), and returns the boot handle the VMM holds.
//
// A spawn lost to the helper whose leaf the discard then confirmed empty
// (respawnable) is spawned again, under the same step intent and witness
// (the same Run), once the helper answers again (awaitHelper): at most
// SpawnRetries more times, waiting at most SpawnRetryWait in all. Each
// retry verifies the binding afresh (the failed attempt's handle was
// dropped by its discard). When the retries or the wait run out, the last
// failure is returned: not performed. At most one VM is ever created: a
// retry follows only a spawn whose VMM, if one started, was confirmed gone
// before it was ever sent vm.create, and every other failure is returned
// as it is.
//
// The VM's NICs (rec.NICs, recorded before the first spawn) are left as
// they are between attempts: a retried spawn was lost before vm.create, so
// no TAP queue was passed to its VMM. The attempt that reaches vm.create
// runs addNICs for its own VMM (the TAP found or made once, a new queue,
// vm.add-net, the vm.info check); each discard sets the TAPs down, and the
// boot sets them up again before vm.boot. The caller releases the TAPs of a
// launch that did not happen.
func (e *Executor) bootSpawn(ctx context.Context, s Storage, v VMM, op executor.Operation, rec *vmRecord) (BootHandle, error) {
	deadline := time.Now().Add(e.o.SpawnRetryWait)
	wait := e.o.Poll
	for retry := 0; ; retry++ {
		h, err := s.Boot(ctx, op.VMUID, op.BindingID, rec.UnixUID)
		if err != nil {
			return nil, err
		}
		err = e.spawnCreate(ctx, v, op.OpID, op.VMUID, rec, h)
		if err == nil {
			return h, nil
		}
		if retry >= e.o.SpawnRetries || !respawnable(err) {
			return nil, err
		}
		if werr := e.awaitHelper(ctx, v, deadline, &wait); werr != nil {
			return nil, fmt.Errorf("%w (%v)", err, werr)
		}
	}
}

// awaitHelper waits until v's helper answers (Probe), probing after a wait
// that starts at *wait and doubles up to spawnRetryBackoffMax. It fails
// once the next wait would pass deadline, or when ctx ends.
func (e *Executor) awaitHelper(ctx context.Context, v VMM, deadline time.Time, wait *time.Duration) error {
	for {
		if time.Now().Add(*wait).After(deadline) {
			return errors.New("cloudhypervisor: the VMM helper did not answer again within the spawn retry wait")
		}
		t := time.NewTimer(*wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		*wait = min(2**wait, spawnRetryBackoffMax)
		if err := v.Probe(ctx); err == nil || guard.Off(guard.CHSpawnRetryAwaitsHelper) {
			return nil
		}
	}
}

// spawnCreate spawns vm's VMM for rec on the verified files of h, records
// the process, waits for the API and creates the VM. On failure the VMM is
// discarded (discard).
func (e *Executor) spawnCreate(ctx context.Context, v VMM, opID []byte, vm string, rec *vmRecord, h BootHandle) error {
	cfg, sp, err := e.config(vm, rec, h.Disks())
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	dir, apiDir, _, err := e.paths(vm)
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	for _, d := range []string{dir, apiDir} {
		if err := ownDir(d); err != nil {
			h.Abort()
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
	}
	api, err := listenAPI(apiDir)
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = api.Close() }()
	lim := e.outputLimits()
	serial, err := startSerial(dir, lim, e.keepOutput(vm, serialFDSuffix))
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = serial.Close() }()
	vlog, err := startLog(dir, lim, e.keepOutput(vm, logFDSuffix))
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = vlog.Close() }()
	if err := v.EnsureLeaf(ctx, vm, rec.UnixUID, rec.MemoryMiB); err != nil {
		h.Abort()
		return fmt.Errorf("%w: the VM leaf: %w", executor.ErrNotPerformed, err)
	}
	sp.OpID, sp.APIListener, sp.Serial, sp.Log = append([]byte(nil), opID...), api, serial, vlog
	p, err := v.Spawn(ctx, sp)
	if err != nil {
		derr := e.discard(ctx, v, vm, h, fmt.Errorf("spawn the VMM: %w", err))
		if errors.Is(err, ErrHelperLost) {
			return &spawnLost{err: derr}
		}
		return derr
	}
	rec.PID, rec.StartTime = p.PID, p.StartTime
	if err := e.rec.write(vm, *rec); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	c, err := e.client(vm)
	if err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	defer c.Close()
	if err := e.waitAPI(ctx, c); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	if err := c.Create(ctx, cfg); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	if err := e.addNICs(ctx, c, vm, rec); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	return nil
}

// config builds the VM's configuration and spawn request from rec and the
// verified files: the root disk (raw, read-write) first, then the data
// disks, then the seed (raw, read-only); serial output to the VMM's
// standard output, no console. The NICs are not in it: each is added with
// vm.add-net after vm.create (addNICs).
func (e *Executor) config(vm string, rec *vmRecord, disks []binding.Attachment) (VMConfig, VMSpawn, error) {
	var root, seed *binding.Attachment
	var data []binding.Attachment
	for i := range disks {
		switch d := &disks[i]; {
		case d.ID == ready.RoleRoot && !d.ReadOnly:
			root = d
		case d.ID == ready.RoleSeed && d.ReadOnly:
			seed = d
		case strings.HasPrefix(d.ID, ready.RoleData+"-") && !d.ReadOnly:
			data = append(data, *d)
		default:
			return VMConfig{}, VMSpawn{}, fmt.Errorf("cloudhypervisor: unexpected verified file %q", d.ID)
		}
	}
	if root == nil || seed == nil {
		return VMConfig{}, VMSpawn{}, errors.New("cloudhypervisor: the verified files lack the root disk or the seed")
	}
	cfg := VMConfig{
		CPUs:    CPUsConfig{BootVCPUs: rec.VCPUs, MaxVCPUs: rec.VCPUs},
		Memory:  MemoryConfig{Size: rec.MemoryMiB * mib},
		Payload: PayloadConfig{Firmware: e.o.Firmware},
		Serial:  ConsoleConfig{Mode: ModeTty},
		Console: ConsoleConfig{Mode: ModeOff},
	}
	sp := VMSpawn{VMUID: vm, UnixUID: rec.UnixUID, VCPUs: rec.VCPUs, MemoryMiB: rec.MemoryMiB, Firmware: e.o.Firmware,
		RootDisk: root.Path, Seed: seed.Path}
	cfg.Disks = append(cfg.Disks, DiskConfig{Path: root.Path, ImageType: ImageTypeRaw, ID: root.ID})
	for _, d := range data {
		cfg.Disks = append(cfg.Disks, DiskConfig{Path: d.Path, ImageType: ImageTypeRaw, ID: d.ID})
		sp.DataDisks = append(sp.DataDisks, d.Path)
	}
	cfg.Disks = append(cfg.Disks, DiskConfig{Path: seed.Path, ReadOnly: true, ImageType: ImageTypeRaw, ID: seed.ID})
	return cfg, sp, nil
}

// waitAPI waits, bounded by SocketWait, until the VMM answers vmm.ping.
func (e *Executor) waitAPI(ctx context.Context, c *Client) error {
	ctx, cancel := context.WithTimeout(ctx, e.o.SocketWait)
	defer cancel()
	t := time.NewTicker(e.o.Poll)
	defer t.Stop()
	for {
		_, err := c.Ping(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cloudhypervisor: the VMM API did not answer: %w", err)
		case <-t.C:
		}
	}
}

// discard kills vm's VMM after a failed launch or boot. Once the leaf is seen
// empty the handle is dropped and cause is returned as not performed;
// otherwise the handle is kept (the binding stays locked: no storage
// operation may run on files a VMM may still hold) and the effect is in
// doubt.
func (e *Executor) discard(ctx context.Context, v VMM, vm string, h BootHandle, cause error) error {
	if err := e.killConfirmed(ctx, v, vm); err != nil {
		e.putHeld(vm, &held{h: h})
		return errors.Join(cause, err)
	}
	h.Abort()
	// No queue of its TAPs is held any more; they stop forwarding too
	// (best effort: a TAP without a queue carries nothing).
	_ = e.stopForwarding(context.WithoutCancel(ctx), vm)
	// The record no longer names the killed VMM: a pid left in it would
	// read as a VMM that was spawned and kept. A record that cannot be
	// cleared leaves the step in doubt.
	if err := e.clearProcess(vm); err != nil {
		return errors.Join(cause, err)
	}
	return fmt.Errorf("%w: %w", executor.ErrNotPerformed, cause)
}

// clearProcess clears the VMM process (pid and start time) from vm's
// record, once that VMM is confirmed gone.
func (e *Executor) clearProcess(vm string) error {
	if guard.Off(guard.CHDiscardClearsPID) {
		return nil
	}
	rec, ok, err := e.rec.read(vm)
	if err != nil {
		return err
	}
	if !ok || (rec.PID == 0 && rec.StartTime == 0) {
		return nil
	}
	rec.PID, rec.StartTime = 0, 0
	return e.rec.write(vm, rec)
}

// killConfirmed kills vm's leaf and checks that it is empty. It runs even
// when ctx has ended (a step past its deadline must still clean up),
// bounded by PowerOffWait.
func (e *Executor) killConfirmed(ctx context.Context, v VMM, vm string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.o.PowerOffWait)
	defer cancel()
	if err := v.Kill(ctx, vm); err != nil {
		return fmt.Errorf("cloudhypervisor: kill the VMM: %w", err)
	}
	_, found, err := e.find(ctx, v, vm)
	switch {
	case err != nil:
		return fmt.Errorf("cloudhypervisor: find the VMM after its kill: %w", err)
	case found && !guard.Off(guard.CHRelaunchKillConfirmed):
		return errors.New("cloudhypervisor: the VMM is still found after its kill")
	}
	return nil
}

// record returns vm's record and checks that it is op's placement.
func (e *Executor) record(op executor.Operation) (vmRecord, error) {
	rec, ok, err := e.rec.read(op.VMUID)
	switch {
	case err != nil:
		return vmRecord{}, err
	case !ok:
		return vmRecord{}, fmt.Errorf("%w: VM %s is not on this host", executor.ErrNotPerformed, op.VMUID)
	case rec.Binding != hex.EncodeToString(op.BindingID):
		return vmRecord{}, fmt.Errorf("%w: VM %s is on this host for another placement", executor.ErrNotPerformed, op.VMUID)
	}
	return rec, nil
}

// ensureBooted boots vm. A VMM found booted is done (its kept boot handle,
// if any, is confirmed and released). A VMM found created and never booted
// is booted under its kept handle; without one (lost with an agent restart)
// it never opened a disk, so it is killed and, once its leaf is seen empty,
// launched again under a fresh verification. Without a VMM, the VM is
// launched and booted.
//
// The VMM is read until the read settles (readSettled). A read still
// unknown then, with the boot handle this operation's own launch kept
// (vm.create done, no vm.boot ever sent under it), discards the VMM: no
// boot is sent to a VMM that cannot be read, and the step is not performed
// once the leaf is seen empty (the operation then fails not_performed,
// which does not hold the VM, and its Delete cleans up). Any other unknown
// read keeps the handle and leaves the step in doubt.
func (e *Executor) ensureBooted(ctx context.Context, op executor.Operation) error {
	s, _, v, err := e.attached()
	if err != nil {
		return err
	}
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	vm := op.VMUID
	hd := e.takeHeld(vm)
	st, err := e.readSettled(ctx, v, vm)
	if err != nil {
		if hd != nil && len(hd.op) > 0 && bytes.Equal(hd.op, op.OpID) && !guard.Off(guard.CHBootUnreadDiscarded) {
			return e.discard(ctx, v, vm, hd.h, fmt.Errorf("read the VMM before its boot: %w", err))
		}
		e.putHeld(vm, hd)
		return err
	}
	// A VM is never booted without a NIC it asks for (checkBootNICs): a
	// created VMM is discarded, and nothing is spawned.
	nicErr := e.checkBootNICs(op, &rec)
	if st.found {
		switch {
		case st.running():
			if hd == nil {
				return nil
			}
			return e.confirm(ctx, v, vm, hd.h)
		case hd != nil:
			if nicErr == nil {
				nicErr = e.checkCreatedNICs(ctx, vm, &rec)
			}
			if nicErr != nil {
				return e.discard(ctx, v, vm, hd.h, nicErr)
			}
			// A Create's held VMM is checked against the helper's
			// filtering now, as a respawn is (beforeSpawn): the helper may
			// have stopped enforcing since the launch. Nothing is booted;
			// discard kills and confirms the VMM gone before it reports
			// not performed (and reports in doubt when it cannot).
			if op.Kind == providerv1.OperationKind_OPERATION_KIND_CREATE && !guard.Off(guard.CHBootHeldFilterChecked) {
				if ferr := e.checkFilteringNow(ctx, recordedModes(rec.NICs)); ferr != nil {
					return e.discard(ctx, v, vm, hd.h, ferr)
				}
			}
			return e.bootHeld(ctx, v, vm, hd.h)
		}
		// Created (or a VMM without a VM, or shut down) and no handle: the
		// VMM opened no disk under a verification this agent holds.
		if err := e.beforeSpawn(ctx, op, &rec, nicErr); err != nil {
			return err
		}
		if err := e.killConfirmed(ctx, v, vm); err != nil {
			return err
		}
	} else {
		if hd != nil {
			// The VMM is gone; it holds nothing any more.
			hd.h.Abort()
		}
		if err := e.beforeSpawn(ctx, op, &rec, nicErr); err != nil {
			return err
		}
	}
	h, err := e.bootSpawn(ctx, s, v, op, &rec)
	if err != nil {
		return err
	}
	return e.bootHeld(ctx, v, vm, h)
}

// beforeSpawn refuses, not performed, a boot that would spawn a new VMM for
// op's VM: nicErr (checkBootNICs), or, for a Create, a NIC whose
// anti-spoofing mode the net helper does not enforce now (asked at this
// moment: after a host reboot or a helper restart its state may differ
// from what the launch checked; a power-on or reboot checks it in
// checkPowerAuthorization).
func (e *Executor) beforeSpawn(ctx context.Context, op executor.Operation, rec *vmRecord, nicErr error) error {
	if nicErr != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, nicErr)
	}
	if op.Kind != providerv1.OperationKind_OPERATION_KIND_CREATE || guard.Off(guard.CHBootRespawnFilterChecked) {
		return nil
	}
	if err := e.checkFilteringNow(ctx, recordedModes(rec.NICs)); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	return nil
}

// bootHeld boots vm's created VM, then confirms and releases h.
func (e *Executor) bootHeld(ctx context.Context, v VMM, vm string, h BootHandle) error {
	c, err := e.client(vm)
	if err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	defer c.Close()
	// The NICs forward from the boot on (the VMM holds their queues).
	if err := e.setForwarding(ctx, vm, true); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	if err := c.Boot(ctx); err != nil {
		// The VMM may have started the guest before the answer failed.
		return e.discardBooted(ctx, v, vm, h, err)
	}
	return e.confirm(ctx, v, vm, h)
}

// confirm waits, bounded by LockWait, until the VMM holds its locks on the
// verified files, then releases h; on failure the VMM is discarded (the
// guest was booted: the step is in doubt).
func (e *Executor) confirm(ctx context.Context, v VMM, vm string, h BootHandle) error {
	cctx, cancel := context.WithTimeout(ctx, e.o.LockWait)
	err := h.ConfirmLocked(cctx)
	cancel()
	if err == nil {
		err = h.Release()
	}
	if err != nil {
		return e.discardBooted(ctx, v, vm, h, fmt.Errorf("the VMM does not hold the verified files: %w", err))
	}
	return nil
}

// discardBooted discards vm's VMM (discard) after vm.boot was sent: the
// guest may have run, so the step is never reported not performed, even
// once the leaf is seen empty.
func (e *Executor) discardBooted(ctx context.Context, v VMM, vm string, h BootHandle, cause error) error {
	err := e.discard(ctx, v, vm, h, cause)
	if errors.Is(err, executor.ErrNotPerformed) && !guard.Off(guard.CHBootSentInDoubt) {
		// The cause is kept as text only: it must not carry ErrNotPerformed.
		return fmt.Errorf("cloudhypervisor: the VMM was discarded after vm.boot was sent, the guest may have run: %v", cause)
	}
	return err
}

// poll calls fn every Poll until it reports done, fn fails, or wait ends
// (errTimeout).
func (e *Executor) poll(ctx context.Context, wait time.Duration, errTimeout error, fn func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	t := time.NewTicker(e.o.Poll)
	defer t.Stop()
	for {
		done, err := fn(ctx)
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return errTimeout
		case <-t.C:
		}
	}
}

// errVMMGone reports a wait whose VM has positively no VMM: the VMM
// interface's Find found the VM's leaf empty or absent (a verified answer,
// never an unknown one).
var errVMMGone = errors.New("cloudhypervisor: the VMM is gone")

// waitRunningStep is the wait-running step of op. A Create's wait resumed
// after an earlier run (step.Resumed: an agent restart or a host power loss
// since the step's intent) that finds the VM's VMM positively gone boots
// the VM again, as the boot step does for a VMM whose handle was lost
// (ensureBooted: under a fresh verification, with the NIC and filtering
// checks of a respawn), then waits again. Only that positive evidence does:
// a VMM read that is unknown (an unverified VM scope, a scan that could not
// complete) fails the wait as before, and nothing is spawned. A wait that
// was not resumed, or of another kind, never boots.
func (e *Executor) waitRunningStep(ctx context.Context, op executor.Operation, step executor.Step) error {
	err := e.waitRunning(ctx, op.VMUID)
	if !errors.Is(err, errVMMGone) || !step.Resumed || op.Kind != providerv1.OperationKind_OPERATION_KIND_CREATE ||
		guard.Off(guard.CHResumedWaitBoots) {
		return err
	}
	if err := e.ensureBooted(ctx, op); err != nil {
		return err
	}
	return e.waitRunning(ctx, op.VMUID)
}

// waitRunning waits, bounded by BootWait, until vm.info reports Running.
// A VM whose VMM is positively gone fails it with errVMMGone.
func (e *Executor) waitRunning(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	return e.poll(ctx, e.o.BootWait, errors.New("cloudhypervisor: the VM is not running in time"), func(ctx context.Context) (bool, error) {
		st, err := e.read(ctx, v, vm)
		switch {
		case err != nil:
			return false, err
		case !st.found:
			return false, errVMMGone
		}
		return st.state == StateRunning, nil
	})
}

// powerButton presses vm's power button when it runs and waits, bounded by
// ShutdownWait, until it no longer runs. strict makes a guest that did not
// stop in time an error (ErrShutdownTimeout); otherwise the step is done
// and the kill that follows stops it.
func (e *Executor) powerButton(ctx context.Context, vm string, strict bool) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	st, err := e.read(ctx, v, vm)
	if err != nil {
		return err
	}
	if !st.running() {
		// Stopped already (the guest powered off, or an earlier attempt
		// of this step stopped it): its NICs stop forwarding all the same.
		if guard.Off(guard.CHNetStopOnInspection) {
			return nil
		}
		return e.stopForwarding(ctx, vm)
	}
	c, err := e.client(vm)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.PowerButton(ctx); err != nil {
		return err
	}
	err = e.poll(ctx, e.o.ShutdownWait, ErrShutdownTimeout, func(ctx context.Context) (bool, error) {
		st, err := e.read(ctx, v, vm)
		return err == nil && !st.running(), nil
	})
	if errors.Is(err, ErrShutdownTimeout) && !strict {
		return nil
	}
	if err != nil {
		return err
	}
	return e.stopForwarding(ctx, vm)
}

// kill kills vm's leaf, confirms it empty and drops any kept boot handle.
func (e *Executor) kill(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if err := e.killConfirmed(ctx, v, vm); err != nil {
		return err
	}
	if hd := e.takeHeld(vm); hd != nil {
		hd.h.Abort()
	}
	return e.stopForwarding(ctx, vm)
}

// powerOff asks the VMM to shut down and exit, waits for it, bounded by
// PowerOffWait, then kills what remains. Stopped means the VM's leaf is
// empty: the answer to vmm.shutdown and the VMM's exit status are never
// consulted, so a Cloud Hypervisor v55.0 VMM that exits 1 during its
// shutdown (a failed vCPU stop or thread join), even before it answers, is
// stopped, not failed.
func (e *Executor) powerOff(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if _, found, err := e.find(ctx, v, vm); err != nil {
		return err
	} else if !found {
		// Stopped already (by the guest, or by an earlier run of this step):
		// its NICs stop forwarding all the same.
		if hd := e.takeHeld(vm); hd != nil {
			hd.h.Abort()
		}
		if guard.Off(guard.CHNetStopOnInspection) {
			return nil
		}
		return e.stopForwarding(ctx, vm)
	}
	if c, err := e.client(vm); err == nil {
		_ = c.ShutdownVMM(ctx)
		c.Close()
		_ = e.poll(ctx, e.o.PowerOffWait, errors.New("timeout"), func(ctx context.Context) (bool, error) {
			_, found, err := e.find(ctx, v, vm)
			return err == nil && !found, nil
		})
	}
	return e.kill(ctx, vm)
}

// reboot reboots vm when it runs, and boots it otherwise.
func (e *Executor) reboot(ctx context.Context, op executor.Operation) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	st, err := e.read(ctx, v, op.VMUID)
	if err != nil {
		return err
	}
	if !st.running() {
		return e.ensureBooted(ctx, op)
	}
	// A running VM whose boot is unconfirmed (a kept handle) is confirmed
	// first, or the reboot fails: a reboot never reports success for a VMM
	// that never proved it locked the verified files.
	if e.hasHeld(op.VMUID) && !guard.Off(guard.CHRebootConfirmsHeld) {
		if err := e.ensureBooted(ctx, op); err != nil {
			return err
		}
	}
	c, err := e.client(op.VMUID)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.Reboot(ctx)
}

// forget removes the TAPs of op's placement (those its record lists, then
// any other whose stamp names the placement), the runtime directory, the VM
// leaf, the record and the uid claim of op's VM. It refuses while a VMM of
// the VM is found, and, removing nothing, when the record or the claim is
// another placement's.
func (e *Executor) forget(ctx context.Context, op executor.Operation) error {
	vm, b := op.VMUID, hex.EncodeToString(op.BindingID)
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if _, found, err := e.find(ctx, v, vm); err != nil || found {
		return errors.Join(errors.New("cloudhypervisor: a VMM of the VM may still run"), err)
	}
	if rec, ok, err := e.rec.read(vm); err != nil {
		return err
	} else if ok && rec.Binding != b {
		return fmt.Errorf("%w: VM %s is on this host for another placement", executor.ErrNotPerformed, vm)
	}
	if _, c, ok, err := e.rec.claimOf(vm); err != nil {
		return err
	} else if ok && c.Binding != b {
		return fmt.Errorf("%w: VM %s holds its uid for another placement", executor.ErrNotPerformed, vm)
	}
	// The TAPs go first: each is owned by the VM's uid, which must never be
	// claimed again while one exists. A TAP not released stops the step,
	// which keeps the record and the claim and is retried.
	if rec, ok, err := e.rec.read(vm); err != nil {
		return err
	} else if ok {
		if err := e.releaseNICs(ctx, vm, &rec); err != nil && !guard.Off(guard.CHNetReleaseBeforeUID) {
			return err
		}
	}
	// So does a TAP stamped for the placement that the record does not list
	// (a crash between the TAP's creation and the record's write): every
	// TAP whose stamp names exactly the VM and the placement, or, when the
	// TAPs cannot be listed in one answer, each NIC name of the VM released
	// for the placement (the net helper refuses a TAP stamped otherwise).
	if !guard.Off(guard.CHForgetUnlistedTAPs) {
		if _, _, err := e.releaseStampedTAPs(ctx, vm, op.BindingID, true); err != nil {
			return err
		}
	}
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("cloudhypervisor: remove the runtime directory: %w", err)
	}
	e.dropOutputs(vm)
	// The leaf goes before the uid claim: the helper's binding of the uid
	// to this VM is released only once nothing of the VM is left.
	if err := v.Remove(ctx, vm); err != nil {
		return fmt.Errorf("cloudhypervisor: remove the VM leaf: %w", err)
	}
	if err := e.rec.remove(vm); err != nil {
		return err
	}
	return e.rec.release(vm, b)
}

// Inspect implements executor.Executor.
//
// It is not read-only for the stop steps (stop, shutdown, power-off): under
// the VM's lock (waited for within ctx; an error when ctx ends first), a VM
// found stopped has its NICs set not forwarding before the step counts as
// done (stopForwarding). That side effect happens whoever inspects: the
// operation store's resolution of a failed step, recovery after a restart,
// and an operator's reinspection alike. It only ever stops a stopped VM's
// NICs; it never starts anything.
func (e *Executor) Inspect(ctx context.Context, op executor.Operation, step executor.Step) (executor.Evidence, error) {
	switch step.Name {
	case StepPrepareStorage:
		s, j, _, err := e.attached()
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		ev, err := s.ResolvePrepare(ctx, ref)
		if err != nil || ev != executor.EvidenceAbsent || guard.Off(guard.CHPrepareInspectClaim) {
			return ev, err
		}
		// The binding is absent. A claim of this VM for this binding means an
		// earlier run of the step got at least as far as claiming: the leaf
		// or the binding may exist after all, so absence is not evidence. A
		// claim that cannot be read is in doubt the same way.
		_, c, had, cerr := e.rec.claimOf(op.VMUID)
		switch {
		case cerr != nil:
			return executor.EvidenceUnknown, cerr
		case had && c.Binding == hex.EncodeToString(op.BindingID):
			return executor.EvidenceUnknown, nil
		}
		return ev, nil
	case StepStorageDelete, StepKill:
		return goalEvidence(e.Goal(ctx, op, step))
	case StepForget:
		_, rok, err := e.rec.read(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		_, _, cok, err := e.rec.claimOf(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return evidence(!rok && !cok), nil
	}
	v, err := e.vmmOnly()
	if err != nil {
		return executor.EvidenceUnknown, err
	}
	switch step.Name {
	case StepLaunch:
		rec, ok, err := e.rec.read(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		if !ok || rec.LaunchOp != hex.EncodeToString(op.OpID) {
			return executor.EvidenceAbsent, nil
		}
		return e.inspectLaunch(ctx, v, op, &rec)
	case StepBoot, StepWaitRunning, StepReboot:
		// A kept boot handle means a boot whose lock confirmation did not
		// finish, or a failed VMM not confirmed gone: the VMM may run on
		// files it never proved it locked. Never done.
		if e.hasHeld(op.VMUID) && !guard.Off(guard.CHHeldBootUnknown) {
			return executor.EvidenceUnknown, errors.New("cloudhypervisor: a boot of the VM is unconfirmed")
		}
		st, err := e.read(ctx, v, op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return evidence(st.running()), nil
	case StepStop, StepShutdown, StepPowerOff:
		// A stop step's effect is the VM stopped and its NICs not
		// forwarding: a step that failed (a guest that stopped just after
		// the step's wait, a VMM that exited late) and whose VM is found
		// stopped has its NICs stopped here, under the VM's lock, before it
		// counts as done; a NIC that cannot be stopped leaves it undecided.
		release, ok := e.vmLocks.acquire(ctx, op.VMUID, false)
		if !ok {
			return executor.EvidenceUnknown, fmt.Errorf("cloudhypervisor: wait for VM %s's lock: %w", op.VMUID, ctx.Err())
		}
		defer release()
		st, err := e.read(ctx, v, op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		stopped := !st.running()
		if step.Name == StepPowerOff {
			stopped = !st.found
		}
		if !stopped {
			return executor.EvidenceAbsent, nil
		}
		if !guard.Off(guard.CHNetStopOnInspection) {
			if err := e.stopForwarding(ctx, op.VMUID); err != nil {
				return executor.EvidenceUnknown, err
			}
		}
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceUnknown, fmt.Errorf("cloudhypervisor: unknown step %q", step.Name)
}

// inspectLaunch decides a launch step in doubt of op from vm's record rec
// (its own launch's) and its VMM.
//
// The launch is not done while a NIC of the record is being released (it
// was never given to the VM), or while a NIC the VM asks for is not in the
// record (requestedNICsErr): booting would start the VM without it.
//
// Otherwise, when the NICs the VM asks for are known (the record's
// RequestedNICs, or the Create's request), the launch counts as done
// whether or not its VMM is still there, unless a VMM is found under a boot
// handle this agent keeps: no vm.boot was ever sent while the launch is in
// doubt (the boot step's intent is recorded only once the launch is done),
// and the boot step kills a VMM it holds no handle for (and sees its leaf
// empty) before it spawns one under a fresh verification, whose NICs it
// adds and reads back (addNICs), after the same NIC checks (checkBootNICs).
// A VMM under a kept handle is the one the boot would boot: it must hold
// exactly the recorded NICs.
//
// When they are not known (a record written before RequestedNICs, read
// without the request), the launch counts as done only when its VMM is
// found and holds the recorded NICs; a recorded pid is no evidence.
func (e *Executor) inspectLaunch(ctx context.Context, v VMM, op executor.Operation, rec *vmRecord) (executor.Evidence, error) {
	vm := op.VMUID
	want := make([]nicRecord, 0, len(rec.NICs))
	for _, n := range rec.NICs {
		if n.Releasing && !guard.Off(guard.CHLaunchInspectNICs) {
			return executor.EvidenceAbsent, nil
		}
		if !n.Releasing {
			want = append(want, n)
		}
	}
	known, rerr := e.requestedNICsErr(op, rec)
	if rerr != nil && !guard.Off(guard.CHLaunchInspectRequest) {
		return executor.EvidenceAbsent, nil
	}
	known = known || guard.Off(guard.CHLaunchInspectVMM)
	_, found, err := e.find(ctx, v, vm)
	switch {
	case err != nil:
		return executor.EvidenceUnknown, err
	case !found && known && e.hasHeld(vm) && !guard.Off(guard.CHLaunchHeldAbsentUnknown):
		// A kept handle means a VMM this agent could not confirm killed; a
		// find that sees none contradicts it. In doubt, never present.
		return executor.EvidenceUnknown, nil
	case !found:
		return evidence(known), nil
	case known && !e.hasHeld(vm):
		return executor.EvidencePresent, nil
	case len(want) == 0 || guard.Off(guard.CHLaunchInspectNICs):
		return executor.EvidencePresent, nil
	}
	c, err := e.client(vm)
	if err != nil {
		return executor.EvidenceUnknown, err
	}
	defer c.Close()
	info, err := c.Info(ctx)
	switch {
	case errors.Is(err, ErrNotCreated):
		return executor.EvidenceAbsent, nil
	case err != nil:
		return executor.EvidenceUnknown, err
	}
	return evidence(holdsNICs(info, want) == nil), nil
}

func evidence(present bool) executor.Evidence {
	if present {
		return executor.EvidencePresent
	}
	return executor.EvidenceAbsent
}

func goalEvidence(ok bool, err error) (executor.Evidence, error) {
	switch {
	case err != nil:
		return executor.EvidenceUnknown, err
	case ok:
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceUnknown, nil
}

// Goal implements executor.Executor.
//
// It is not read-only for the kill step: under the VM's lock (waited for
// within ctx; an error when ctx ends first), a VMM found gone has its kept
// boot handle dropped and its NICs set not forwarding (stopForwarding)
// before the kill counts as reached, whoever checks: the operation store's
// resolution, recovery, or an operator's reinspection. The prepare-storage
// step's goal is its inspection.
func (e *Executor) Goal(ctx context.Context, op executor.Operation, step executor.Step) (bool, error) {
	switch step.Name {
	case StepKill:
		v, err := e.vmmOnly()
		if err != nil {
			return false, err
		}
		// As a stop step's inspection: under the VM's lock, a VMM found
		// gone has its NICs stopped before the kill counts as reached.
		release, ok := e.vmLocks.acquire(ctx, op.VMUID, false)
		if !ok {
			return false, fmt.Errorf("cloudhypervisor: wait for VM %s's lock: %w", op.VMUID, ctx.Err())
		}
		defer release()
		_, found, err := e.find(ctx, v, op.VMUID)
		if err != nil {
			return false, err
		}
		if found {
			return false, nil
		}
		if hd := e.takeHeld(op.VMUID); hd != nil {
			hd.h.Abort()
		}
		if !guard.Off(guard.CHNetStopOnInspection) {
			if err := e.stopForwarding(ctx, op.VMUID); err != nil {
				return false, err
			}
		}
		return true, nil
	case StepStorageDelete:
		s, j, _, err := e.attached()
		if err != nil {
			return false, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return false, err
		}
		return s.DeleteGoal(ctx, ref, op.VMUID, op.BindingID)
	case StepPrepareStorage:
		ev, err := e.Inspect(ctx, op, step)
		if err != nil || ev == executor.EvidenceUnknown {
			return false, errors.Join(errors.New("cloudhypervisor: storage step undecided"), err)
		}
		return ev == executor.EvidencePresent, nil
	}
	return false, fmt.Errorf("cloudhypervisor: step %q has no goal check", step.Name)
}

var _ executor.VMHolder = (*Executor)(nil)

// HoldVM implements executor.VMHolder: it takes vm's lock (every step of vm
// holds it), waiting for it until ctx ends, and then asks the VMM backend,
// under it, whether a VMM of vm is found, booted or not. A VMM that cannot
// be read, or a lock not had before ctx ended, is an error and holds
// nothing.
func (e *Executor) HoldVM(ctx context.Context, vm string) (func(), bool, error) {
	v, err := e.vmmOnly()
	if err != nil {
		return nil, false, err
	}
	release, ok := e.vmLocks.acquire(ctx, vm, false)
	if !ok {
		return nil, false, fmt.Errorf("cloudhypervisor: the VM's lock: %w", context.Cause(ctx))
	}
	_, found, err := e.find(ctx, v, vm)
	if err != nil {
		release()
		return nil, false, err
	}
	return release, found, nil
}

// Describe implements executor.Describer: the VM exists while its record or
// its VMM does, and runs while vm.info reports it booted.
func (e *Executor) Describe(ctx context.Context, vm string) (executor.VMState, error) {
	v, err := e.vmmOnly()
	if err != nil {
		return executor.VMState{}, err
	}
	_, ok, err := e.rec.read(vm)
	if err != nil {
		return executor.VMState{}, err
	}
	st, err := e.read(ctx, v, vm)
	if err != nil {
		return executor.VMState{Exists: true}, err
	}
	if !ok && !st.found {
		return executor.VMState{}, nil
	}
	return executor.VMState{Exists: true, Running: st.running()}, nil
}

// StopAll implements executor.Stopper: every running VM gets its power
// button, then, once ShutdownWait passed (or ctx ended), every VMM still
// found is killed.
func (e *Executor) StopAll(ctx context.Context) error {
	// The network reconcile stops first: it never activates again a TAP
	// of a VM being stopped.
	e.stopping.Store(true)
	// Stopping every VM changes what a residue scan lists.
	e.mutated()
	defer e.mutated()
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	all, err := e.rec.all()
	if err != nil {
		return err
	}
	var errs []error
	pressed := map[string]bool{}
	for vm := range all {
		st, err := e.read(ctx, v, vm)
		if err != nil || !st.running() {
			errs = append(errs, err)
			continue
		}
		c, err := e.client(vm)
		if err == nil {
			err = c.PowerButton(ctx)
			c.Close()
		}
		errs = append(errs, err)
		pressed[vm] = err == nil
	}
	_ = e.poll(ctx, e.o.ShutdownWait, ErrShutdownTimeout, func(ctx context.Context) (bool, error) {
		for vm, p := range pressed {
			if st, err := e.read(ctx, v, vm); p && (err != nil || st.running()) {
				return false, nil
			}
		}
		return true, nil
	})
	// The kills run even when ctx ended, each VM's bounded by PowerOffWait.
	// Every VMM still running is asked to exit first (vmm.shutdown), so a
	// slow one never keeps the others from being asked.
	kctx := context.WithoutCancel(ctx)
	left := map[string]error{}
	// Each VM is handled under its lock when it can be had within one
	// PowerOffWait for all of them (a reconcile in progress ends first); the
	// locks are held until the kills are done, and the kills run regardless.
	lctx, lcancel := context.WithTimeout(kctx, e.o.PowerOffWait)
	defer lcancel()
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for vm := range all {
		if release, locked := e.vmLocks.acquire(lctx, vm, false); locked {
			releases = append(releases, release)
		}
		fctx, cancel := context.WithTimeout(kctx, e.o.PowerOffWait)
		_, found, err := e.find(fctx, v, vm)
		cancel()
		if err != nil || found {
			left[vm] = err
		}
	}
	if !guard.Off(guard.CHStopAllShutdownEveryVMM) {
		for vm := range left {
			if c, err := e.client(vm); err == nil {
				sctx, cancel := context.WithTimeout(kctx, e.o.PowerOffWait)
				_ = c.ShutdownVMM(sctx)
				cancel()
				c.Close()
			}
		}
	}
	for vm, ferr := range left {
		vctx, cancel := context.WithTimeout(kctx, e.o.PowerOffWait)
		errs = append(errs, ferr, e.kill(vctx, vm))
		cancel()
	}
	return errors.Join(errs...)
}

// Traces implements executor.TraceScanner: a VM record whose launch was op's
// is an operation trace, a VM record (or a uid claim) of op's VM and
// binding is a Create's placement trace, and the storage's traces. It reads
// files replaced by a rename and takes no lock a step holds.
func (e *Executor) Traces(ctx context.Context, op executor.Operation) (executor.Trace, error) {
	if err := ctx.Err(); err != nil {
		return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
	}
	all, err := e.rec.all()
	if err != nil {
		return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
	}
	opHex, b := hex.EncodeToString(op.OpID), hex.EncodeToString(op.BindingID)
	var t executor.Trace
	for _, r := range all {
		if r.LaunchOp == opHex {
			t.Op = true
		}
	}
	if op.Kind == providerv1.OperationKind_OPERATION_KIND_CREATE {
		if r, ok := all[op.VMUID]; ok && r.Binding == b {
			t.Placement = true
		}
		if _, c, ok, err := e.rec.claimOf(op.VMUID); err != nil {
			return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
		} else if ok && c.Binding == b {
			t.Placement = true
		}
	}
	e.mu.Lock()
	s := e.storage
	e.mu.Unlock()
	if s == nil {
		return t, ErrNotAttached
	}
	st, err := s.Traces(ctx, op)
	if err != nil {
		return t, err
	}
	return executor.Trace{Op: t.Op || st.Op, Placement: t.Placement || st.Placement}, nil
}

// SerialTail returns the last n bytes (at most the serial bound) of vm's
// serial output, for evidence and debugging. It is never put into a
// Kubernetes status.
func (e *Executor) SerialTail(vm string, n int64) ([]byte, error) {
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return nil, err
	}
	return serialTail(dir, n, e.o.SerialMaxBytes)
}

// TrimSerial trims every VM's serial output and VMM log to the serial
// bound.
func (e *Executor) TrimSerial() error {
	entries, err := os.ReadDir(e.o.RuntimeDir)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: list the runtime directory: %w", err)
	}
	var errs []error
	for _, en := range entries {
		if !en.IsDir() || !vmUIDRE.MatchString(en.Name()) {
			continue
		}
		dir := filepath.Join(e.o.RuntimeDir, en.Name())
		errs = append(errs, trimSerial(dir, e.o.SerialMaxBytes), trimOutput(dir, LogFileName, e.o.SerialMaxBytes))
	}
	return errors.Join(errs...)
}

// RunMaintenance trims the serial outputs every SerialTrimEvery until ctx
// ends.
func (e *Executor) RunMaintenance(ctx context.Context) {
	t := time.NewTicker(e.o.SerialTrimEvery)
	defer t.Stop()
	for {
		_ = e.TrimSerial()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
