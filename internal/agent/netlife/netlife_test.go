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

package netlife

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
)

const testVM = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

func id16(b byte) []byte { return bytes.Repeat([]byte{b}, IDLen) }

func testAttachment(vm string, binding byte) Attachment {
	id := AttachmentID{VMUID: vm, NIC: FirstNIC}
	return Attachment{ID: id, BindingID: id16(binding), OpID: id16(0xa0), MAC: DeriveMAC(id), Physnet: "dev", OwnerUID: 1000123}
}

func TestTapNameDeterministicAndShaped(t *testing.T) {
	id := AttachmentID{VMUID: testVM, NIC: FirstNIC}
	a, err := TapName(id)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := TapName(id)
	if a != b || len(a) != 15 || !strings.HasPrefix(a, TapPrefix) || !ValidTapName(a) {
		t.Fatalf("TapName = %q, %q", a, b)
	}
	other, _ := TapName(AttachmentID{VMUID: testVM, NIC: "net1"})
	if other == a {
		t.Fatal("two NICs of one VM share a TAP name")
	}
	for _, bad := range []AttachmentID{{VMUID: "Bad", NIC: FirstNIC}, {VMUID: testVM, NIC: "eth/0"}, {VMUID: testVM, NIC: ""}} {
		if _, err := TapName(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("TapName(%v) = %v, want ErrInvalid", bad, err)
		}
	}
	for _, bad := range []string{"vrf-blue", "vr", "eth0", "vrAAAAAAAAAAAAA", "vrabcdefghijklmn"} {
		if ValidTapName(bad) {
			t.Errorf("ValidTapName(%q) = true", bad)
		}
	}
}

func TestDeriveMACLocalUnicastAndStable(t *testing.T) {
	id := AttachmentID{VMUID: testVM, NIC: FirstNIC}
	m := DeriveMAC(id)
	if !bytes.Equal(m, DeriveMAC(id)) || !LocalUnicast(m) || m[0] != 0x02 {
		t.Fatalf("DeriveMAC = %v", m)
	}
	h := HostMAC(m)
	if h[0] != 0xfe || !bytes.Equal(h[1:], m[1:]) || !LocalUnicast(h) || m[0] != 0x02 {
		t.Fatalf("HostMAC = %v (guest %v)", h, m)
	}
}

func TestLocalUnicastRefusesMulticastAndGlobal(t *testing.T) {
	for _, s := range []string{"01:00:5e:00:00:01", "00:11:22:33:44:55", "03:00:00:00:00:01"} {
		m, _ := net.ParseMAC(s)
		if LocalUnicast(m) {
			t.Errorf("LocalUnicast(%s) = true", s)
		}
		a := testAttachment(testVM, 1)
		a.MAC = m
		if err := a.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("Validate with MAC %s = %v", s, err)
		}
	}
}

func TestAttachmentValidate(t *testing.T) {
	ok := testAttachment(testVM, 1)
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Attachment){
		"binding": func(a *Attachment) { a.BindingID = a.BindingID[:3] },
		"op":      func(a *Attachment) { a.OpID = nil },
		"physnet": func(a *Attachment) { a.Physnet = "Dev Net" },
		"owner":   func(a *Attachment) { a.OwnerUID = 0 },
		"vm":      func(a *Attachment) { a.ID.VMUID = "../x" },
	} {
		a := testAttachment(testVM, 1)
		mut(&a)
		if err := a.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Validate = %v", name, err)
		}
	}
}

