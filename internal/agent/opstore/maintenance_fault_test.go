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

package opstore_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Write faults inside maintenance.
//
// The matrix takes every maintenance operation of the operation store, fails
// one file call of it (a write with ENOSPC or EIO, a write cut short, an
// fsync with EIO, the creation of a file, the removal of one) on one target
// (the anchor log's append, its rotation, the store marker, a witness file,
// the quarantine file itself), restores the space, restarts the store as a
// power cut would, and compares what it finds with an oracle that is kept
// outside the store: the requests the test issued and what each call
// answered. The bbolt file itself is not behind the journal's file-system
// interface, so the database is the target of the real-errno tests in
// maintenance_fault_linux_test.go instead.
//
// Asserted, because the package documents it: a write or fsync that fails
// inside a commit, a rotation, a marker write or a witness creation
// quarantines the store with io_error and the call returns the loss; the
// operation never reports success. Asserted from the oracle after the
// restart: every acknowledged commit is present and at most one commit that
// was not acknowledged is; an acknowledged operation is still known; no
// once step ran twice; no operation that may have run is answered as
// definitely not performed; a quarantine stays in place across a second
// restart wherever one of its records reached the disk. Left open on
// purpose: which of the records of an unacknowledged commit are present
// (the store may be one commit ahead of its anchor log), the exact text of
// an error, the lost reason after a restart when a quarantine record was
// torn, and whether a failure to remove a witness quarantines (today it
// only fails the call).

// A fault column of the matrix.
const (
	fcENOSPC = "ENOSPC on write"
	fcEIO    = "EIO on write"
	fcShort  = "short write"
	fcSync   = "EIO on fsync"
	fcCreate = "ENOSPC on create"
	fcRemove = "EIO on removal"
)

var fcFaults = []string{fcENOSPC, fcEIO, fcShort, fcSync, fcCreate, fcRemove}

// A target row of the matrix.
const (
	tgDatabase   = "database"
	tgAnchor     = "anchor append"
	tgRotation   = "anchor rotation"
	tgMarker     = "marker"
	tgWitness    = "witness"
	tgQuarantine = "quarantine file"
)

var fcTargets = []string{tgDatabase, tgAnchor, tgRotation, tgMarker, tgWitness, tgQuarantine}

// The two ways a fault lasts.
const (
	modeOnce = "once" // one call fails, the space is there for the next
	modeFull = "full" // the volume is full: every later write, creation and fsync fails too
)

// The maintenance operations.
const (
	opAccept     = "accept"
	opStep       = "step"
	opTerminal   = "terminal"
	opWitness    = "witness create"
	opCompact    = "compact"
	opTrim       = "trim"
	opCursor     = "cursor"
	opFreeze     = "freeze"
	opActivate   = "activate"
	opDiscard    = "discard"
	opWitnessRm  = "witness removal"
	opClockFloor = "clock floor"
	opCheckpoint = "checkpoint"
	opEnrol      = "enrol"
)

// fcMatcher returns the path matcher of a target.
func fcMatcher(target string) func(string) bool {
	switch target {
	case tgAnchor:
		return journaltest.HasSuffix("/" + journal.AnchorFile)
	case tgRotation:
		return journaltest.HasSuffix("/anchor.log.next")
	case tgMarker:
		return journaltest.HasSuffix("/" + journal.MarkerFile)
	case tgWitness:
		return journaltest.Contains("/witness/")
	case tgQuarantine:
		return journaltest.HasSuffix("/" + journal.QuarantineFile)
	}
	return func(string) bool { return false }
}

// fcCall is the file call a fault column fails.
func fcCall(fault string) (op journaltest.Op, err error, partial bool) {
	switch fault {
	case fcENOSPC:
		return journaltest.OpWrite, syscall.ENOSPC, false
	case fcEIO:
		return journaltest.OpWrite, syscall.EIO, false
	case fcShort:
		return journaltest.OpWrite, syscall.ENOSPC, true
	case fcSync:
		return journaltest.OpSync, syscall.EIO, false
	case fcCreate:
		return journaltest.OpCreate, syscall.ENOSPC, false
	default:
		return journaltest.OpRemove, syscall.EIO, false
	}
}

