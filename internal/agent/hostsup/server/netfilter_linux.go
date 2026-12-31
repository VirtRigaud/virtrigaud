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

package server

// The net role's TAP filters (anti-spoofing, development networking).
//
// A TAP is filtered when TAP_ENSURE asks for a filter (netfilter.Spec in a
// mode, MACOnly or Strict): the helper owns one nftables table (netdev vrtg)
// and gives the TAP a netdev ingress chain there. It never lists, changes or
// flushes any other table. Every change is one nft transaction, so a filter
// is replaced whole or not at all. The helper validates every filter itself:
// the mode, the guest MAC (which must be the one the TAP's host-side MAC was
// derived from, so the agent cannot authorise another VM's MAC on a TAP),
// the addresses (global unicast, bounded, Strict only).
//
// Fail closed, at every step:
//
//   - TAP_ENSURE writes the TAP's filter mark (in its alias, after its
//     stamp), then installs the filter deny-all right after a new TAP is
//     made and before it is enslaved (a netdev chain needs its device): a
//     TAP whose mark or filter cannot be written is never enslaved, and an
//     existing enslaved one is set down. An intact active filter of the same
//     mode and MAC is kept on an existing TAP (a reconcile does not cut a
//     running VM); a TAP just made always gets deny-all.
//   - TAP_SET_STATE up installs the active filter, reads the table back
//     and sets the TAP up only when the filter read back is intact and is
//     the one asked for; otherwise the TAP is set down. A filtered TAP (one
//     the helper filtered, or one that carries the mark) is never set up
//     without its filter.
//   - TAP_SET_STATE down sets the TAP down, then its filter deny-all.
//   - TAP_DELETE deletes the TAP, then its filter's objects (an older
//     kernel deletes the base chain with the TAP; a newer one may keep it,
//     and attach it to a later device of the name).
//   - TAP_LIST reads the table once (a read that fails is tried again after
//     the table is made again: somebody may have deleted it) and reports
//     each TAP's filter as read back; a filtered TAP that is up while its
//     filter is not intact and active, or not the one the helper installed
//     (an external nft delete, a flush of the ruleset, a rule changed with
//     its comment kept), has that filter installed again at once, or, when
//     the helper does not know it or that fails, is set down; a table that
//     still cannot be read sets every filtered up TAP down. Objects of a
//     device that is gone are deleted. The agent lists the TAPs at every
//     network report (every 30 seconds) and reconciles its NICs then,
//     bringing a TAP that was set down back up through TAP_ENSURE and
//     TAP_SET_STATE with its filter: that bounds how long a TAP stays
//     unfiltered after somebody else deletes its filter while the helper
//     runs.
//   - At start the helper checks nft and reads the table (a failure leaves
//     it not filtering, retried with a growing delay), knows every TAP that
//     carries the mark as filtered, installs every intact filter it reads
//     again (so it knows its rules' digest) and repairs at once: a TAP that
//     is up without its filter after the table was lost while the helper
//     was down (a crash, an upgrade, nft flush ruleset) is set down before
//     the helper answers anything. A filtered TAP made by a helper that
//     wrote no mark is known only from the table.
//
// A helper without a configured nft binary, or whose nft failed the start
// check (every expression a Strict filter uses, in check mode; each kind of
// filter installed on a throwaway TAP, netfilter.ProbeDevice, and read back
// intact by the same read-back every TAP's filter gets; and the table
// read), filters nothing: it refuses a filter (UNSUPPORTED_HOST
// filter) and TAP_LIST says filtering is false, so the agent reports no
// anti-spoofing capability; TAP_LIST also says false while the table cannot
// be read or a filtered TAP that lost its filter could not be set down.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// nftOps are the net role's nft calls; tests replace them.
type nftOps interface {
	// run applies script as one transaction; check runs it in check mode
	// (nothing is committed).
	run(script string, check bool) error
	// list lists the helper's table as JSON.
	list() ([]byte, error)
	// listText lists the helper's table as text with handles (an nft whose
	// JSON listing names no base chain's device prints it there).
	listText() ([]byte, error)
}

// Bounds of one nft run.
const (
	// nftTimeout bounds one nft run.
	nftTimeout = 10 * time.Second
	// maxNftOutput bounds what an nft run may print.
	maxNftOutput = 8 << 20
	// maxNftError bounds the error text kept from an nft run.
	maxNftError = 512
)

