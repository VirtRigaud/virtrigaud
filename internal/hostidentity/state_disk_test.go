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

package hostidentity_test

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	diskOK          = providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK
	diskNearlyLow   = providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW
	diskLow         = providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW
	diskNotMeasured = providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED
)

// diskOf is a report of free bytes and free inodes, against reserves of 100
// and 10, with level l.
func diskOf(free, inodes uint64, l providerv1.StateDiskLevel) *providerv1.StateDisk {
	return &providerv1.StateDisk{FreeBytes: free, TotalBytes: 10_000, ReserveBytes: 100, FreeInodes: inodes, TotalInodes: 1000, ReserveInodes: 10, Level: l}
}

// TestVerifyStateDisk_Levels: at every boundary, in bytes and in inodes, the
// verifier takes exactly the levels the contract allows for the numbers.
func TestVerifyStateDisk_Levels(t *testing.T) {
	for _, tc := range []struct {
		free, inodes uint64
		allowed      []providerv1.StateDiskLevel
	}{
		{0, 1000, []providerv1.StateDiskLevel{diskLow}},
		{99, 1000, []providerv1.StateDiskLevel{diskLow}},
		{100, 1000, []providerv1.StateDiskLevel{diskLow, diskNearlyLow}},
		{199, 1000, []providerv1.StateDiskLevel{diskLow, diskNearlyLow}},
		{200, 1000, []providerv1.StateDiskLevel{diskNearlyLow}},
		{399, 1000, []providerv1.StateDiskLevel{diskNearlyLow}},
		{400, 1000, []providerv1.StateDiskLevel{diskOK}},
		{10_000, 9, []providerv1.StateDiskLevel{diskLow}},
		{10_000, 10, []providerv1.StateDiskLevel{diskLow, diskNearlyLow}},
		{10_000, 19, []providerv1.StateDiskLevel{diskLow, diskNearlyLow}},
		{10_000, 20, []providerv1.StateDiskLevel{diskNearlyLow}},
		{10_000, 39, []providerv1.StateDiskLevel{diskNearlyLow}},
		{10_000, 40, []providerv1.StateDiskLevel{diskOK}},
	} {
		for _, l := range []providerv1.StateDiskLevel{0, diskOK, diskNearlyLow, diskLow, diskNotMeasured} {
			want := false
			for _, a := range tc.allowed {
				want = want || a == l
			}
			if err := hostidentity.VerifyStateDisk(diskOf(tc.free, tc.inodes, l)); (err == nil) != want {
				t.Errorf("%d bytes, %d inodes, level %s: %v, want accepted %v", tc.free, tc.inodes, l, err, want)
			}
		}
	}
	// No fixed number of inodes: only the bytes count.
	d := diskOf(400, 0, diskOK)
	d.TotalInodes = 0
	if err := hostidentity.VerifyStateDisk(d); err != nil {
		t.Errorf("no inode limit: %v", err)
	}
	if err := hostidentity.VerifyStateDisk(&providerv1.StateDisk{Level: diskNotMeasured}); err != nil {
		t.Errorf("not measured: %v", err)
	}
}