// fcNever lists the (target, fault) pairs that cannot exist, and why.
var fcNever = map[[2]string]string{
	{tgDatabase, fcENOSPC}:   "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgDatabase, fcEIO}:      "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgDatabase, fcShort}:    "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgDatabase, fcSync}:     "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgDatabase, fcCreate}:   "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgDatabase, fcRemove}:   "the bbolt file is not behind the journal's file system: see the real-errno tests",
	{tgAnchor, fcCreate}:     "the anchor log is created at the first open, never in maintenance",
	{tgAnchor, fcRemove}:     "the anchor log is never removed",
	{tgRotation, fcRemove}:   "the rotation file is replaced by a rename, never removed by maintenance",
	{tgMarker, fcRemove}:     "the marker is never removed",
	{tgWitness, fcENOSPC}:    "a witness is created empty: it is never written",
	{tgWitness, fcEIO}:       "a witness is created empty: it is never written",
	{tgWitness, fcShort}:     "a witness is created empty: it is never written",
	{tgQuarantine, fcRemove}: "the quarantine file is never removed",
}

// fcOp is one maintenance operation of the matrix.
type fcOp struct {
	name string
	// hits: which of the calls an operation makes the fault takes, by order:
	// "first", "last" or "both" (one cell when they are the same call).
	hits   string
	fenced bool
	// rotate primes the anchor log to rotate at the first commit of the
	// operation when the target is the rotation.
	prep func(c *fcCase)
	act  func(c *fcCase) error
	// touches are the targets the operation writes to; a probe run checks
	// the list in both directions.
	touches []string
}

// fcDisk is what a run needs from the files under the store: to give the
// space back, to lose what is not durable, and to read what is there.
type fcDisk interface {
	Heal()
	Crash()
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]string, error)
}

// fcCase is one run: a store, the oracle and the counters.
type fcCase struct {
	t      *testing.T
	h      *harness
	disk   fcDisk
	opName string
	real   bool // the anchor log, markers and witnesses are real files

	rotateAt    int // anchor records at which the log rotates; 0: never
	afterStore  int // commits that reached the store file
	afterAnchor int // commits that were acknowledged
	baseSeq     uint64

	done      []opstore.Request // completed before the operation: acknowledged
	accepted  []opstore.Request // accepted before the operation: acknowledged
	own       []opstore.Request // the operation's own requests: not acknowledged
	discarded bool              // the done requests may have been discarded by the operation
	prev      []byte
	floor     uint64 // the last clock floor value tried
	floorAck  uint64 // the last one acknowledged
	session   []byte
}

const (
	fcAuditWindow = 4
	fcChunk       = 2
	fcCheckpoint  = 4
)

// newFcCase builds the harness with small bounds and counting hooks.
func newFcCase(t *testing.T, fenced bool) *fcCase {
	c := &fcCase{t: t}
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.AuditRetainEvents, o.DiscardChunk, o.FreezeChunk = fcAuditWindow, fcChunk, fcChunk
		o.Journal.CheckpointEvery = fcCheckpoint
		o.Journal.AnchorRotateBytes = 1 << 30
		if c.rotateAt > 0 {
			o.Journal.AnchorRotateBytes = int64(c.rotateAt) * journal.AnchorRecordSize
		}
		o.Fencing = fenced
		if c.real {
			o.Journal.FS = journal.OSFS{}
		}
		o.Journal.Hooks.Crash = func(p journal.Point) bool {
			switch p {
			case journal.PointAfterStoreCommit:
				c.afterStore++
			case journal.PointAfterAnchor:
				c.afterAnchor++
			}
			return false
		}
	}
	c.h, c.disk = h, h.mem
	return c
}

// anchorRecords is the number of records in the anchor log.
func (c *fcCase) anchorRecords() int {
	raw, err := c.h.mem.ReadFile(c.h.dir + "/" + journal.AnchorFile)
	if err != nil {
		return 0
	}
	return len(raw) / journal.AnchorRecordSize
}

// primeRotation makes the next commit rotate the anchor log.
func (c *fcCase) primeRotation(fenced bool) {
	restart := func() {
		// like the harness's restart, but the operations recovery returns
		// are not run: the ones the preparation accepted must stay open
		_ = c.h.s.Close()
		c.h.mem.Crash()
		c.h.crash = nil
		s := c.h.open()
		require.NoError(c.t, s.EstablishContinuity(context.Background()))
		_, err := s.Recover(context.Background())
		require.NoError(c.t, err)
		if fenced {
			c.session = fencingAttest(c.t, c.h, nil)
		}
	}
	c.rotateAt = 0
	restart()
	c.rotateAt = c.anchorRecords() + 1
	restart()
	require.Equal(c.t, c.rotateAt-1, c.anchorRecords(), "a restart appended to the anchor log")
}

