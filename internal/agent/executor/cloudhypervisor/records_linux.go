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
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/redact"
)

// The executor's durable directories, under its state directory.
const (
	vmsDir     = "vms"
	uidsDir    = "uids"
	recordExt  = ".json"
	maxRecord  = 4 << 10
	tmpSuffix  = ".tmp"
	claimLink  = ".claim-"
	recordPerm = 0o600
)

// vmUIDRE is the shape of a VM UID: also a safe file and leaf name.
var vmUIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)

// vmRecord is the executor's durable record of one VM on the host. It holds
// no request content: only identities and the VM's size.
type vmRecord struct {
	// Binding is the hexadecimal placement identifier.
	Binding string `json:"binding"`
	// UnixUID is the VM's claimed unix uid.
	UnixUID uint32 `json:"unixUID"`
	// VCPUs and MemoryMiB are the VM's size.
	VCPUs     uint32 `json:"vcpus"`
	MemoryMiB uint64 `json:"memoryMiB"`
	// LaunchOp is the hexadecimal op_id of the Create whose launch step
	// wrote the record.
	LaunchOp string `json:"launchOp"`
	// PID and StartTime are the last VMM process the agent spawned for the
	// VM; zero before the spawn answered.
	PID       int32  `json:"pid,omitempty"`
	StartTime uint64 `json:"startTime,omitempty"`
	// NICs are the VM's NICs (at most MaxNICs), recorded by the launch
	// before any of their TAPs is made.
	NICs []nicRecord `json:"nics,omitempty"`
	// RequestedNICs is the number of NICs the launch's Create asked for,
	// recorded with NICs (nil: a record written before it existed). A NIC
	// leaves NICs only once released, so fewer NICs than this, not being
	// released, means a NIC the VM asks for is gone.
	RequestedNICs *int `json:"requestedNICs,omitempty"`
}

// uidClaim is the content of a uid claim file.
type uidClaim struct {
	// VM is the VM UID the uid belongs to.
	VM string `json:"vm"`
	// Binding is the hexadecimal placement identifier.
	Binding string `json:"binding"`
}

// records keeps the VM records and the uid claims under dir.
type records struct {
	dir               string
	uidBase, uidCount uint32
	// claimErr is why the latest full read of the uid claims failed (nil:
	// it did not): the host-level state "the claims are unreadable".
	claimErr atomic.Pointer[string]
}

// noteClaims records the outcome of a full read of the uid claims.
func (r *records) noteClaims(err error) {
	if err == nil {
		r.claimErr.Store(nil)
		return
	}
	s := redact.Bound(err.Error(), maxErrorText, "...")
	r.claimErr.Store(&s)
}

// claimsUnreadable returns why the uid claims could not be read at the latest
// full read of them, or "" when they could (or none was made yet).
func (r *records) claimsUnreadable() string {
	if s := r.claimErr.Load(); s != nil {
		return *s
	}
	return ""
}

func newRecords(dir string, base, count uint32) (*records, error) {
	for _, d := range []string{dir, filepath.Join(dir, vmsDir), filepath.Join(dir, uidsDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("cloudhypervisor: create %s: %w", d, err)
		}
	}
	return &records{dir: dir, uidBase: base, uidCount: count}, nil
}

func (r *records) recordPath(vm string) (string, error) {
	if !vmUIDRE.MatchString(vm) {
		return "", fmt.Errorf("cloudhypervisor: %q is not a VM UID", vm)
	}
	return filepath.Join(r.dir, vmsDir, vm+recordExt), nil
}

// read returns vm's record; ok is false when there is none.
func (r *records) read(vm string) (vmRecord, bool, error) {
	p, err := r.recordPath(vm)
	if err != nil {
		return vmRecord{}, false, err
	}
	return readJSON[vmRecord](p)
}

// write replaces vm's record durably.
func (r *records) write(vm string, rec vmRecord) error {
	p, err := r.recordPath(vm)
	if err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: encode the VM record: %w", err)
	}
	return writeFile(p, b)
}

// remove removes vm's record durably; a missing record is removed.
func (r *records) remove(vm string) error {
	p, err := r.recordPath(vm)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cloudhypervisor: remove the VM record: %w", err)
	}
	return syncDir(filepath.Dir(p))
}

