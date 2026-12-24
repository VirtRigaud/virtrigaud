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

package cloudhypervisor_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
)

// fakeProc is one fake VMM: an in-process cloud-hypervisor API server on
// the VMM's socket, with the VM's state, and the OFD locks it takes on the
// disks at vm.boot (as cloud-hypervisor does).
type fakeProc struct {
	pid    int32
	vm     string
	srv    *http.Server
	spawn  ch.VMSpawn
	serial *os.File

	mu      sync.Mutex
	state   string // "", Created, Running, Shutdown
	cfg     json.RawMessage
	locks   []*os.File
	exited  bool
	reboots int
	// uid is the process's uid as /proc shows it: 0 while the launcher
	// runs (duringSpawn), then the VM's.
	uid uint32
	// nets are the NICs vm.add-net added, with the descriptors received.
	nets []fakeNIC
}

// fakeNIC is one vm.add-net the fake VMM accepted.
type fakeNIC struct {
	cfg ch.NetConfig
	fds []*os.File
}

// fakeVMM is the VMM interface over fake VMMs. Fault knobs are set by the
// tests.
type fakeVMM struct {
	t *testing.T

	mu       sync.Mutex
	procs    map[string]*fakeProc
	leaves   map[string]uint64
	nextPID  int32
	spawns   int // successful spawns
	attempts int // spawn calls
	kills    int
	removes  int
	// populated counts spawns refused because a VMM of the VM lived.
	populated int

	// Faults.
	findErr   error
	findUIDs  []uint32
	removeErr error
	killNoop  bool // Kill answers nil and kills nothing
	// down stops the vmm helper: every call that needs it is refused at its
	// socket. An empty leaf is still read (the agent reads it itself).
	down bool
	// killLost and probeLost lose each Kill and Probe after it was sent (the
	// helper dies before it serves it): nothing is killed.
	killLost, probeLost bool
	// beforeKill, beforeRemove and onButton, when set, run before each Kill
	// and Remove, and once the power button was pressed (outside the lock).
	beforeKill, beforeRemove, onButton func()
	// buttons counts the power button presses.
	buttons int
	// afterKill, when set, runs after each Kill (outside the lock).
	afterKill    func()
	ignoreButton bool // the guest ignores the power button
	infoHang     bool // vm.info never answers
	infoStatus   int  // vm.info answers this status
	infoHuge     bool // vm.info answers an oversized body
	failCreate   bool // vm.create answers 500
	failSpawn    bool // the spawn fails with no process started (the helper died during it)
	noLock       bool // vm.boot takes no disk lock
	addNetDrop   bool // vm.add-net answers 204 and keeps nothing
	addNetFail   bool // vm.add-net answers 500
	// addNetFailID and addNetDropID make vm.add-net of the NIC with that
	// id answer 500, or answer 204 and keep nothing.
	addNetFailID, addNetDropID string
	shutdownLost               bool // vmm.shutdown exits the VMM before it answers (v55: a fatal vCPU stop or thread join during shutdown exits 1)
	// shutdownStuck are the VMs whose VMM answers vmm.shutdown and does not
	// exit (a slow or hung VMM).
	shutdownStuck map[string]bool
	// shutdownDelay is how long a VMM takes to exit after vmm.shutdown.
	shutdownDelay time.Duration
	addNets       int // vm.add-net calls
	// lostSpawns is how many more spawns are lost to the helper
	// (ErrHelperLost) before any process starts; lostAfterStart makes them
	// start the VMM first (the answer is lost, the VMM runs).
	lostSpawns     int
	lostAfterStart bool
	// probeFails is how many more Probe calls fail (the helper is still
	// down); probes counts the calls.
	probeFails int
	probes     int
	// leafCap, when positive, is the host's VM leaf cap: EnsureLeaf of a new
	// leaf beyond it is refused with executor.ErrNoCapacity.
	leafCap int
	// leafCalls counts EnsureLeaf calls.
	leafCalls  int
	lastSpawn  ch.VMSpawn
	lastSocket string
	// walkEvery, when positive, makes Find answer like the real adapter
	// over the vmm helper's shared scan: an empty leaf is not found (the
	// fence's own read); a populated one is looked up in one walk of the
	// processes, shared by every VM for walkEvery, and a process of another
	// uid in it is unknown.
	walkEvery time.Duration
	walk      map[string]uint32
	walkAt    time.Time
	// duringSpawn, when set, runs once a spawn's process is in its leaf
	// and before it is the VMM (it still runs as the launcher, uid 0).
	duringSpawn func(vm string)
}