// finish runs n Create operations to their end under the active enrolment.
func (c *fcCase) finish(n int) {
	for i := 0; i < n; i++ {
		r := c.h.req(fmt.Sprintf("vm-done-%d", i), rid(), kCreate, 1)
		c.h.do(r)
		c.done = append(c.done, r)
	}
}

// open accepts one request of kind on a VM that has been created, and keeps
// it as acknowledged.
func (c *fcCase) open(vm string, kind providerv1.OperationKind) opstore.Request {
	binding := rid()
	if kind != kCreate {
		create := c.h.req(vm, binding, kCreate, 1)
		c.h.do(create)
		c.done = append(c.done, create)
	}
	r := c.h.req(vm, binding, kind, 1)
	c.h.mustAccept(r)
	c.accepted = append(c.accepted, r)
	return r
}

// reenrol re-enrols and keeps the predecessor.
func (c *fcCase) reenrol() error {
	prev := c.h.enrol
	next := opstore.Enrolment{HostID: "host-1", ID: rid(), ProviderUID: c.h.provider, StartEpoch: c.h.start + 1}
	if err := c.h.s.Reenrol(context.Background(), next); err != nil {
		return err
	}
	c.prev = prev
	c.h.enrol, c.h.start = next.ID, next.StartEpoch
	return nil
}

// clockFloor commits the next clock floor record: floor-<n>, n counting up.
func (c *fcCase) clockFloor() error {
	c.floor++
	n := c.floor
	err := c.h.s.UpdateClockFloor(context.Background(), func([]byte) ([]byte, error) {
		return []byte(fmt.Sprintf("floor-%08d", n)), nil
	})
	if err == nil {
		c.floorAck = n
	}
	return err
}

// fcOps are the operations of the matrix.
var fcOps = []fcOp{
	{name: opAccept, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { c.finish(1) },
		act: func(c *fcCase) error {
			r := c.h.req("vm-new", rid(), kCreate, 1)
			c.own = append(c.own, r)
			d, err := c.h.s.Admit(context.Background(), r)
			if err == nil && d.Outcome != opstore.OutcomeAccepted {
				return fmt.Errorf("admit: outcome %v, want accepted", d.Outcome)
			}
			return err
		}},
	{name: opStep, hits: "first", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { c.own = append(c.own, c.open("vm-step", kPowerOff)) },
		act:  func(c *fcCase) error { return c.execute(c.own[0]) }},
	{name: opTerminal, hits: "last", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { c.own = append(c.own, c.open("vm-term", kPowerOff)) },
		act:  func(c *fcCase) error { return c.execute(c.own[0]) }},
	{name: opWitness, hits: "both", touches: []string{tgAnchor, tgRotation, tgWitness},
		prep: func(c *fcCase) { c.own = append(c.own, c.open("vm-wit", kCreate)) },
		act:  func(c *fcCase) error { return c.execute(c.own[0]) }},
	{name: opCompact, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { c.finish(6) },
		act: func(c *fcCase) error {
			_, err := c.h.s.Compact(context.Background(), fcChunk)
			return err
		}},
	{name: opTrim, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) {
			c.finish(6)
			require.NoError(c.t, c.h.s.PersistAuditCursor(context.Background()))
		},
		act: func(c *fcCase) error {
			_, err := c.h.s.TrimAudit(context.Background(), fcChunk)
			return err
		}},
	{name: opCursor, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { c.finish(3) },
		act:  func(c *fcCase) error { return c.h.s.PersistAuditCursor(context.Background()) }},
	{name: opFreeze, hits: "both", touches: []string{tgAnchor, tgRotation, tgMarker},
		prep: func(c *fcCase) {
			c.finish(3)
			c.discarded = true
			// open operations, which the freeze takes in chunks
			for i := 0; i < 5; i++ {
				c.open(fmt.Sprintf("vm-open-%d", i), kCreate)
			}
		},
		act: func(c *fcCase) error { return c.reenrol() }},
	{name: opActivate, hits: "both", fenced: true, touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) {},
		act: func(c *fcCase) error {
			_, err := c.h.s.Activate(context.Background(), opstore.ActivateRequest{Session: c.session,
				Grant: grant(c.h, testFloor+1, c.h.holder, 1, 2)})
			return err
		}},
	{name: opDiscard, hits: "both", touches: []string{tgAnchor, tgRotation, tgWitness},
		prep: func(c *fcCase) {
			c.finish(6)
			c.discarded = true
			require.NoError(c.t, c.reenrol())
			require.NoError(c.t, c.h.s.ConfirmFreeze(context.Background(), c.prev))
			require.True(c.t, c.h.s.Discarding())
		},
		act: func(c *fcCase) error {
			_, err := c.h.s.Compact(context.Background(), fcChunk)
			return err
		}},
	{name: opWitnessRm, hits: "both", touches: []string{tgAnchor, tgRotation, tgWitness},
		prep: func(c *fcCase) {
			c.finish(3)
			c.discarded = true
			require.NoError(c.t, c.reenrol())
		},
		act: func(c *fcCase) error { return c.h.s.ConfirmFreeze(context.Background(), c.prev) }},
	{name: opClockFloor, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) { require.NoError(c.t, c.clockFloor()) },
		act:  func(c *fcCase) error { return c.clockFloor() }},
	{name: opCheckpoint, hits: "both", touches: []string{tgAnchor, tgRotation},
		prep: func(c *fcCase) {
			for c.h.s.Position().Seq%fcCheckpoint != fcCheckpoint-1 {
				require.NoError(c.t, c.clockFloor())
			}
		},
		act: func(c *fcCase) error { return c.clockFloor() }},
	{name: opEnrol, hits: "both", touches: []string{tgAnchor, tgRotation, tgMarker},
		prep: func(c *fcCase) {},
		act: func(c *fcCase) error {
			return c.h.s.Enrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: c.h.enrol, ProviderUID: c.h.provider,
				InstallID: rid(), StartEpoch: c.h.start})
		}},
}