// realNft runs the configured nft binary.
type realNft struct {
	// path is the binary's clean absolute path.
	path string
	// owner is the uid that must own the binary and every directory above
	// it (0; tests use their own).
	owner uint32
	// chainRoot is the first directory checked (default "/"; tests start
	// below their temporary directory).
	chainRoot string
}

// nftExecPath is what the child executes: its descriptor 3, the first of
// its extra files, which is the binary that was checked (never a path looked
// up again).
const nftExecPath = "/proc/self/fd/3"

// errNftUnverified: the nft binary is not installed as it must be.
var errNftUnverified = errors.New("the nft binary is not verified")

// open opens the binary for one run and checks it through its descriptors:
// every directory from the root down is opened in turn below the previous
// one (O_PATH, never following a symbolic link) and must be a directory
// owned by root and writable by root only; the binary is opened the same way
// and must be a regular file owned by root, writable by root only, without
// set-id bits. The descriptor returned is what the child executes, so no
// path is resolved twice.
func (n realNft) open() (*os.File, error) {
	if !filepath.IsAbs(n.path) || filepath.Clean(n.path) != n.path {
		return nil, fmt.Errorf("%w: %q is not a clean absolute path", errNftUnverified, n.path)
	}
	root := n.chainRoot
	if root == "" {
		root = "/"
	}
	rel, err := filepath.Rel(root, n.path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, fmt.Errorf("%w: %s is not below %s", errNftUnverified, n.path, root)
	}
	const flags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
	dir, err := unix.Open(root, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %w", errNftUnverified, root, err)
	}
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		if err := n.checkFD(dir, root, true); err != nil {
			_ = unix.Close(dir)
			return nil, err
		}
		fl := flags
		if i < len(parts)-1 {
			fl |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(dir, name, fl, 0)
		_ = unix.Close(dir)
		if err != nil {
			return nil, fmt.Errorf("%w: open %s below its directory (a symbolic link is refused): %w", errNftUnverified, name, err)
		}
		dir = next
		root = filepath.Join(root, name)
	}
	if err := n.checkFD(dir, n.path, false); err != nil {
		_ = unix.Close(dir)
		return nil, err
	}
	return os.NewFile(uintptr(dir), n.path), nil
}

// checkFD checks one open directory (isDir) or the binary.
func (n realNft) checkFD(fd int, what string, isDir bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%w: stat %s: %w", errNftUnverified, what, err)
	}
	kind := uint32(unix.S_IFREG)
	if isDir {
		kind = unix.S_IFDIR
	}
	switch {
	case st.Mode&unix.S_IFMT != kind:
		return fmt.Errorf("%w: %s is not a regular file or directory as expected", errNftUnverified, what)
	case st.Uid != n.owner || st.Mode&0o022 != 0:
		return fmt.Errorf("%w: %s is not owned and writable by uid %d only", errNftUnverified, what, n.owner)
	case !isDir && st.Mode&(unix.S_ISUID|unix.S_ISGID) != 0:
		return fmt.Errorf("%w: %s has a set-id bit", errNftUnverified, what)
	}
	return nil
}

// limited is a buffer that keeps at most max bytes and reports overflow.
type limited struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		l.over = true
		l.buf.Write(p[:max(0, l.max-l.buf.Len())])
		return len(p), nil
	}
	return l.buf.Write(p)
}

func (n realNft) exec(stdin string, args ...string) ([]byte, error) {
	bin, err := n.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = bin.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), nftTimeout)
	defer cancel()
	// #nosec G204 -- the verified nft binary's descriptor, with fixed arguments; the script is rendered from validated input
	cmd := exec.CommandContext(ctx, nftExecPath, args...)
	cmd.Args[0] = "nft"
	cmd.ExtraFiles = []*os.File{bin}
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(stdin)
	out, errOut := &limited{max: maxNftOutput}, &limited{max: maxNftError}
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nft %s: %w: %s", args[0], err, strings.TrimSpace(errOut.buf.String()))
	}
	if out.over {
		return nil, errors.New("nft printed more than the bound")
	}
	return out.buf.Bytes(), nil
}

func (n realNft) run(script string, check bool) error {
	args := []string{"-f", "-"}
	if check {
		args = []string{"-c", "-f", "-"}
	}
	_, err := n.exec(script, args...)
	return err
}

func (n realNft) list() ([]byte, error) {
	return n.exec("", "-j", "list", "table", netfilter.Family, netfilter.Table)
}

func (n realNft) listText() ([]byte, error) {
	return n.exec("", "-a", "list", "table", netfilter.Family, netfilter.Table)
}