func TestStampRoundTripAndOwnership(t *testing.T) {
	a := testAttachment(testVM, 1)
	raw := a.Stamp().String()
	if len(raw) > MaxStamp {
		t.Fatalf("stamp %d bytes", len(raw))
	}
	s, err := ParseStamp(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Owns(a.Stamp()) || s.String() != raw {
		t.Fatalf("round trip: %q -> %+v", raw, s)
	}
	b := a
	b.OpID = id16(0xb0)
	if !s.Owns(b.Stamp()) {
		t.Fatal("a later operation of the same placement must own the endpoint")
	}
	for name, other := range map[string]Attachment{
		"binding": testAttachment(testVM, 2),
		"nic":     func() Attachment { x := testAttachment(testVM, 1); x.ID.NIC = "net1"; return x }(),
		"vm":      testAttachment("11111111-2222-3333-4444-555555555555", 1),
	} {
		if s.Owns(other.Stamp()) {
			t.Errorf("a stamp owns another %s's endpoint", name)
		}
	}
	long := testAttachment(strings.Repeat("a", 128), 1)
	if l := len(long.Stamp().String()); l > MaxStamp {
		t.Fatalf("the longest stamp is %d bytes", l)
	}
	for _, bad := range []string{"", "vrtg1", "vrtg2:" + raw[6:], raw + ":x", strings.ToUpper(raw), "vrtg1:vm:zz:net0:00",
		"vrtg1:" + testVM + ":" + strings.Repeat("0", 32) + ":Net0:" + strings.Repeat("0", 32), strings.Repeat("x", 300)} {
		if _, err := ParseStamp(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseStamp(%q) = %v", bad, err)
		}
	}
}

func observedOf(a Attachment, up bool) Observed {
	name, _ := a.TapName()
	return Observed{TapName: name, Stamp: a.Stamp().String(), OwnerUID: a.OwnerUID, Up: up, Master: "vrtgbr0"}
}

func TestPlanAdoptRecreateReleaseForget(t *testing.T) {
	adopt := testAttachment(testVM, 1)
	recreate := testAttachment("22222222-2222-2222-2222-222222222222", 1)
	release := testAttachment("33333333-3333-3333-3333-333333333333", 1)
	forget := testAttachment("44444444-4444-4444-4444-444444444444", 1)
	p := Plan(
		[]Desired{{Attachment: adopt, Active: true}, {Attachment: recreate}, {Attachment: release, Releasing: true}, {Attachment: forget, Releasing: true}},
		[]Observed{observedOf(adopt, false), observedOf(release, false)},
	)
	if len(p.Conflicts) != 0 || len(p.Orphans) != 0 || len(p.Drift) != 0 {
		t.Fatalf("findings %+v", p)
	}
	want := map[string]ActionKind{adopt.ID.VMUID: ActAdopt, recreate.ID.VMUID: ActRecreate, release.ID.VMUID: ActRelease, forget.ID.VMUID: ActForget}
	if len(p.Actions) != len(want) {
		t.Fatalf("actions %+v", p.Actions)
	}
	for _, a := range p.Actions {
		if want[a.Desired.Attachment.ID.VMUID] != a.Kind {
			t.Errorf("%s: action %d", a.Desired.Attachment.ID, a.Kind)
		}
		if a.Kind == ActAdopt && (a.SetUp == nil || !*a.SetUp) {
			t.Errorf("an adopted endpoint of a running VM must be set forwarding")
		}
	}
}

func TestPlanRunningVMMissingTapIsDrift(t *testing.T) {
	a := testAttachment(testVM, 1)
	p := Plan([]Desired{{Attachment: a, Active: true}}, nil)
	if len(p.Actions) != 1 || p.Actions[0].Kind != ActRecreate || len(p.Drift) != 1 {
		t.Fatalf("plan %+v", p)
	}
}

func TestPlanConflictsNeverActedOn(t *testing.T) {
	a := testAttachment(testVM, 1)
	foreign := observedOf(testAttachment(testVM, 2), true) // same VM, another binding
	unstamped := observedOf(testAttachment("55555555-5555-5555-5555-555555555555", 1), true)
	unstamped.Stamp = ""
	stampedOther := testAttachment("66666666-6666-6666-6666-666666666666", 1)
	stampedOther.OwnerUID = 4242
	otherUID := observedOf(stampedOther, true) // stamped for another VM uid
	p := Plan([]Desired{
		{Attachment: a},
		{Attachment: testAttachment("55555555-5555-5555-5555-555555555555", 1), Releasing: true},
		{Attachment: testAttachment("66666666-6666-6666-6666-666666666666", 1)},
	}, []Observed{foreign, unstamped, otherUID})
	if len(p.Actions) != 0 || len(p.Conflicts) != 3 {
		t.Fatalf("plan %+v", p)
	}
}

func TestPlanOrphansReportedNeverReleased(t *testing.T) {
	orphan := observedOf(testAttachment(testVM, 9), true)
	p := Plan(nil, []Observed{orphan})
	if len(p.Orphans) != 1 || len(p.Actions) != 0 {
		t.Fatalf("plan %+v", p)
	}
}

func TestPlanInvalidAndDuplicateRecordsAreDrift(t *testing.T) {
	a := testAttachment(testVM, 1)
	bad := a
	bad.MAC = net.HardwareAddr{1, 2, 3, 4, 5, 6}
	p := Plan([]Desired{{Attachment: a}, {Attachment: a}}, nil)
	if len(p.Actions) != 1 || len(p.Drift) != 1 {
		t.Fatalf("duplicate: %+v", p)
	}
	p = Plan([]Desired{{Attachment: bad}}, nil)
	if len(p.Actions) != 0 || len(p.Drift) != 1 {
		t.Fatalf("invalid: %+v", p)
	}
}

// recorder is a fake backend that records the primitives' calls.
type recorder struct {
	calls []string
	fail  map[string]error
}

func (r *recorder) do(call string, id AttachmentID) error {
	r.calls = append(r.calls, call+" "+id.String())
	return r.fail[call]
}

func (r *recorder) Prepare(_ context.Context, a Attachment) (Endpoint, error) {
	return Endpoint{}, r.do("prepare", a.ID)
}
func (r *recorder) Attach(_ context.Context, a Attachment) error { return r.do("attach", a.ID) }
func (r *recorder) Activate(_ context.Context, id AttachmentID, _ []byte, _ AllowSet) error {
	return r.do("activate", id)
}
func (r *recorder) Deactivate(_ context.Context, id AttachmentID, _ []byte) error {
	return r.do("deactivate", id)
}
func (r *recorder) Release(_ context.Context, id AttachmentID, _ []byte) error {
	return r.do("release", id)
}

func TestRunPlan(t *testing.T) {
	adopt := testAttachment(testVM, 1)
	down := testAttachment("77777777-7777-7777-7777-777777777777", 1)
	recreate := testAttachment("22222222-2222-2222-2222-222222222222", 1)
	release := testAttachment("33333333-3333-3333-3333-333333333333", 1)
	p := Plan([]Desired{{Attachment: adopt, Active: true}, {Attachment: down}, {Attachment: recreate}, {Attachment: release, Releasing: true}},
		[]Observed{observedOf(adopt, false), observedOf(down, true), observedOf(release, false)})
	r := &recorder{}
	rep, err := RunPlan(context.Background(), r, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Adopted) != 2 || len(rep.Activated) != 1 || len(rep.Deactivated) != 1 || len(rep.Recreated) != 1 || len(rep.Released) != 1 {
		t.Fatalf("report %+v (calls %v)", rep, r.calls)
	}
	r = &recorder{fail: map[string]error{"attach": errors.New("boom")}}
	rep, err = RunPlan(context.Background(), r, p)
	if err == nil || len(rep.Drift) == 0 || len(rep.Released) != 1 {
		t.Fatalf("a failed action must be reported and not stop the others: %+v, %v", rep, err)
	}
}

// The stamp carries the VM's uid in canonical decimal; any other form is
// refused.
func TestStampOwnerUID(t *testing.T) {
	a := testAttachment(testVM, 1)
	s, err := ParseStamp(a.Stamp().String())
	if err != nil || s.OwnerUID != a.OwnerUID {
		t.Fatalf("%+v %v", s, err)
	}
	b, op := strings.Repeat("01", IDLen), strings.Repeat("a0", IDLen)
	for _, uid := range []string{"", "01", "-1", "+1", "4294967296", "12345678901", "1e3", " 1"} {
		raw := strings.Join([]string{StampVersion, testVM, b, FirstNIC, uid, op}, ":")
		if _, err := ParseStamp(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("uid %q: %v", uid, err)
		}
	}
	if s, err := ParseStamp(strings.Join([]string{StampVersion, testVM, b, FirstNIC, "0", op}, ":")); err != nil || s.OwnerUID != 0 {
		t.Errorf("uid 0: %+v %v", s, err)
	}
}

// The derivations are pinned: the nested lab script
// (test/agent-lab/ch-boot/network.sh) recomputes them with sha256sum and
// base32, and an agent upgrade must find the TAPs and keep the MACs of its
// recorded VMs.
func TestDerivationsPinned(t *testing.T) {
	id := AttachmentID{VMUID: testVM, NIC: FirstNIC}
	name, err := TapName(id)
	if err != nil || name != "vrao2r5xnamytvd" {
		t.Errorf("TapName = %q, %v", name, err)
	}
	if mac := DeriveMAC(id).String(); mac != "02:6b:78:f5:60:ab" {
		t.Errorf("DeriveMAC = %s", mac)
	}
}

func TestAllowSetEmpty(t *testing.T) {
	if !(AllowSet{}).Empty() || (AllowSet{MACs: []net.HardwareAddr{{2, 0, 0, 0, 0, 1}}}).Empty() {
		t.Fatal("Empty")
	}
}

// TestSegmentValidate: a segment's access VLAN is 0 or 1 to 4094 and its
// MTU 0 or 1280 to 9216; an attachment with another is invalid.
func TestSegmentValidate(t *testing.T) {
	for _, s := range []Segment{{}, {AccessVLAN: 1}, {AccessVLAN: MaxVLAN, MTU: MinMTU}, {MTU: MaxMTU}} {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	for _, s := range []Segment{{AccessVLAN: 4095}, {MTU: MinMTU - 1}, {MTU: MaxMTU + 1}} {
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted: %v", s, err)
		}
		id := AttachmentID{VMUID: "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0", NIC: FirstNIC}
		a := Attachment{ID: id, BindingID: make([]byte, IDLen), OpID: make([]byte, IDLen), MAC: DeriveMAC(id), Physnet: "dev",
			OwnerUID: 1000001, Segment: s}
		if err := a.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("an attachment with segment %+v: %v", s, err)
		}
	}
}