func (c *fcCase) execute(r opstore.Request) error {
	_, err := c.h.s.Execute(context.Background(), ref(r), nil)
	return err
}

// build opens the store of the operation and runs its preparation; every
// call of it is acknowledged.
func (c *fcCase) build(op fcOp, rotation bool) {
	h := c.h
	c.opName = op.name
	switch {
	case op.name == opEnrol:
		h.boot()
	case op.fenced:
		h.boot()
		require.NoError(c.t, h.s.Enrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider,
			InstallID: testInstall, StartEpoch: h.start, FenceFloor: testFloor}))
		c.session = fencingAttest(c.t, h, nil)
	default:
		h.fresh()
	}
	op.prep(c)
	if rotation {
		c.primeRotation(op.fenced)
	}
	c.afterStore, c.afterAnchor = 0, 0
	c.baseSeq = h.s.Position().Seq
	h.mem.ResetCalls()
}

// fcCalls are the file calls an operation made, by target and call.
type fcCalls map[[2]string]int

// probe runs the operation with no fault and counts its file calls.
func probe(t *testing.T, op fcOp, rotation bool) fcCalls {
	c := newFcCase(t, op.fenced)
	c.build(op, rotation)
	require.NoError(t, op.act(c), "%s: the probe run failed", op.name)
	out := fcCalls{}
	for _, tg := range []string{tgAnchor, tgRotation, tgMarker, tgWitness} {
		for _, call := range []journaltest.Op{journaltest.OpCreate, journaltest.OpWrite, journaltest.OpSync, journaltest.OpRemove, journaltest.OpRename} {
			if n := c.h.mem.Calls(call, fcMatcher(tg)); n > 0 {
				out[[2]string{tg, string(call)}] = n
			}
		}
	}
	return out
}

// touched is the set of targets a probe saw written to.
func (p fcCalls) touched(target string) bool {
	for k, n := range p {
		if k[0] == target && n > 0 {
			return true
		}
	}
	return false
}

// hitsOf returns the indexes of the calls the fault takes.
func hitsOf(mode string, n int) []int {
	switch {
	case n <= 1 || mode == "first":
		return []int{0}
	case mode == "last":
		return []int{n - 1}
	}
	return []int{0, n - 1}
}

// fcAbsent lists the (operation, target, fault) cells whose file call the
// operation never makes although it writes to the target.
var fcAbsent = map[[3]string]string{
	{opWitness, tgWitness, fcRemove}:   "creating a witness removes none",
	{opFreeze, tgMarker, fcCreate}:     "the marker exists already: it is rewritten, not created",
	{opEnrol, tgMarker, fcCreate}:      "the marker exists already: it is rewritten, not created",
	{opDiscard, tgWitness, fcSync}:     "removing witnesses neither creates nor syncs a file",
	{opDiscard, tgWitness, fcCreate}:   "removing witnesses neither creates nor syncs a file",
	{opWitnessRm, tgWitness, fcSync}:   "removing witnesses neither creates nor syncs a file",
	{opWitnessRm, tgWitness, fcCreate}: "removing witnesses neither creates nor syncs a file",
}