func newFakeVMM(t *testing.T) *fakeVMM {
	return &fakeVMM{t: t, procs: map[string]*fakeProc{}, leaves: map[string]uint64{}, nextPID: 1000}
}

var _ ch.VMM = (*fakeVMM)(nil)

func (f *fakeVMM) EnsureLeaf(_ context.Context, vm string, uid uint32, mem uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leafCalls++
	if uid == 0 {
		return errors.New("fake: no VM uid")
	}
	if _, ok := f.leaves[vm]; !ok && f.leafCap > 0 && len(f.leaves) >= f.leafCap {
		return fmt.Errorf("fake: create the VM leaf: %w: OUT_OF_RANGE (leaf_count)", executor.ErrNoCapacity)
	}
	f.leaves[vm] = mem
	return nil
}

// errHelperDown is a call refused at the stopped helper's socket.
var errHelperDown = fmt.Errorf("%w: fake: %w", executor.ErrHelperUnavailable, unix.ECONNREFUSED)

// errHelperLostAnswer is a call whose helper died before it answered.
var errHelperLostAnswer = fmt.Errorf("%w: fake: %w", executor.ErrHelperUnavailable, io.EOF)

// setDown stops or starts the vmm helper.
func (f *fakeVMM) setDown(down bool) { f.knobs(func(f *fakeVMM) { f.down = down }) }

// hook runs the hook that get returns, if any, outside the lock.
func (f *fakeVMM) hook(get func() func()) {
	f.mu.Lock()
	h := get()
	f.mu.Unlock()
	if h != nil {
		h()
	}
}

func (f *fakeVMM) Probe(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if f.probeLost {
		return errHelperLostAnswer
	}
	if f.down {
		return errHelperDown
	}
	if f.probeFails > 0 {
		f.probeFails--
		return errors.New("fake: the helper does not answer")
	}
	return nil
}

func (f *fakeVMM) Spawn(_ context.Context, s ch.VMSpawn) (ch.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.failSpawn {
		return ch.Process{}, errors.New("fake: the helper connection closed during SPAWN")
	}
	lost := f.lostSpawns > 0
	if lost {
		f.lostSpawns--
		if !f.lostAfterStart {
			return ch.Process{}, fmt.Errorf("fake: SPAWN: %w: %w", ch.ErrHelperLost, io.EOF)
		}
	}
	if _, ok := f.leaves[s.VMUID]; !ok {
		return ch.Process{}, errors.New("fake: no leaf")
	}
	if _, ok := f.procs[s.VMUID]; ok {
		f.populated++
		return ch.Process{}, errors.New("fake: the leaf is populated")
	}
	if s.Serial == nil || s.Log == nil {
		return ch.Process{}, errors.New("fake: no serial or log pipe")
	}
	// Like the helper: the serial output and the log must be pipes, never
	// files; and non-blocking write ends, so that a full pipe never stalls
	// the VMM.
	for _, f := range []*os.File{s.Serial, s.Log} {
		if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			return ch.Process{}, errors.New("fake: the serial output or the log is not a pipe")
		}
		raw, err := rawFD(f)
		if err != nil {
			return ch.Process{}, err
		}
		if fl, err := unix.FcntlInt(uintptr(raw), unix.F_GETFL, 0); err != nil || fl&unix.O_NONBLOCK == 0 {
			return ch.Process{}, errors.New("fake: the serial output or the log is a blocking write end")
		}
	}
	serial, err := dupFile(s.Serial)
	if err != nil {
		return ch.Process{}, err
	}
	f.nextPID++
	p := &fakeProc{pid: f.nextPID, vm: s.VMUID, spawn: s, serial: serial}
	if s.APIListener == nil {
		_ = serial.Close()
		return ch.Process{}, errors.New("fake: no API listener")
	}
	// The VMM serves the agent's listening socket (--api-socket fd=N),
	// never listening itself.
	ln, err := net.FileListener(s.APIListener)
	if err != nil {
		_ = serial.Close()
		return ch.Process{}, err
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = serial.Close()
		return ch.Process{}, errors.New("fake: the API listener is not a unix listener")
	}
	f.lastSocket = ln.Addr().String()
	p.srv = &http.Server{Handler: f.handler(p), // #nosec G112 -- a test server on a unix socket
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, fdConnKey{}, c) }}
	go func() { _ = p.srv.Serve(fdListener{uln}) }()
	f.procs[s.VMUID] = p
	if hook := f.duringSpawn; hook != nil {
		f.mu.Unlock()
		hook(s.VMUID)
		f.mu.Lock()
	}
	p.uid = s.UnixUID
	f.spawns++
	f.lastSpawn = s
	if lost {
		// The VMM started; its answer was lost with the helper.
		return ch.Process{}, fmt.Errorf("fake: SPAWN: %w: %w", ch.ErrHelperLost, io.EOF)
	}
	return ch.Process{PID: p.pid, StartTime: uint64(p.pid) * 7}, nil
}