// all returns every VM record by VM UID. Records are replaced by a rename,
// so a read never sees a torn one.
func (r *records) all() (map[string]vmRecord, error) {
	entries, err := os.ReadDir(filepath.Join(r.dir, vmsDir))
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: list the VM records: %w", err)
	}
	out := map[string]vmRecord{}
	for _, en := range entries {
		vm, ok := strings.CutSuffix(en.Name(), recordExt)
		if !ok || !vmUIDRE.MatchString(vm) {
			continue
		}
		rec, ok, err := r.read(vm)
		if err != nil {
			return nil, err
		}
		if ok {
			out[vm] = rec
		}
	}
	return out, nil
}

// claimOf returns the uid claimed for vm, if any.
//
// Every claim is read, so that the host-level state (claimsUnreadable) is the
// truth about all of them: a claim of vm that is readable is returned even
// when another cannot be read, and a vm none of whose claims is readable is
// in doubt (an error) while any claim, or the directory, cannot be read: the
// unreadable one may be vm's.
func (r *records) claimOf(vm string) (uint32, uidClaim, bool, error) {
	entries, err := os.ReadDir(filepath.Join(r.dir, uidsDir))
	if err != nil {
		err = fmt.Errorf("cloudhypervisor: list the uid claims: %w", err)
		r.noteClaims(err)
		return 0, uidClaim{}, false, err
	}
	var (
		bad   error
		nbad  int
		uid   uint32
		claim uidClaim
		found bool
	)
	for _, en := range entries {
		n, err := strconv.ParseUint(en.Name(), 10, 32)
		if err != nil {
			continue
		}
		c, ok, err := readJSON[uidClaim](filepath.Join(r.dir, uidsDir, en.Name()))
		if err != nil {
			nbad++
			if bad == nil {
				bad = err
			}
			continue
		}
		if ok && c.VM == vm && !found {
			uid, claim, found = uint32(n), c, true
		}
	}
	if bad != nil {
		bad = fmt.Errorf("cloudhypervisor: %d uid claim(s) cannot be read: %w", nbad, bad)
	}
	r.noteClaims(bad)
	switch {
	case found:
		return uid, claim, true, nil
	case bad != nil:
		return 0, uidClaim{}, false, bad
	}
	return 0, uidClaim{}, false, nil
}

// claim returns vm's uid, claiming a free one of the range when vm has
// none. A claim is a file named by the uid, made whole and then linked into
// place, so two VMs can never hold the same uid: a link onto an existing
// claim fails.
func (r *records) claim(vm, binding string) (uint32, error) {
	uid, c, ok, err := r.claimOf(vm)
	if err != nil {
		return 0, err
	}
	if ok {
		if c.Binding != binding {
			return 0, fmt.Errorf("cloudhypervisor: VM %s holds a uid for another placement", vm)
		}
		return uid, nil
	}
	b, err := json.Marshal(uidClaim{VM: vm, Binding: binding})
	if err != nil {
		return 0, fmt.Errorf("cloudhypervisor: encode the uid claim: %w", err)
	}
	dir := filepath.Join(r.dir, uidsDir)
	tmp := filepath.Join(dir, claimLink+vm)
	if err := writeTemp(tmp, b); err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(tmp) }()
	h := fnv.New32a()
	_, _ = h.Write([]byte(vm))
	start := h.Sum32() % r.uidCount
	for i := uint32(0); i < r.uidCount; i++ {
		cand := r.uidBase + (start+i)%r.uidCount
		target := filepath.Join(dir, strconv.FormatUint(uint64(cand), 10))
		if guard.Off(guard.CHUIDClaimExclusive) {
			if err := os.Rename(tmp, target); err != nil {
				return 0, fmt.Errorf("cloudhypervisor: claim uid %d: %w", cand, err)
			}
			return cand, syncDir(dir)
		}
		err := os.Link(tmp, target)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("cloudhypervisor: claim uid %d: %w", cand, err)
		}
		return cand, syncDir(dir)
	}
	return 0, errors.New("cloudhypervisor: every VM uid of the range is claimed")
}

// release removes vm's uid claim for the placement binding; a VM without
// one has nothing to release, and a claim for another placement is never
// released.
func (r *records) release(vm, binding string) error {
	uid, c, ok, err := r.claimOf(vm)
	if err != nil || !ok {
		return err
	}
	if c.Binding != binding {
		return fmt.Errorf("cloudhypervisor: VM %s holds its uid for another placement", vm)
	}
	dir := filepath.Join(r.dir, uidsDir)
	if err := os.Remove(filepath.Join(dir, strconv.FormatUint(uint64(uid), 10))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cloudhypervisor: release uid %d: %w", uid, err)
	}
	return syncDir(dir)
}