// filters is the net role's filter state.
type filters struct {
	// nft runs nft; nil: no nft configured.
	nft nftOps
	// ok: the start check passed and the table was read.
	ok bool
	// filtered are the TAPs the helper gave a filter (by name), with the
	// last filter it installed (after a restart, what the table holds, or
	// only the mode of the TAP's filter mark when the table holds nothing).
	filtered map[string]netfilter.Spec
	// version is the nft version the last table listing named (logs only).
	version string
	// textDevices: the last read took base chains' devices from the text
	// listing (an nft, such as 1.0.9, whose JSON leaves them out).
	textDevices bool
	// probeTextDevices: the start check's read-back did (logs only).
	probeTextDevices bool
	// digests are the rules' expression digests read back when the helper
	// installed each TAP's filter (netfilter.Installed.Digest).
	digests map[string]string
	// retryAt and backoff pace the start check's retries.
	retryAt time.Time
	backoff time.Duration
	// now is the clock (time.Now; tests set their own).
	now func() time.Time
}

// The start check's retry pacing.
const (
	filterRetryMin = 2 * time.Second
	filterRetryMax = 2 * time.Minute
)

// A filtered TAP's alias is its stamp followed by its filter mark: the
// helper writes the mark before it installs the TAP's first filter, and
// keeps it while the TAP exists, so "this TAP is filtered" outlives the
// helper and its nftables table (a crash, an upgrade, a flush of the
// ruleset). A TAP that carries the mark is never set up without an intact
// active filter. Every answer carries the stamp only.
const (
	// filterMarkSep separates the stamp from the mark.
	filterMarkSep = "|f="
	markMACOnly   = "maconly"
	markStrict    = "strict"
)

// splitAlias splits a TAP's alias into its stamp and its filter mark's
// mode (netfilter.ModeUnknown: no mark, or one the helper does not know,
// which is not a stamp either).
func splitAlias(alias string) (stamp string, mode netfilter.Mode) {
	st, mark, found := strings.Cut(alias, filterMarkSep)
	if !found {
		return alias, netfilter.ModeUnknown
	}
	switch mark {
	case markMACOnly:
		return st, netfilter.ModeMACOnly
	case markStrict:
		return st, netfilter.ModeStrict
	}
	return alias, netfilter.ModeUnknown
}

// markedAlias is the alias of a TAP stamped stamp and filtered in mode m.
func markedAlias(stamp string, m netfilter.Mode) string {
	mark := markStrict
	if m == netfilter.ModeMACOnly {
		mark = markMACOnly
	}
	return stamp + filterMarkSep + mark
}

// marked reports a TAP whose alias carries a filter mark.
func marked(l link) bool {
	_, m := splitAlias(l.Alias)
	return m != netfilter.ModeUnknown && !guard.Off(guard.HelperNetFilterMark)
}

// initFilters sets the filter state up and runs the start check.
func (b *netBackend) initFilters(ops nftOps) {
	b.f = filters{nft: ops, filtered: map[string]netfilter.Spec{}, digests: map[string]string{}, now: b.f.now}
	if b.f.now == nil {
		b.f.now = time.Now
	}
	if ops == nil {
		return
	}
	b.startFilters()
}

// ready runs the start check again (paced) while it has not passed; it
// reports a helper that filters.
func (b *netBackend) ready() bool {
	if b.f.nft != nil && !b.f.ok && !b.f.now().Before(b.f.retryAt) {
		b.startFilters()
	}
	return b.filtering()
}