// TestVerifyStateDisk_Rules: numbers a filesystem or an agent cannot have are
// refused, also those chosen to overflow a multiple of the reserve.
func TestVerifyStateDisk_Rules(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(d *providerv1.StateDisk)
		want string
	}{
		"free above total":        {func(d *providerv1.StateDisk) { d.FreeBytes = d.TotalBytes + 1 }, "more free than it holds"},
		"free inodes above total": {func(d *providerv1.StateDisk) { d.FreeInodes = d.TotalInodes + 1 }, "more free than it holds"},
		"free inodes, no limit":   {func(d *providerv1.StateDisk) { d.TotalInodes = 0 }, "more free than it holds"},
		"no size":                 {func(d *providerv1.StateDisk) { d.FreeBytes, d.TotalBytes = 0, 0 }, "0 bytes"},
		"no reserve":              {func(d *providerv1.StateDisk) { d.ReserveBytes = 0 }, "reserve"},
		"no inode reserve":        {func(d *providerv1.StateDisk) { d.ReserveInodes = 0 }, "reserve"},
		"reserve too large":       {func(d *providerv1.StateDisk) { d.ReserveBytes = hostidentity.MaxStateDiskReserve + 1 }, "reserve"},
		// 4 * 2^62 is 0 in 64 bits: any free space would read as OK.
		"reserve that overflows":       {func(d *providerv1.StateDisk) { d.ReserveBytes = 1 << 62 }, "reserve"},
		"inode reserve that overflows": {func(d *providerv1.StateDisk) { d.ReserveInodes = 1 << 62 }, "reserve"},
		"not measured with numbers":    {func(d *providerv1.StateDisk) { d.Level = diskNotMeasured }, "carries numbers"},
	} {
		t.Run(name, func(t *testing.T) {
			d := diskOf(5000, 500, diskOK)
			tc.edit(d)
			if err := hostidentity.VerifyStateDisk(d); !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyStateDisk = %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
	if err := hostidentity.VerifyStateDisk(nil); !errors.Is(err, hostidentity.ErrAnswer) {
		t.Fatalf("no report: %v", err)
	}
}

// v2 is a store capacity of content version 2 for a request of version 2.
func v2(d *providerv1.StateDisk) *providerv1.StoreCapacity {
	return &providerv1.StoreCapacity{RequestedVersion: 2, Version: 2, LiveBytes: 10, ThresholdBytes: 1000, Level: levelOK, StateDisk: d}
}

// TestVerifyAnswer_StateDiskVersions: what a manager takes from an older and
// from a current agent, for both versions it may ask for.
func TestVerifyAnswer_StateDiskVersions(t *testing.T) {
	const oldAPI, newAPI = hostidentity.StateDiskAgentAPIVersion - 1, hostidentity.StateDiskAgentAPIVersion
	f := newAnswerFixture(t)
	v1 := func(requested uint32) *providerv1.StoreCapacity {
		return &providerv1.StoreCapacity{RequestedVersion: requested, Version: 1, LiveBytes: 10, ThresholdBytes: 1000, Level: levelOK}
	}
	v1Disk := v1(2)
	v1Disk.StateDisk = diskOf(5000, 500, diskOK)
	for name, tc := range map[string]struct {
		asked, api uint32
		c          *providerv1.StoreCapacity
		want       string // empty: accepted
	}{
		"asks 1, older agent":                         {1, oldAPI, v1(1), ""},
		"asks 1, current agent":                       {1, newAPI, v1(1), ""},
		"asks 2, older agent":                         {2, oldAPI, v1(2), ""},
		"asks 2, current agent":                       {2, newAPI, v2(diskOf(5000, 500, diskOK)), ""},
		"asks 2, current agent, not measured":         {2, newAPI, v2(&providerv1.StateDisk{Level: diskNotMeasured}), ""},
		"asks 2, current agent answers 1":             {2, newAPI, v1(2), "without the state filesystem"},
		"asks 2, version 2 without the filesystem":    {2, newAPI, v2(nil), "no state filesystem"},
		"asks 2, version 1 with the filesystem":       {2, oldAPI, v1Disk, "in a store capacity of version 1"},
		"asks 1, version 2":                           {1, newAPI, v2(diskOf(5000, 500, diskOK)), "echoes version 2"},
		"asks 2, a level that contradicts":            {2, newAPI, v2(diskOf(50, 500, diskOK)), "does not match its numbers"},
		"asks 2, the store not measured, the disk is": {2, newAPI, notMeasuredStore(diskOf(5000, 500, diskOK)), ""},
	} {
		t.Run(name, func(t *testing.T) {
			ha, exp := f.storeAnswer(tc.c)
			ha.AgentApiVersion, exp.StoreCapacityVersion = tc.api, tc.asked
			v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
			if tc.want != "" {
				if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("VerifyAnswer = %v, want a refusal containing %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(v.Host.GetStoreCapacity(), tc.c) {
				t.Errorf("verified %v, want %v", v.Host.GetStoreCapacity(), tc.c)
			}
		})
	}
}

func notMeasuredStore(d *providerv1.StateDisk) *providerv1.StoreCapacity {
	return &providerv1.StoreCapacity{RequestedVersion: 2, Version: 2, Level: providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED, StateDisk: d}
}

// TestVerifyAnswer_StateDiskSigned: the report is part of the signed body, so
// one changed on its way fails verification, also a change that keeps the
// contract's rules.
func TestVerifyAnswer_StateDiskSigned(t *testing.T) {
	f := newAnswerFixture(t)
	ha, exp := f.storeAnswer(v2(diskOf(50, 500, diskLow)))
	ha.AgentApiVersion, exp.StoreCapacityVersion = hostidentity.StateDiskAgentAPIVersion, 2
	blob := f.sign(t, ha)
	if _, err := hostidentity.VerifyAnswer(blob, exp); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(c *providerv1.StoreCapacity){
		"raised to OK": func(c *providerv1.StoreCapacity) { c.StateDisk = diskOf(5000, 500, diskOK) },
		"not measured": func(c *providerv1.StoreCapacity) { c.StateDisk = &providerv1.StateDisk{Level: diskNotMeasured} },
		"downgraded":   func(c *providerv1.StoreCapacity) { c.StateDisk, c.Version = nil, 1 },
	} {
		t.Run(name, func(t *testing.T) {
			body := &providerv1.HostAnswer{}
			if err := proto.Unmarshal(blob.GetBody(), body); err != nil {
				t.Fatal(err)
			}
			edit(body.StoreCapacity)
			raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			tampered := proto.CloneOf(blob)
			tampered.Body = raw
			if _, err := hostidentity.VerifyAnswer(tampered, exp); !errors.Is(err, hostidentity.ErrAnswer) ||
				!strings.Contains(err.Error(), "signature does not verify") {
				t.Fatalf("VerifyAnswer = %v, want a signature failure", err)
			}
		})
	}
}