// fcResult is what one cell observed.
type fcResult struct {
	lostNow     journal.LostReason // in-process, after the fault
	err         error
	restartLost journal.LostReason // after the restart ("" when the store carries on)
	evidence    bool               // a quarantine record reached the disk
}

// quarantineEvidence reports whether the files hold a quarantine record: the
// quarantine file, or a quarantine record in the anchor log.
func quarantineEvidence(d fcDisk, dir string) (file, anchor bool) {
	if b, err := d.ReadFile(dir + "/" + journal.QuarantineFile); err == nil && len(b) > 0 {
		file = true
	}
	if raw, err := d.ReadFile(dir + "/" + journal.AnchorFile); err == nil {
		// at every offset: a record appended after a torn one is not at a
		// multiple of the record size
		for i := 0; i+journal.AnchorRecordSize <= len(raw); i++ {
			if r, err := journal.DecodeAnchorRecord(raw[i : i+journal.AnchorRecordSize]); err == nil && r.Type == journal.AnchorQuarantine {
				anchor = true
			}
		}
	}
	return file, anchor
}

// cellSpec names one run of the matrix.
type cellSpec struct {
	op     fcOp
	target string
	fault  string
	mode   string
	hit    int
	// keep: the restart is a process restart that keeps what the kernel
	// had in its cache, not a power cut that drops what was not synced.
	keep bool
	// low: the free space is measured below the reserve when the fault
	// comes, as on a volume that fills up.
	low bool
}

func (s cellSpec) String() string {
	restart := "powercut"
	if s.keep {
		restart = "processrestart"
	}
	if s.low {
		restart += "/lowdisk"
	}
	return fmt.Sprintf("%s/%s/%s/%s/hit%d/%s", s.op.name, s.target, s.fault, s.mode, s.hit, restart)
}

// runCell runs one cell and checks the oracle.
func runCell(t *testing.T, s cellSpec) fcResult {
	c := newFcCase(t, s.op.fenced)
	c.build(s.op, s.target == tgRotation)
	h := c.h
	call, errno, partial := fcCall(s.fault)
	switch s.target {
	case tgQuarantine:
		// A first failure quarantines the store; the fault under test is
		// then the write of the quarantine file.
		h.mem.Inject(journaltest.Fault{Op: journaltest.OpSync, Match: fcMatcher(tgAnchor), Skip: s.hit, Err: syscall.EIO})
		h.mem.Inject(journaltest.Fault{Op: call, Match: fcMatcher(tgQuarantine), Err: errno, Partial: partial})
	default:
		h.mem.Inject(journaltest.Fault{Op: call, Match: fcMatcher(s.target), Skip: s.hit, Err: errno, Partial: partial, Sticky: s.mode == modeFull})
	}
	if s.low {
		h.disk.free(0, 0)
	}
	res := fcResult{}
	res.err = s.op.act(c)
	require.Zero(t, h.mem.Pending(), "%s: the fault never fired: the cell did nothing", s)
	require.Error(t, res.err, "%s: the operation was acknowledged although a file call failed", s)
	st, why := h.s.Journal().State()
	if s.fault != fcRemove {
		require.Equal(t, journal.StateLost, st, "%s: the store is not quarantined after a failed write (err %v)", s, res.err)
		require.Equal(t, journal.LostIOError, why, "%s", s)
		require.ErrorIs(t, res.err, journal.ErrLost, "%s: the failed call does not report the loss", s)
	}
	if st == journal.StateLost {
		res.lostNow = why
		// bbolt's in-memory state after a failed commit is not trusted: no
		// read is served through it until the store is reopened
		require.Error(t, h.s.Journal().View(context.Background(), func(*journal.Tx) error { return nil }),
			"%s: a read was served through the store after its I/O failure", s)
	}
	if s.fault == fcRemove && s.op.name == opWitnessRm {
		left, err := h.mem.ReadDir(fmt.Sprintf("%s/witness/%x", h.dir, c.prev))
		require.NoError(t, err, s.String())
		require.NotEmpty(t, left, "%s: the failed removal left no witness: the cell did nothing", s)
	}
	ack := c.baseSeq + uint64(c.afterAnchor)
	return c.verify(s, res, ack)
}