// startFilters checks nft (every expression of a Strict filter in check
// mode, then the table made and read), rebuilds the filtered TAPs from
// their filter marks and the table, installs every intact filter again
// (so that its rules are the ones the helper renders, whose digest it then
// keeps), deletes the filters of devices that are gone, and repairs the
// filtered TAPs at once (listFilters). Any failure leaves the helper not
// filtering, and the check is retried with a growing delay.
func (b *netBackend) startFilters() {
	fail := func(what string, err error) {
		b.f.ok = false
		b.f.backoff = min(max(2*b.f.backoff, filterRetryMin), filterRetryMax)
		b.f.retryAt = b.f.now().Add(b.f.backoff)
		b.log.Info(what+": TAPs are not filtered until the check passes", "role", role.Net.String(), "error", err.Error(),
			"retry_in", b.f.backoff.String())
		// Setting a TAP down needs netlink only: no filtered TAP stays
		// up while the helper cannot vouch for its filter.
		if ls, lerr := b.ops.links(); lerr == nil {
			b.downFiltered(ls)
		} else {
			b.log.Info("cannot read the links to set filtered TAPs down", "role", role.Net.String(), "error", lerr.Error())
		}
	}
	if err := b.f.nft.run(netfilter.Probe(), true); err != nil {
		fail("nft cannot load the anti-spoofing filters", err)
		return
	}
	if err := b.f.nft.run(addTableScript, false); err != nil {
		fail("cannot make the filter table", err)
		return
	}
	if !guard.Off(guard.HelperNetFilterStartInstall) {
		if err := b.probeInstall(); err != nil {
			fail("nft cannot install a TAP filter and read it back", err)
			return
		}
	}
	in, orphans, err := b.readFilters()
	if err != nil {
		fail("cannot read the filter table", err)
		return
	}
	ls, err := b.ops.links()
	if err != nil {
		fail("cannot read the links", err)
		return
	}
	exists := map[string]bool{}
	for _, l := range ls {
		exists[l.Name] = true
		if !isAgentTap(l) {
			continue
		}
		if _, m := splitAlias(l.Alias); m != netfilter.ModeUnknown && !guard.Off(guard.HelperNetFilterMark) {
			b.f.filtered[l.Name] = netfilter.Spec{Device: l.Name, Mode: m}
		}
	}
	for _, dev := range orphans {
		// A TAP whose base chain is gone while its other objects stay.
		if _, ok := b.f.filtered[dev]; exists[dev] && !ok {
			b.f.filtered[dev] = netfilter.Spec{Device: dev}
		}
	}
	for dev, i := range in {
		if !exists[dev] {
			continue
		}
		if want, ok := b.f.filtered[dev]; ok && want.Mode != i.Spec.Mode {
			// Not the mode the TAP was marked with: not its filter.
			continue
		}
		b.f.filtered[dev] = i.Spec
		if i.Intact {
			if err := b.install(i.Spec); err != nil {
				b.log.Info("cannot install a filter read back at start again", "role", role.Net.String(), "target", dev, "error", err.Error())
			}
		}
	}
	b.f.ok, b.f.backoff = true, 0
	b.log.Info("filter start check passed: TAPs are filtered", "role", role.Net.String(), "nft_version", b.f.version,
		"devices_from_text_listing", b.f.probeTextDevices)
	// The table may have been flushed while the helper was down: a
	// filtered TAP that is up without its filter is repaired now, not at
	// the agent's next list.
	b.listFilters(ls)
}

// probeInstall is the start check's install: it makes the throwaway TAP
// netfilter.ProbeDevice (down, never enslaved, no address), installs each
// of netfilter.ProbeSpecs on it in the helper's table exactly as a TAP's
// filter is installed, reads each back (readFilters) and requires it intact
// and the one installed; then it deletes the TAP and its filter's objects.
// The check exercises the read-back of a netdev base chain on a device,
// which the check-mode Probe (a regular chain) cannot. A probe TAP or
// objects left by a helper that stopped during the check are deleted
// first; a device of the probe's name that is not such a TAP fails the
// check (it is never touched).
func (b *netBackend) probeInstall() (err error) {
	if err := b.dropProbe(); err != nil {
		return err
	}
	if err := b.ops.createTap(netfilter.ProbeDevice); err != nil {
		return fmt.Errorf("make the probe TAP: %w", err)
	}
	defer func() {
		if derr := b.dropProbe(); derr != nil {
			err = errors.Join(err, derr)
		}
	}()
	for _, s := range netfilter.ProbeSpecs() {
		script, err := netfilter.Apply(s)
		if err != nil {
			return err
		}
		if err := b.f.nft.run(script, false); err != nil {
			return fmt.Errorf("install the probe filter: %w", err)
		}
		in, _, err := b.readFilters()
		if err != nil {
			return fmt.Errorf("read the probe filter back: %w", err)
		}
		if got := in[s.Device]; !got.Intact || !got.Spec.Equal(s) {
			return fmt.Errorf("the probe filter read back is not the one installed (%s mode, active %v): %s", s.Mode, s.Active, got.Detail)
		}
		b.f.probeTextDevices = b.f.textDevices
	}
	return nil
}