// tempDir is one executor directory the start-up sweep looks into, with the
// shape of its temporary names: name returns the VM UID of a temporary name.
type tempDir struct {
	dir  string
	name func(string) (string, bool)
}

// sweepTemps removes the temporary files a crash can leave in the
// executor's directories: a VM record's "<vm>.json.tmp" (written in full,
// then renamed onto the record: writeFile) and a uid claim's ".claim-<vm>"
// (written in full, then linked onto a uid's name and removed: claim).
// Nothing reads either name: all() reads only "<vm>.json" and claimOf only
// numeric names, so neither ever decides anything, and a ".claim-<vm>" left
// after its link is only a second name of a claim whose numeric name stays.
// Only regular files of exactly those shapes, with a well-formed VM UID, are
// removed; a VM record, a uid claim and anything else are never touched. A
// later write for the same VM reuses the same name, so the leftovers are
// bounded per VM, but those of deleted VMs would otherwise stay for ever.
//
// It must run while no write of a record or claim can be in progress: the
// agent runs it once, with its state directory locked and before the
// operation store's recovery (no step runs before). It returns how many
// files it removed; the first error stops it (the rest stay for the next
// start).
func (r *records) sweepTemps() (int, error) {
	n := 0
	for _, d := range []tempDir{
		{dir: filepath.Join(r.dir, vmsDir), name: func(s string) (string, bool) { return strings.CutSuffix(s, recordExt+tmpSuffix) }},
		{dir: filepath.Join(r.dir, uidsDir), name: func(s string) (string, bool) { return strings.CutPrefix(s, claimLink) }},
	} {
		entries, err := os.ReadDir(d.dir)
		if err != nil {
			return n, fmt.Errorf("cloudhypervisor: list %s: %w", filepath.Base(d.dir), err)
		}
		removed := false
		for _, en := range entries {
			if !en.Type().IsRegular() {
				continue
			}
			vm, ok := d.name(en.Name())
			if (!ok || !vmUIDRE.MatchString(vm)) && !guard.Off(guard.CHTempSweepOnlyTemps) {
				continue
			}
			if err := os.Remove(filepath.Join(d.dir, en.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return n, fmt.Errorf("cloudhypervisor: remove the temporary file %s: %w", en.Name(), err)
			}
			n++
			removed = true
		}
		if removed {
			if err := syncDir(d.dir); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// readJSON reads a small JSON file; ok is false when it does not exist.
func readJSON[T any](path string) (T, bool, error) {
	var v T
	f, err := os.OpenFile(path, os.O_RDONLY|unixNoFollow, 0) // #nosec G304 -- a path the executor built from a validated name
	if errors.Is(err, fs.ErrNotExist) {
		return v, false, nil
	}
	if err != nil {
		return v, false, fmt.Errorf("cloudhypervisor: read %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, maxRecord+1)
	n, err := f.Read(b)
	if err != nil && n == 0 {
		return v, false, fmt.Errorf("cloudhypervisor: read %s: %w", filepath.Base(path), err)
	}
	if n > maxRecord {
		return v, false, fmt.Errorf("cloudhypervisor: %s is too large", filepath.Base(path))
	}
	if err := json.Unmarshal(b[:n], &v); err != nil {
		return v, false, fmt.Errorf("cloudhypervisor: decode %s: %w", filepath.Base(path), err)
	}
	return v, true, nil
}

// writeTemp writes data to path (replacing it) and fsyncs it.
func writeTemp(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|unixNoFollow, recordPerm) // #nosec G304 -- a path the executor built
	if err != nil {
		return fmt.Errorf("cloudhypervisor: write %s: %w", filepath.Base(path), err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("cloudhypervisor: write %s: %w", filepath.Base(path), err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cloudhypervisor: fsync %s: %w", filepath.Base(path), err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cloudhypervisor: close %s: %w", filepath.Base(path), err)
	}
	return nil
}

// writeFile replaces path durably: a temporary file, fsynced, renamed, then
// the directory fsynced.
func writeFile(path string, data []byte) error {
	tmp := path + tmpSuffix
	if err := writeTemp(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("cloudhypervisor: rename %s: %w", filepath.Base(path), err)
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- a directory the executor owns
	if err != nil {
		return fmt.Errorf("cloudhypervisor: open %s: %w", filepath.Base(dir), err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("cloudhypervisor: fsync %s: %w", filepath.Base(dir), err)
	}
	return nil
}