// verify restarts the store with the space back and compares it with the
// oracle.
func (c *fcCase) verify(s cellSpec, res fcResult, ack uint64) fcResult {
	t, h := c.t, c.h
	ctx := context.Background()
	c.disk.Heal()
	h.disk.plenty()
	_ = h.s.Close()
	c.restartDisk(s)
	h.crash = nil
	file, anchor := quarantineEvidence(c.disk, h.dir)
	res.evidence = file || anchor
	if res.lostNow != "" && s.mode == modeOnce {
		require.True(t, res.evidence, "%s: one failed write left no quarantine record on the disk", s)
	}
	qfile, qerr := c.disk.ReadFile(h.dir + "/" + journal.QuarantineFile)
	torn := s.fault == fcShort

	opened := h.open()
	state, why := opened.Journal().State()
	if res.evidence {
		require.Equal(t, journal.StateLost, state, "%s: a quarantine record was on the disk and the store opened (%v)", s, why)
	}
	if file && !torn && string(qfile) == string(journal.LostIOError) {
		require.Equal(t, journal.LostIOError, why, "%s", s)
	}
	if state == journal.StateLost {
		res.restartLost = why
		// an open that finds the loss writes every missing quarantine
		// record again, so that no restart lifts it
		fileNow, anchorNow := quarantineEvidence(c.disk, h.dir)
		// A quarantine file that exists but is empty or torn (a failed write
		// after the file was truncated) is not rewritten today, and the
		// store then reads it as journal_corrupt; left open on purpose.
		if qerr != nil {
			require.True(t, fileNow, "%s: the open did not write the missing quarantine file again", s)
		}
		if !anchor {
			require.True(t, anchorNow, "%s: the open did not append the missing quarantine record to the anchor log", s)
		}
	}
	// the acknowledged commits are all there and at most one more
	seq := opened.Position().Seq
	require.GreaterOrEqual(t, seq, ack, "%s: an acknowledged commit is missing (store at %d, acknowledged %d)", s, seq, ack)
	require.LessOrEqual(t, seq, ack+1, "%s: more than one unacknowledged commit is present (store at %d, acknowledged %d)", s, seq, ack)

	if state != journal.StateLost {
		// The store carries on by itself: it must be sound and finish
		// what it holds without running a step again.
		require.NoError(t, opened.EstablishContinuity(ctx), s.String())
		refs, err := opened.Recover(ctx)
		require.NoError(t, err, s.String())
		for _, r := range refs {
			if _, err := opened.Execute(ctx, r, nil); err != nil {
				require.Failf(t, "resume", "%s: resume of %s: %v", s, r, err)
			}
		}
		require.NoError(t, opened.Journal().VerifyChain(ctx), s.String())
		require.NoError(t, opened.Journal().Scrub(ctx), s.String())
		require.False(t, opened.Freezing(), "%s: recovery left a re-enrolment freeze unfinished", s)
		// and it lives on: a clock floor commit, a compaction, another restart
		h.s = opened
		require.NoError(t, c.clockFloor(), s.String())
		_, err = opened.Compact(ctx, 0)
		require.NoError(t, err, s.String())
		_, err = opened.TrimAudit(ctx, 0)
		require.NoError(t, err, s.String())
		require.False(t, opened.Discarding(), "%s: a discard is still pending after a compaction", s)
		if c.prev != nil {
			// a discard that a failed witness removal left half done is
			// finished, and the retired enrolment's witnesses are gone
			left, err := c.disk.ReadDir(fmt.Sprintf("%s/witness/%x", h.dir, c.prev))
			require.NoError(t, err, s.String())
			require.Empty(t, left, "%s: witness files of a retired enrolment are left", s)
		}
		_ = opened.Close()
		c.restartDisk(s)
		opened = h.open()
		state, why = opened.Journal().State()
		require.Equal(t, journal.StateUnattested, state, "%s: the store that carried on is %v{%s} after another restart", s, state, why)
		require.NoError(t, opened.EstablishContinuity(ctx), s.String())
		_, err = opened.Recover(ctx)
		require.NoError(t, err, s.String())
		require.NoError(t, opened.Journal().VerifyChain(ctx), s.String())
	} else {
		before := opened.Position()
		d, err := opened.Admit(ctx, h.req("vm-after", rid(), kCreate, 1))
		require.True(t, err != nil || d.IsRefusal(opstore.RefusalQuarantined), "%s: a quarantined store admitted an operation: %+v", s, d)
		n, err := opened.Compact(ctx, 0)
		require.True(t, err != nil || n == 0, "%s: a quarantined store compacted %d records", s, n)
		require.Equal(t, before, opened.Position(), "%s: a quarantined store committed", s)
	}
	c.check(s, opened)

	if state == journal.StateLost {
		// the quarantine survives another restart, with the same answers
		pos := opened.Position()
		_ = opened.Close()
		c.restartDisk(s)
		again := h.open()
		st2, why2 := again.Journal().State()
		require.Equal(t, journal.StateLost, st2, "%s: the quarantine did not survive a second restart", s)
		require.Equal(t, why, why2, "%s", s)
		require.Equal(t, pos, again.Position(), "%s", s)
		c.check(s, again)
		_ = again.Close()
	} else {
		_ = opened.Close()
	}
	return res
}