// dropProbe deletes the probe TAP, when there is one of the shape the
// helper makes it (a TAP of the agent's shape, unstamped, down and on no
// bridge), then the objects of its filter.
func (b *netBackend) dropProbe() error {
	l, err := b.ops.link(netfilter.ProbeDevice, 0)
	switch {
	case errors.Is(err, errNoLink):
	case err != nil:
		return fmt.Errorf("read the probe TAP: %w", err)
	case l.Kind != iflaInfoKindTun || l.Tun.Type != tunTypeTap || !hasAgentShape(l) || l.Alias != "" || l.Up || l.Master != 0:
		return fmt.Errorf("a device named %s exists that is not the helper's probe TAP", netfilter.ProbeDevice)
	default:
		if err := b.ops.del(l.Index); err != nil {
			return fmt.Errorf("delete the probe TAP: %w", err)
		}
	}
	lst, err := b.listTable()
	if err != nil {
		return fmt.Errorf("read the filter table: %w", err)
	}
	p, err := netfilter.Objects(lst)
	if err != nil {
		return err
	}
	if script := netfilter.Remove(netfilter.ProbeDevice, p[netfilter.ProbeDevice]); script != "" {
		if err := b.f.nft.run(script, false); err != nil {
			return fmt.Errorf("delete the probe filter: %w", err)
		}
	}
	return nil
}

// addTableScript makes the helper's table (idempotent).
var addTableScript = fmt.Sprintf("add table %s %s\n", netfilter.Family, netfilter.Table)

// readFilters reads the table back. A read that fails is tried once more
// after the table is made again (somebody may have deleted it; making it is
// idempotent). A filter whose rules' digest is not the one read when the
// helper installed it is not intact.
func (b *netBackend) readFilters() (map[string]netfilter.Installed, []string, error) {
	l, err := b.f.nft.list()
	if err != nil {
		if aerr := b.f.nft.run(addTableScript, false); aerr != nil {
			return nil, nil, errors.Join(err, aerr)
		}
		if l, err = b.f.nft.list(); err != nil {
			return nil, nil, err
		}
	}
	// nft 1.0.9 names no base chain's device in its JSON listing: the
	// device is then read from the text listing, read right after it and
	// tied to it by handles (netfilter.ReadBackWithText). A text listing
	// that cannot be read is a table that cannot be read.
	need, err := netfilter.NeedsText(l)
	if err != nil {
		return nil, nil, err
	}
	var text []byte
	if need {
		if text, err = b.f.nft.listText(); err != nil {
			return nil, nil, fmt.Errorf("list the table as text: %w", err)
		}
	}
	b.f.version, b.f.textDevices = netfilter.Version(l), need
	in, orphans, err := netfilter.ReadBackWithText(l, text)
	if err != nil {
		return nil, nil, err
	}
	for dev, i := range in {
		if want, ok := b.f.digests[dev]; ok && i.Intact && i.Digest != want && !guard.Off(guard.HelperNetFilterDigest) {
			i.Intact, i.Detail = false, "a rule changed since the helper installed it"
			in[dev] = i
		}
	}
	return in, orphans, nil
}

// filtering reports a helper that enforces filters.
func (b *netBackend) filtering() bool { return b.f.nft != nil && b.f.ok }

// filterOutcome refuses with the filter reason.
func filterOutcome(s pb.Status, err error) *netOutcome {
	o := netRefuse(s, role.ReasonFilter, err)
	return &o
}

// specOf turns a request's filter into a valid Spec for device, active or
// deny-all.
func specOf(f *pb.TapFilter, device string, active bool) (netfilter.Spec, *netOutcome) {
	s := netfilter.Spec{Device: device, Active: active, MAC: net.HardwareAddr(bytes.Clone(f.GetGuestMac()))}
	switch f.GetMode() {
	case pb.FilterMode_FILTER_MODE_MAC_ONLY:
		s.Mode = netfilter.ModeMACOnly
	case pb.FilterMode_FILTER_MODE_STRICT:
		s.Mode = netfilter.ModeStrict
	default:
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("the filter's mode is unspecified"))
	}
	var addrs []netip.Addr
	for i, raw := range f.GetAddresses() {
		a, ok := netip.AddrFromSlice(raw)
		if !ok || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
			return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, fmt.Errorf("filter address %d is not 4 or 16 bytes", i))
		}
		if len(raw) == net.IPv4len {
			a = a.Unmap()
		}
		addrs = append(addrs, a)
	}
	v4, v6 := netfilter.SortAddrs(addrs)
	if len(v4)+len(v6) != len(addrs) {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("a filter address is repeated"))
	}
	if active {
		s.IPv4, s.IPv6 = v4, v6
	} else if s.Mode == netfilter.ModeMACOnly && len(addrs) != 0 {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("addresses in mode MACOnly"))
	}
	if err := s.Validate(); err != nil {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, err)
	}
	return s, nil
}