// TestPlanRepairsFilterDrift: a running filtered attachment whose filter
// read back is not its desired one is activated again with its allow-set;
// one whose filter is exactly the desired one is left alone.
func TestPlanRepairsFilterDrift(t *testing.T) {
	a := testAttachment("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0", 1)
	a.AntiSpoof = AntiSpoofStrict
	ip := netip.MustParseAddr("10.20.0.10")
	allow := AllowSet{Mode: AntiSpoofStrict, MACs: []net.HardwareAddr{a.MAC}, Prefixes: []netip.Prefix{netip.PrefixFrom(ip, 32)}}
	d := Desired{Attachment: a, Active: true, Allow: allow}
	good := &ObservedFilter{Mode: AntiSpoofStrict, Active: true, Intact: true, MAC: a.MAC, Addresses: []netip.Addr{ip}}
	for name, tc := range map[string]struct {
		f      *ObservedFilter
		repair bool
	}{
		"exact":      {good, false},
		"missing":    {nil, true},
		"not intact": {&ObservedFilter{Mode: AntiSpoofStrict, Active: true, MAC: a.MAC, Addresses: []netip.Addr{ip}}, true},
		"deny-all":   {&ObservedFilter{Mode: AntiSpoofStrict, Intact: true, MAC: a.MAC}, true},
		"other mode": {&ObservedFilter{Mode: AntiSpoofMACOnly, Active: true, Intact: true, MAC: a.MAC}, true},
		"widened":    {&ObservedFilter{Mode: AntiSpoofStrict, Active: true, Intact: true, MAC: a.MAC, Addresses: []netip.Addr{ip, netip.MustParseAddr("10.20.0.11")}}, true},
		"other MAC":  {&ObservedFilter{Mode: AntiSpoofStrict, Active: true, Intact: true, MAC: net.HardwareAddr{2, 0, 0, 0, 0, 9}, Addresses: []netip.Addr{ip}}, true},
	} {
		o := observedOf(a, true)
		o.Filter = tc.f
		p := Plan([]Desired{d}, []Observed{o})
		if len(p.Actions) != 1 || p.Actions[0].Kind != ActAdopt {
			t.Fatalf("%s: %+v", name, p.Actions)
		}
		repaired := p.Actions[0].SetUp != nil && *p.Actions[0].SetUp
		if repaired != tc.repair {
			t.Errorf("%s: activated again %v, want %v", name, repaired, tc.repair)
		}
		r := &recorder{}
		if _, err := RunPlan(context.Background(), allowRecorder{r, &allow}, p); err != nil {
			t.Fatal(err)
		}
	}
}

// allowRecorder checks the allow-set every Activate carries.
type allowRecorder struct {
	*recorder
	want *AllowSet
}

func (a allowRecorder) Activate(ctx context.Context, id AttachmentID, b []byte, allow AllowSet) error {
	if allow.Mode != a.want.Mode || len(allow.Prefixes) != len(a.want.Prefixes) {
		return errors.New("activated with another allow-set")
	}
	return a.recorder.Activate(ctx, id, b, allow)
}