// rawFD reads f's descriptor number without (*os.File).Fd, which would make
// a non-blocking descriptor blocking.
func rawFD(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil {
		return -1, err
	}
	return fd, nil
}

func dupFile(f *os.File) (*os.File, error) {
	raw, err := rawFD(f)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Dup(raw)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), f.Name()), nil
}

func (f *fakeVMM) Find(_ context.Context, vm string, uid uint32) (ch.Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findUIDs = append(f.findUIDs, uid)
	if f.findErr != nil {
		return ch.Process{}, false, f.findErr
	}
	p, ok := f.procs[vm]
	if !ok {
		return ch.Process{}, false, nil
	}
	if f.down {
		return ch.Process{}, false, errHelperDown
	}
	if f.walkEvery > 0 {
		if now := time.Now(); f.walk == nil || now.Sub(f.walkAt) >= f.walkEvery {
			f.walk, f.walkAt = map[string]uint32{}, now
			for name, q := range f.procs {
				f.walk[name] = q.uid
			}
		}
		got, listed := f.walk[vm]
		switch {
		case !listed:
			return ch.Process{}, false, fmt.Errorf("fake: the leaf of %s is populated but the scan lists no process in it", vm)
		case got != uid:
			return ch.Process{}, false, fmt.Errorf("fake: the VMM of %s runs as uid %d, not %d", vm, got, uid)
		}
		return ch.Process{PID: p.pid, StartTime: uint64(p.pid) * 7}, true, nil
	}
	// Like the real adapter: a process of another uid is unknown.
	if p.spawn.UnixUID != uid {
		return ch.Process{}, false, fmt.Errorf("fake: the VMM of %s runs as %d, not %d", vm, p.spawn.UnixUID, uid)
	}
	return ch.Process{PID: p.pid, StartTime: uint64(p.pid) * 7}, true, nil
}

// present reports whether a process lives in vm's leaf, whatever its uid
// (the fake storage's own view).
func (f *fakeVMM) present(vm string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.procs[vm]
	return ok
}

func (f *fakeVMM) Remove(_ context.Context, vm string) error {
	f.hook(func() func() { return f.beforeRemove })
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errHelperDown
	}
	if f.removeErr != nil {
		return f.removeErr
	}
	if _, ok := f.procs[vm]; ok {
		return errors.New("fake: the leaf is populated")
	}
	delete(f.leaves, vm)
	f.removes++
	return nil
}