// restartDisk is what the restart does to the files: a power cut loses what
// was not synced, a process restart keeps all of it.
func (c *fcCase) restartDisk(s cellSpec) {
	if !s.keep {
		c.disk.Crash()
	}
}

// check compares a store with the oracle's requests.
func (c *fcCase) check(s cellSpec, st *opstore.Store) {
	t, h := c.t, c.h
	ctx := context.Background()
	lookup := func(r opstore.Request) (opstore.OpView, bool) {
		v, ok, err := st.Lookup(ctx, ref(r))
		require.NoError(t, err, "%s: lookup", s)
		return v, ok
	}
	if !c.discarded {
		for _, r := range c.done {
			tomb, err := st.HasTombstone(ctx, ref(r))
			require.NoError(t, err, s.String())
			require.True(t, tomb, "%s: the tombstone of an acknowledged completed %v is missing", s, r.Kind)
		}
	}
	for _, r := range c.accepted {
		v, ok := lookup(r)
		require.True(t, ok, "%s: an acknowledged accepted %v operation is missing", s, r.Kind)
		require.NotEqual(t, opstore.StateFailedClean, v.State, "%s: %v", s, r.Kind)
	}
	if state, _ := st.Journal().State(); state != journal.StateLost {
		if m := st.Journal().Marker(); c.opName != opEnrol || m.HostID != "" {
			require.Equal(t, "host-1", m.HostID, "%s: the store marker lost its binding but the store opened", s)
		}
	}
	if c.floorAck > 0 {
		rec, found, err := st.LoadClockFloor(ctx)
		require.NoError(t, err, s.String())
		require.True(t, found, "%s: the acknowledged clock floor is gone", s)
		var got uint64
		_, err = fmt.Sscanf(string(rec), "floor-%d", &got)
		require.NoError(t, err, s.String())
		require.GreaterOrEqual(t, got, c.floorAck, "%s: the clock floor went down", s)
		require.LessOrEqual(t, got, c.floor, "%s: the clock floor is above any value tried", s)
	}
	all := append(append(append([]opstore.Request{}, c.done...), c.accepted...), c.own...)
	for _, r := range all {
		for step, n := range h.exec.onceEffects(r.OpID, r.Kind) {
			require.LessOrEqual(t, n, 1, "%s: step %s of %v ran %d times", s, step, r.Kind, n)
		}
		ran := false
		for _, e := range h.exec.onceEffects(r.OpID, r.Kind) {
			ran = ran || e > 0
		}
		if !ran {
			continue
		}
		if v, ok := lookup(r); ok {
			require.NotContains(t, []opstore.OpState{opstore.StateFailedClean, opstore.StateRetired}, v.State,
				"%s: an operation whose step ran is recorded as not performed", s)
		}
		if d, err := st.Admit(ctx, r); err == nil || d.Outcome == opstore.OutcomeRefused {
			require.False(t, d.Outcome == opstore.OutcomeRefused && d.Refusal.DefiniteNotPerformed(),
				"%s: the redelivery of an operation whose step ran is answered definitely not performed (%v)", s, d.Refusal)
		}
	}
}

// TestMaintenanceBelowReserve: with too few or no bytes or inodes free, or
// the free space not measurable, every maintenance operation of the matrix still does its work,
// and only the acceptance of a new operation is refused, without one file
// call.
func TestMaintenanceBelowReserve(t *testing.T) {
	for _, tc := range diskShort {
		for _, op := range fcOps {
			t.Run(tc.name+"/"+op.name, func(t *testing.T) {
				t.Parallel()
				c := newFcCase(t, op.fenced)
				c.build(op, false)
				tc.set(c.h.disk)
				before := c.h.s.Position()
				err := op.act(c)
				if op.name != opAccept {
					require.NoError(t, err, "%s below the reserve", op.name)
					require.Greater(t, c.h.s.Position().Seq, before.Seq, "%s wrote nothing", op.name)
					if op.name == opFreeze {
						// the predecessor's evidence is kept until this
						require.NoError(t, c.h.s.ConfirmFreeze(context.Background(), c.prev), "the discard below the reserve")
						c.accepted = nil // discarded with the predecessor
					}
					c.verify(cellSpec{op: op, target: "none", fault: "none", mode: modeOnce}, fcResult{}, c.baseSeq+uint64(c.afterAnchor))
					return
				}
				require.Error(t, err)
				require.Equal(t, before, c.h.s.Position(), "a refused operation wrote")
				for _, call := range []journaltest.Op{journaltest.OpCreate, journaltest.OpWrite, journaltest.OpSync, journaltest.OpRemove, journaltest.OpRename} {
					require.Zero(t, c.h.mem.Calls(call, func(string) bool { return true }), "a refused operation made a %v call", call)
				}
			})
		}
	}
}