// install applies s and reads it back: nil only when the table now holds
// exactly s, intact.
func (b *netBackend) install(s netfilter.Spec) error {
	script, err := netfilter.Apply(s)
	if err != nil {
		return err
	}
	b.f.filtered[s.Device] = s
	delete(b.f.digests, s.Device)
	if err := b.f.nft.run(script, false); err != nil {
		return fmt.Errorf("install the TAP's filter: %w", err)
	}
	if guard.Off(guard.HelperNetFilterReadBack) {
		return nil
	}
	in, _, err := b.readFilters()
	if err != nil {
		return fmt.Errorf("read the TAP's filter back: %w", err)
	}
	got := in[s.Device]
	if !got.Intact || !got.Spec.Equal(s) {
		return errors.New("the TAP's filter read back is not the one installed")
	}
	b.f.digests[s.Device] = got.Digest
	return nil
}

// markFiltered writes the filter mark of f's mode on the TAP l (stamped
// stamp) before its filter is installed, unless the request is one
// ensureFilter refuses anyway.
func (b *netBackend) markFiltered(l link, stamp string, f *pb.TapFilter) *netOutcome {
	if guard.Off(guard.HelperNetFilterMark) || !b.ready() {
		return nil
	}
	var m netfilter.Mode
	switch f.GetMode() {
	case pb.FilterMode_FILTER_MODE_MAC_ONLY:
		m = netfilter.ModeMACOnly
	case pb.FilterMode_FILTER_MODE_STRICT:
		m = netfilter.ModeStrict
	default:
		return nil
	}
	want := markedAlias(stamp, m)
	if l.Alias == want {
		return nil
	}
	if len(want) > netlife.MaxStamp {
		return filterOutcome(pb.Status_BAD_REQUEST, errors.New("the stamp leaves no room for the TAP's filter mark"))
	}
	if err := b.ops.setAlias(l.Index, want); err != nil {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("mark the TAP filtered: %w", err))
		return &o
	}
	return nil
}

// ensureFilter gives the TAP l (down or not yet enslaved, or a running
// VM's being re-asserted) its filter for request f with guest MAC mac:
// deny-all in f's mode, unless an intact active filter of that mode and MAC
// is installed already on a TAP that is not fresh (a TAP just made always
// gets deny-all: a kernel that keeps a deleted device's chain would
// otherwise hand it an earlier TAP's filter).
func (b *netBackend) ensureFilter(l link, f *pb.TapFilter, mac []byte, fresh bool) *netOutcome {
	if !b.ready() {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, errors.New("the helper enforces no TAP filter (no working nft)"))
	}
	if !bytes.Equal(f.GetGuestMac(), mac) {
		return filterOutcome(pb.Status_BAD_REQUEST, errors.New("the filter's guest MAC is not the TAP's"))
	}
	deny, bad := specOf(&pb.TapFilter{Mode: f.GetMode(), GuestMac: f.GetGuestMac()}, l.Name, false)
	if bad != nil {
		return bad
	}
	in, _, err := b.readFilters()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	if cur, ok := in[l.Name]; ok && (!fresh || guard.Off(guard.HelperNetFilterFreshDeny)) && cur.Intact && cur.Spec.Active && cur.Spec.Mode == deny.Mode && slices.Equal(cur.Spec.MAC, deny.MAC) {
		b.f.filtered[l.Name] = cur.Spec
		return nil
	}
	if err := b.install(deny); err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	return nil
}

// activateFilter makes the filter f of the TAP l active before it is set
// up: refused when the helper does not filter, when f does not fit the TAP
// (another guest MAC than the one its host-side MAC derives from) or when
// the TAP has no filter (it was not ensured as a filtered one).
func (b *netBackend) activateFilter(l link, f *pb.TapFilter) *netOutcome {
	if !b.ready() {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, errors.New("the helper enforces no TAP filter (no working nft)"))
	}
	s, bad := specOf(f, l.Name, true)
	if bad != nil {
		return bad
	}
	made, ok := b.f.filtered[l.Name]
	if !ok {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP was not made as a filtered one"))
	}
	in, _, err := b.readFilters()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	// The guest MAC is the one the TAP was made for: its host-side MAC
	// derives from it, and its filter was made with it (TAP_ENSURE). A TAP
	// known only by its filter mark (the table was lost) is checked by its
	// host-side MAC alone.
	if len(made.MAC) == 0 {
		made.MAC = in[l.Name].Spec.MAC
	}
	if len(made.MAC) == 0 {
		made.MAC = s.MAC
	}
	if !guard.Off(guard.HelperNetFilterMACOfTap) && (!bytes.Equal(netlife.HostMAC(s.MAC), l.MAC) || !bytes.Equal(made.MAC, s.MAC)) {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the filter's guest MAC is not the one the TAP was made for"))
	}
	if cur, ok := in[l.Name]; ok && cur.Intact && cur.Spec.Equal(s) {
		return nil
	}
	if err := b.install(s); err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	return nil
}

