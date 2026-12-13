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

package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// TestClockKeys checks that the pins parse as a host parses them and that
// the printed flags are accepted by the manager's reset flag checks and
// load.
func TestClockKeys(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "clock")
	var out, errOut bytes.Buffer
	if err := runClockKeys([]string{"-out", dir}, &out, &errOut); err != nil {
		t.Fatalf("clock-keys: %v (%s)", err, errOut.String())
	}
	pins, err := trust.LoadClockPins(dir, nil)
	if err != nil {
		t.Fatalf("load pins: %v", err)
	}
	if len(pins.Reset) != 1 || len(pins.Time) != 3 {
		t.Fatalf("pins: %d reset, %d time; want 1 and 3", len(pins.Reset), len(pins.Time))
	}
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var rf fencing.ResetFlags
	rf.Register(fs, "")
	if err := fs.Parse(strings.Fields(out.String())); err != nil {
		t.Fatalf("parse the printed flags: %v", err)
	}
	if rf.SingleTimeSource {
		t.Fatal("two reset sources must not ask for the single time source flag")
	}
	if err := rf.Check(true); err != nil {
		t.Fatalf("reset flags check: %v", err)
	}
	if reset, proof, err := rf.LoadTimeSources(); err != nil || len(reset) != 2 || len(proof) != 1 {
		t.Fatalf("load time sources: %d reset, %d proof, %v", len(reset), len(proof), err)
	}
	for _, f := range []string{clockResetIssuerFile, "time-reset-a.pem", "time-reset-b.pem", "time-proof-a.pem"} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %v, want 0600", f, fi.Mode().Perm())
		}
	}
	if err := runClockKeys([]string{"-out", dir}, &out, &errOut); err == nil {
		t.Fatal("a second run over the same directory must be refused")
	}
}

// TestClockKeysSingleSource checks that one reset source asks for the
// development single-source flag.
func TestClockKeysSingleSource(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := runClockKeys([]string{"-out", filepath.Join(t.TempDir(), "c"), "-reset-sources", "only", "-proof-sources", ""},
		&out, &errOut); err != nil {
		t.Fatalf("clock-keys: %v", err)
	}
	if !strings.Contains(out.String(), "--"+fencing.DevResetSingleTimeSourceFlagName) {
		t.Fatalf("flags %q lack the single time source flag", out.String())
	}
}