// hasLeaf reports whether vm's leaf exists.
func (f *fakeVMM) hasLeaf(vm string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.leaves[vm]
	return ok
}

func (f *fakeVMM) removeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.removes
}

func (f *fakeVMM) Kill(ctx context.Context, vm string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.hook(func() func() { return f.beforeKill })
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		return fmt.Errorf("%w: %w", ch.ErrKillNotSent, errHelperDown)
	}
	if f.killLost {
		f.mu.Unlock()
		return errHelperLostAnswer
	}
	f.kills++
	noop := f.killNoop
	p := f.procs[vm]
	after := f.afterKill
	f.mu.Unlock()
	if after != nil {
		defer after()
	}
	if noop || p == nil {
		return nil
	}
	f.exit(p)
	return nil
}

// exit ends p: its locks and serial descriptor are closed and its server
// stops.
func (f *fakeVMM) exit(p *fakeProc) {
	f.mu.Lock()
	if f.procs[p.vm] == p {
		delete(f.procs, p.vm)
	}
	f.mu.Unlock()
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.exited = true
	for _, l := range p.locks {
		_ = l.Close()
	}
	p.locks = nil
	_ = p.serial.Close()
	for _, n := range p.nets {
		for _, f := range n.fds {
			_ = f.Close()
		}
	}
	p.mu.Unlock()
	go func() { _ = p.srv.Close() }()
}

// fdConnKey keys the accepted connection in a request's context.
type fdConnKey struct{}

// fdListener accepts connections that keep the descriptors received with
// their data, as cloud-hypervisor's HTTP server does (SCM_RIGHTS).
type fdListener struct{ *net.UnixListener }

// Accept implements net.Listener.
func (l fdListener) Accept() (net.Conn, error) {
	c, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	return &fdConn{UnixConn: c}, nil
}

// fdConn is a connection that collects received descriptors.
type fdConn struct {
	*net.UnixConn
	mu  sync.Mutex
	fds []*os.File
}

// Read implements net.Conn.
func (c *fdConn) Read(b []byte) (int, error) {
	oob := make([]byte, unix.CmsgSpace(4*4))
	n, oobn, _, _, err := c.ReadMsgUnix(b, oob)
	if oobn > 0 {
		if msgs, perr := unix.ParseSocketControlMessage(oob[:oobn]); perr == nil {
			for _, m := range msgs {
				if fds, perr := unix.ParseUnixRights(&m); perr == nil {
					c.mu.Lock()
					for _, fd := range fds {
						c.fds = append(c.fds, os.NewFile(uintptr(fd), "received"))
					}
					c.mu.Unlock()
				}
			}
		}
	}
	return n, err
}

// take returns and forgets the received descriptors.
func (c *fdConn) take() []*os.File {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.fds
	c.fds = nil
	return out
}

func (f *fakeVMM) proc(vm string) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.procs[vm]
}

func (f *fakeVMM) knobs(fn func(f *fakeVMM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeVMM) counts() (spawns, attempts, kills, populated int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawns, f.attempts, f.kills, f.populated
}

func (f *fakeVMM) stopAll() {
	f.mu.Lock()
	var ps []*fakeProc
	for _, p := range f.procs {
		ps = append(ps, p)
	}
	f.mu.Unlock()
	for _, p := range ps {
		f.exit(p)
	}
}

// lockDisks takes an OFD lock on every disk of the VM's configuration (a
// write lock, a read lock for a read-only disk), as cloud-hypervisor does
// when it opens them at vm.boot.
func lockDisks(cfg json.RawMessage) ([]*os.File, error) {
	var c ch.VMConfig
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, err
	}
	var out []*os.File
	for _, d := range c.Disks {
		flag, typ := os.O_RDWR, int16(unix.F_WRLCK)
		if d.ReadOnly {
			flag, typ = os.O_RDONLY, unix.F_RDLCK
		}
		fh, err := os.OpenFile(d.Path, flag, 0) // #nosec G304 -- a test file
		if err != nil {
			return nil, err
		}
		lk := unix.Flock_t{Type: typ}
		if err := unix.FcntlFlock(fh.Fd(), unix.F_OFD_SETLK, &lk); err != nil {
			_ = fh.Close()
			return nil, err
		}
		out = append(out, fh)
	}
	return out, nil
}