// unfilteredUp checks that a TAP set up without a filter has none: a
// filtered TAP is never set up without its filter. Without nft nothing is
// filtered; with it, a table that cannot be read refuses (the TAP may be a
// filtered one).
func (b *netBackend) unfilteredUp(l link) *netOutcome {
	if _, ok := b.f.filtered[l.Name]; ok || marked(l) {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP is filtered and is set up only with its filter"))
	}
	if b.f.nft == nil || !b.ready() {
		return nil
	}
	l2, err := b.listTable()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	p, err := netfilter.Objects(l2)
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	if p[l.Name].Any() {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP is filtered and is set up only with its filter"))
	}
	return nil
}

// denyFilter makes the TAP's filter deny-all again after it was set down
// (best effort: the TAP is down, which already stops it forwarding).
func (b *netBackend) denyFilter(name string) {
	cur, ok := b.f.filtered[name]
	if !ok || !b.filtering() || cur.Mode == netfilter.ModeUnknown {
		return
	}
	deny := netfilter.Spec{Device: name, Mode: cur.Mode, MAC: cur.MAC}
	if err := b.install(deny); err != nil {
		b.log.Info("cannot make a stopped TAP's filter deny-all", "role", role.Net.String(), "target", name, "error", err.Error())
	}
}

// removeFilter deletes the filter objects of the TAP name (after the TAP).
func (b *netBackend) removeFilter(name string) error {
	if b.f.nft == nil {
		return nil
	}
	l, err := b.listTable()
	if err != nil {
		if !b.f.ok {
			return nil
		}
		return fmt.Errorf("read the filter table: %w", err)
	}
	p, err := netfilter.Objects(l)
	if err != nil {
		return err
	}
	if script := netfilter.Remove(name, p[name]); script != "" {
		if err := b.f.nft.run(script, false); err != nil {
			return fmt.Errorf("delete the TAP's filter: %w", err)
		}
	}
	delete(b.f.filtered, name)
	delete(b.f.digests, name)
	return nil
}

// listTable lists the table, once more after making it again when the
// first read fails.
func (b *netBackend) listTable() ([]byte, error) {
	l, err := b.f.nft.list()
	if err == nil {
		return l, nil
	}
	if aerr := b.f.nft.run(addTableScript, false); aerr != nil {
		return nil, errors.Join(err, aerr)
	}
	return b.f.nft.list()
}

// downFiltered sets down every agent TAP of ls that is up and filtered
// (known to the helper or marked), for a helper that cannot read or check
// its filters; it returns the TAPs it set down.
func (b *netBackend) downFiltered(ls []link) map[string]bool {
	downed := map[string]bool{}
	if guard.Off(guard.HelperNetFilterDownWhenNotReady) {
		return downed
	}
	for _, l := range ls {
		if _, filtered := b.f.filtered[l.Name]; (!filtered && !marked(l)) || !l.Up || !isAgentTap(l) {
			continue
		}
		if err := b.ops.setUp(l.Index, false); err != nil {
			b.log.Info("cannot set down a filtered TAP while the helper does not filter", "role", role.Net.String(), "target", l.Name, "error", err.Error())
			continue
		}
		b.log.Info("the helper does not filter: a filtered TAP was set down", "role", role.Net.String(), "target", l.Name)
		downed[l.Name] = true
	}
	return downed
}

// echoFilter adds the TAP name's filter, read back now, to an OK answer
// (none when the helper does not filter, the table cannot be read or the
// TAP has no filter: the client then refuses the answer).
func (b *netBackend) echoFilter(o *netOutcome, name string) {
	if o.status != pb.Status_OK || o.info == nil || !b.filtering() || guard.Off(guard.HelperNetFilterEcho) {
		return
	}
	in, _, err := b.readFilters()
	if err != nil {
		return
	}
	if cur, ok := in[name]; ok {
		o.info.Filter = stateOf(cur)
	}
}