// TestMaintenanceWriteFaults is the matrix.
func TestMaintenanceWriteFaults(t *testing.T) {
	type key = [3]string
	cells := map[key]string{} // operation, target, fault -> "run" or the reason it is skipped
	var specs []cellSpec
	for _, op := range fcOps {
		normal := probe(t, op, false)
		rotating := probe(t, op, true)
		var got []string
		for _, tg := range []string{tgAnchor, tgRotation, tgMarker, tgWitness} {
			p := normal
			if tg == tgRotation {
				p = rotating
			}
			if p.touched(tg) {
				got = append(got, tg)
			}
		}
		want := append([]string{}, op.touches...)
		sort.Strings(want)
		sort.Strings(got)
		require.Equal(t, want, got, "%s: the targets the operation writes to changed: update its list", op.name)
		for _, tg := range fcTargets {
			for _, f := range fcFaults {
				k := key{op.name, tg, f}
				switch reason, never := fcNever[[2]string{tg, f}]; {
				case never:
					cells[k] = "skip: " + reason
					continue
				case tg == tgQuarantine && !contains(op.touches, tgAnchor):
					cells[k] = "skip: the operation makes no anchor append, so nothing triggers a quarantine"
					continue
				case tg != tgQuarantine && !contains(op.touches, tg):
					cells[k] = "skip: the operation does not write to the " + tg + " (checked by the probe)"
					continue
				}
				callTarget, p := tg, normal
				if tg == tgRotation {
					p = rotating
				}
				if tg == tgQuarantine {
					callTarget = tgAnchor
				}
				call, _, _ := fcCall(f)
				n := p[[2]string{callTarget, string(call)}]
				if tg == tgQuarantine {
					n = p[[2]string{tgAnchor, string(journaltest.OpSync)}]
				}
				if n == 0 {
					reason, ok := fcAbsent[key{op.name, tg, f}]
					require.True(t, ok, "%s: no %s call on the %s in the probe: list the cell in fcAbsent", op.name, call, tg)
					cells[k] = "skip: " + reason
					continue
				}
				cells[k] = "run"
				for i, hit := range hitsOf(op.hits, n) {
					for _, keep := range []bool{false, true} {
						specs = append(specs, cellSpec{op: op, target: tg, fault: f, mode: modeOnce, hit: hit, keep: keep})
						if i == 0 && tg != tgQuarantine && f != fcRemove {
							specs = append(specs, cellSpec{op: op, target: tg, fault: f, mode: modeFull, hit: hit, keep: keep})
							if op.name != opAccept { // refused below the reserve: TestMaintenanceBelowReserve
								specs = append(specs, cellSpec{op: op, target: tg, fault: f, mode: modeFull, hit: hit, keep: keep, low: true})
							}
						}
					}
				}
			}
		}
	}
	require.Len(t, cells, len(fcOps)*len(fcTargets)*len(fcFaults), "every cell is run or skipped with a reason")
	ran, skipped := 0, 0
	for _, v := range cells {
		if v == "run" {
			ran++
		} else {
			skipped++
			require.NotEqual(t, "skip: ", v)
		}
	}
	t.Logf("%d cells: %d run (%d runs with the hit and mode variants), %d skipped with a reason", len(cells), ran, len(specs), skipped)

	var mu sync.Mutex
	results := map[string]fcResult{}
	t.Run("cells", func(t *testing.T) {
		for _, s := range specs {
			t.Run(s.String(), func(t *testing.T) {
				t.Parallel()
				r := runCell(t, s)
				mu.Lock()
				results[s.String()] = r
				mu.Unlock()
			})
		}
	})
	if testing.Verbose() {
		var keys []string
		for k := range results {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			r := results[k]
			t.Logf("%-70s now=%-10s restart=%-18q evidence=%v", k, r.lostNow, r.restartLost, r.evidence)
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