func (f *fakeVMM) handler(p *fakeProc) http.Handler {
	mux := http.NewServeMux()
	knob := func(fn func() bool) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return fn()
	}
	mux.HandleFunc("GET /api/v1/vmm.ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"version":"v55.0","pid":%d}`, p.pid)
	})
	mux.HandleFunc("PUT /api/v1/vm.create", func(w http.ResponseWriter, r *http.Request) {
		if knob(func() bool { return f.failCreate }) {
			http.Error(w, "create refused", http.StatusInternalServerError)
			return
		}
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		p.cfg, p.state = b, ch.StateCreated
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.add-net", func(w http.ResponseWriter, r *http.Request) {
		conn, _ := r.Context().Value(fdConnKey{}).(*fdConn)
		var files []*os.File
		if conn != nil {
			files = conn.take()
		}
		var drop, fail bool
		var failID, dropID string
		knob(func() bool {
			f.addNets++
			drop, fail, failID, dropID = f.addNetDrop, f.addNetFail, f.addNetFailID, f.addNetDropID
			return false
		})
		var nc ch.NetConfig
		b, _ := io.ReadAll(r.Body)
		jerr := json.Unmarshal(b, &nc)
		fail = fail || (failID != "" && nc.ID == failID)
		drop = drop || (dropID != "" && nc.ID == dropID)
		if fail || jerr != nil || len(files) != 1 || nc.NumQueues != 2*len(files) {
			for _, f := range files {
				_ = f.Close()
			}
			http.Error(w, "add-net refused", http.StatusInternalServerError)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != ch.StateCreated || drop {
			for _, f := range files {
				_ = f.Close()
			}
			if drop {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusConflict)
			return
		}
		p.nets = append(p.nets, fakeNIC{cfg: nc, fds: files})
		var cfg map[string]json.RawMessage
		_ = json.Unmarshal(p.cfg, &cfg)
		var nets []ch.NetConfig
		for _, n := range p.nets {
			nets = append(nets, n.cfg)
		}
		cfg["net"], _ = json.Marshal(nets)
		p.cfg, _ = json.Marshal(cfg)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.boot", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != ch.StateCreated && p.state != ch.StateShutdown {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if !knob(func() bool { return f.noLock }) {
			locks, err := lockDisks(p.cfg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			p.locks = locks
		}
		p.state = ch.StateRunning
		_, _ = p.serial.WriteString("fake firmware: booting " + p.vm + "\n")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/vm.info", func(w http.ResponseWriter, r *http.Request) {
		var hang, huge bool
		var status int
		knob(func() bool { hang, huge, status = f.infoHang, f.infoHuge, f.infoStatus; return false })
		switch {
		case hang:
			<-r.Context().Done()
			return
		case status != 0:
			w.WriteHeader(status)
			return
		case huge:
			_, _ = w.Write([]byte(`{"state":"Running","pad":"` + strings.Repeat("x", ch.MaxResponseBytes) + `"}`))
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"state":%q,"config":%s,"memory_actual_size":1}`, p.state, p.cfg)
	})
	mux.HandleFunc("PUT /api/v1/vm.power-button", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		st := p.state
		p.mu.Unlock()
		if st != ch.StateRunning {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.knobs(func(f *fakeVMM) { f.buttons++ })
		f.hook(func() func() { return f.onButton })
		w.WriteHeader(http.StatusNoContent)
		if !knob(func() bool { return f.ignoreButton }) {
			// The guest powers off: the VMM exits.
			go f.exit(p)
		}
	})
	mux.HandleFunc("PUT /api/v1/vm.reboot", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.state != ch.StateRunning {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		p.reboots++
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vmm.shutdown", func(w http.ResponseWriter, _ *http.Request) {
		if knob(func() bool { return f.shutdownLost }) {
			// The VMM exits during the shutdown, before it answers: the
			// connection closes with no response.
			f.exit(p)
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
		if !knob(func() bool { return f.shutdownStuck[p.vm] }) {
			f.mu.Lock()
			d := f.shutdownDelay
			f.mu.Unlock()
			go func() {
				time.Sleep(d)
				f.exit(p)
			}()
		}
	})
	return mux
}

// fakeStorage is the executor's storage over plain files: a binding is a
// root disk and a seed in a directory, with its VM uid; Boot refuses while
// the fake VMM finds a VMM of the VM (the fence), and its handle checks the
// VMM's locks with F_OFD_GETLK like the real one.
type fakeStorage struct {
	dir string
	vmm *fakeVMM

	mu       sync.Mutex
	bindings map[string]fakeBinding
	prepared map[string]bool
	// seeds is the seed content each VM's binding was prepared with.
	seeds    map[string]*binding.SeedContent
	boots    int
	open     int // handles neither released nor aborted
	released int
	aborted  int
	live     []*fakeHandle
	// notPerformed makes a prepare with a request fail definitely, nothing
	// of the binding made (a pool not ready, no space, an image failure).
	notPerformed bool
	// prepareErr, when set, makes a prepare with a request fail with it
	// (not a definite refusal), nothing of the binding made.
	prepareErr error
	// deleteHeld is set by a delete begun while the vmm helper was down: like
	// the bindings, it then holds, undecided, until a restart.
	deleteHeld bool
}

// crash drops every open handle, as the death of the agent's process does
// (its descriptors and its binding lock go with it).
func (s *fakeStorage) crash() {
	s.mu.Lock()
	live := s.live
	s.live = nil
	s.mu.Unlock()
	for _, h := range live {
		h.once.Do(func() {
			h.closeFiles()
			s.mu.Lock()
			s.open--
			s.mu.Unlock()
		})
	}
}

type fakeBinding struct {
	binding string
	uid     uint32
}

func newFakeStorage(t *testing.T, vmm *fakeVMM) *fakeStorage {
	return &fakeStorage{dir: t.TempDir(), vmm: vmm, bindings: map[string]fakeBinding{}, prepared: map[string]bool{}}
}

var _ ch.Storage = (*fakeStorage)(nil)

func refKey(ref binding.StepRef) string { return hex.EncodeToString(ref.OpID) + fmt.Sprint(ref.Step) }

func (s *fakeStorage) vmDir(vm string) string { return filepath.Join(s.dir, vm) }

func (s *fakeStorage) PrepareBinding(_ context.Context, ref binding.StepRef, spec *binding.BindingSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if spec == nil {
		if s.prepared[refKey(ref)] {
			return nil
		}
		return errors.New("fake storage: no request")
	}
	if s.notPerformed {
		return fmt.Errorf("fake storage: no space: %w", executor.ErrNotPerformed)
	}
	if s.prepareErr != nil {
		return s.prepareErr
	}
	if err := os.MkdirAll(s.vmDir(spec.VMUID), 0o700); err != nil {
		return err
	}
	for name, size := range map[string]int64{"disk.raw": 1 << 16, "seed.iso": 4096} {
		if err := os.WriteFile(filepath.Join(s.vmDir(spec.VMUID), name), make([]byte, size), 0o600); err != nil {
			return err
		}
	}
	s.bindings[spec.VMUID] = fakeBinding{binding: hex.EncodeToString(spec.BindingID), uid: spec.VMUnixUID}
	if s.seeds == nil {
		s.seeds = map[string]*binding.SeedContent{}
	}
	s.seeds[spec.VMUID] = spec.Seed
	s.prepared[refKey(ref)] = true
	return nil
}

func (s *fakeStorage) ResolvePrepare(_ context.Context, ref binding.StepRef) (executor.Evidence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prepared[refKey(ref)] {
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceAbsent, nil
}

func (s *fakeStorage) DeleteBinding(_ context.Context, _ binding.StepRef, vm string, _ []byte) error {
	if s.vmm.present(vm) {
		return errors.New("fake storage: a VMM runs")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vmm.Probe(context.Background()) != nil {
		s.deleteHeld = true
		return errors.New("fake storage: the binding is held")
	}
	delete(s.bindings, vm)
	return os.RemoveAll(s.vmDir(vm))
}

func (s *fakeStorage) DeleteGoal(_ context.Context, _ binding.StepRef, vm string, _ []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteHeld {
		return false, errors.New("fake storage: the binding is held")
	}
	_, ok := s.bindings[vm]
	return !ok, nil
}

func (s *fakeStorage) Traces(_ context.Context, op executor.Operation) (executor.Trace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[op.VMUID]
	return executor.Trace{Placement: ok && b.binding == hex.EncodeToString(op.BindingID)}, nil
}

func (s *fakeStorage) Boot(_ context.Context, vm string, b []byte, uid uint32) (ch.BootHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boots++
	fb, ok := s.bindings[vm]
	switch {
	case !ok || fb.binding != hex.EncodeToString(b):
		return nil, fmt.Errorf("%w: fake storage: no binding", executor.ErrNotPerformed)
	case fb.uid != uid:
		return nil, fmt.Errorf("%w: fake storage: another VM uid", executor.ErrNotPerformed)
	}
	if s.vmm.present(vm) {
		return nil, fmt.Errorf("%w: fake storage: a VMM of the VM is present", executor.ErrNotPerformed)
	}
	h := &fakeHandle{s: s, disks: []binding.Attachment{
		{ID: "root", Path: filepath.Join(s.vmDir(vm), "disk.raw"), Size: 1 << 16},
		{ID: "seed", Path: filepath.Join(s.vmDir(vm), "seed.iso"), ReadOnly: true, Size: 4096},
	}}
	for _, d := range h.disks {
		f, err := os.Open(d.Path) // #nosec G304 -- a test file
		if err != nil {
			h.closeFiles()
			return nil, fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		h.files = append(h.files, f)
	}
	s.open++
	s.live = append(s.live, h)
	return h, nil
}

func (s *fakeStorage) handles() (boots, open, released, aborted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boots, s.open, s.released, s.aborted
}

func (s *fakeStorage) has(vm string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.bindings[vm]
	return ok
}

type fakeHandle struct {
	s         *fakeStorage
	disks     []binding.Attachment
	files     []*os.File
	once      sync.Once
	confirmed bool
}

func (h *fakeHandle) Disks() []binding.Attachment { return h.disks }

func (h *fakeHandle) ConfirmLocked(ctx context.Context) error {
	for {
		all := true
		for _, f := range h.files {
			lk := unix.Flock_t{Type: unix.F_WRLCK}
			if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lk); err != nil {
				return err
			}
			if lk.Type == unix.F_UNLCK {
				all = false
			}
		}
		if all {
			h.confirmed = true
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("fake handle: not locked: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (h *fakeHandle) closeFiles() {
	for _, f := range h.files {
		_ = f.Close()
	}
}

func (h *fakeHandle) Release() error {
	if !h.confirmed {
		return binding.ErrNotConfirmed
	}
	h.once.Do(func() {
		h.closeFiles()
		h.s.mu.Lock()
		h.s.open--
		h.s.released++
		h.s.mu.Unlock()
	})
	return nil
}

func (h *fakeHandle) Abort() {
	h.once.Do(func() {
		h.closeFiles()
		h.s.mu.Lock()
		h.s.open--
		h.s.aborted++
		h.s.mu.Unlock()
	})
}

// shortDir is a short temporary directory (a unix socket path is at most
// 107 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	// Not under the shared temporary directory: the executor refuses a
	// runtime directory below a directory others can write.
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	d, err := os.MkdirTemp(home, ".chx")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// seedOf is the seed content vm's binding was prepared with (nil: none).
func (s *fakeStorage) seedOf(vm string) *binding.SeedContent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seeds[vm]
}