// stateOf is the TapFilterState of an installed filter.
func stateOf(in netfilter.Installed) *pb.TapFilterState {
	st := &pb.TapFilterState{Active: in.Spec.Active, Intact: in.Intact, GuestMac: bytes.Clone(in.Spec.MAC)}
	switch in.Spec.Mode {
	case netfilter.ModeMACOnly:
		st.Mode = pb.FilterMode_FILTER_MODE_MAC_ONLY
	case netfilter.ModeStrict:
		st.Mode = pb.FilterMode_FILTER_MODE_STRICT
	}
	for _, a := range in.Spec.Addresses() {
		st.Addresses = append(st.Addresses, a.AsSlice())
	}
	return st
}

// listFilters reads the table for TAP_LIST: each TAP's filter state,
// whether filters are enforced now, and the TAPs it set down. A filtered
// TAP (in the helper's state or carrying a filter mark) that is up while
// its filter is not intact and active, or not the one last installed, has
// it installed again when the helper knows it, or is set down. A table
// that cannot be read (after one more try, the table made again) sets
// every filtered up TAP down. A filter whose device is gone (a kernel that
// keeps it) is deleted. filtering is false when the table could not be
// read or a filtered TAP that lost its filter could not be set down.
func (b *netBackend) listFilters(ls []link) (states map[string]*pb.TapFilterState, filtering bool, downed map[string]bool) {
	if !b.ready() {
		if b.f.nft == nil {
			return nil, false, nil
		}
		return nil, false, b.downFiltered(ls)
	}
	in, orphans, err := b.readFilters()
	if err != nil {
		b.log.Info("cannot read the filter table: filtered TAPs are set down", "role", role.Net.String(), "error", err.Error())
		in, orphans = nil, nil
	}
	exists := map[string]bool{}
	for _, l := range ls {
		exists[l.Name] = true
	}
	if err == nil && !guard.Off(guard.HelperNetFilterOrphanChain) {
		orphans = netfilter.Live(in, orphans, func(d string) bool { return exists[d] })
	}
	for _, dev := range orphans {
		if exists[dev] {
			continue
		}
		if rerr := b.removeFilter(dev); rerr != nil {
			b.log.Info("cannot delete the filter of a device that is gone", "role", role.Net.String(), "target", dev, "error", rerr.Error())
			continue
		}
		b.log.Info("the filter of a device that is gone was deleted", "role", role.Net.String(), "target", dev)
	}
	out, downed := map[string]*pb.TapFilterState{}, map[string]bool{}
	for dev, i := range in {
		out[dev] = stateOf(i)
	}
	lost := false
	for _, l := range ls {
		want, filtered := b.f.filtered[l.Name]
		if (!filtered && !marked(l)) || !l.Up || !isAgentTap(l) {
			continue
		}
		// The filter must be of the TAP's mode (its mark's, or the one the
		// helper installed): an intact active MACOnly filter on a TAP
		// marked Strict enforces less than the TAP was made for.
		_, markMode := splitAlias(l.Alias)
		if cur, ok := in[l.Name]; ok && cur.Intact && cur.Spec.Active && (!want.Active || cur.Spec.Equal(want)) &&
			(want.Mode == netfilter.ModeUnknown || cur.Spec.Mode == want.Mode || guard.Off(guard.HelperNetFilterModeMatch)) &&
			(markMode == netfilter.ModeUnknown || cur.Spec.Mode == markMode || guard.Off(guard.HelperNetFilterModeMatch)) {
			continue
		}
		if guard.Off(guard.HelperNetFilterLostSetsDown) {
			continue
		}
		if want.Active && err == nil {
			if ierr := b.install(want); ierr == nil {
				b.log.Info("a filtered TAP did not have the filter this helper installs (an older helper installed it, as after an upgrade, "+
					"or it was changed): installed again", "role", role.Net.String(), "target", l.Name, "found", in[l.Name].Detail)
				if again, _, rerr := b.readFilters(); rerr == nil {
					out[l.Name] = stateOf(again[l.Name])
				}
				continue
			}
		}
		b.log.Info("a filtered TAP lost its filter: set down", "role", role.Net.String(), "target", l.Name)
		if serr := b.ops.setUp(l.Index, false); serr != nil {
			b.log.Info("cannot set down a TAP that lost its filter", "role", role.Net.String(), "target", l.Name, "error", serr.Error())
			lost = true
			continue
		}
		downed[l.Name] = true
	}
	return out, err == nil && !lost, downed
}
