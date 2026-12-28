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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const sysusersFragment = "virtrigaud-agent.sysusers.conf"

// The users the fragment creates, with the id each user and its group get.
var agentUsers = map[string]string{
	"virtrigaud-agent": "564", "virtrigaud-signer": "565", "virtrigaud-anchor": "566", "virtrigaud-answer-signer": "567",
}

// TestSysusersOnAnEmptyHost runs the host's own systemd-sysusers on the
// fragment in an empty root directory, where only root and its group exist, and
// again on a root the earlier fragment set up, which lacks the anchor user.
func TestSysusersOnAnEmptyHost(t *testing.T) {
	for _, bin := range []string{"systemd-sysusers", "fakeroot"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("no %s", bin)
		}
	}
	b, err := os.ReadFile(filepath.Join(unitDir, sysusersFragment))
	if err != nil {
		t.Fatal(err)
	}
	const anchor = "u virtrigaud-anchor 566 "
	if !strings.Contains(string(b), anchor) {
		t.Fatalf("no line %q", anchor)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"passwd": "root:x:0:0::/root:/bin/sh\n", "group": "root:x:0:\n"} {
		if err := os.WriteFile(filepath.Join(root, "etc", name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(fragment string) map[string]string {
		t.Helper()
		cmd := exec.Command("fakeroot", "systemd-sysusers", "--root="+root, "-")
		cmd.Stdin = strings.NewReader(fragment)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("systemd-sysusers does not run here: %v\n%s", err, out)
		}
		passwd, err := os.ReadFile(filepath.Join(root, "etc", "passwd"))
		if err != nil {
			t.Fatal(err)
		}
		users := map[string]string{}
		for _, l := range strings.Split(string(passwd), "\n") {
			if f := strings.Split(l, ":"); len(f) > 3 && f[0] != "root" {
				users[f[0]] = f[2]
				if f[2] != f[3] {
					t.Errorf("%s has uid %s and gid %s", f[0], f[2], f[3])
				}
			}
		}
		return users
	}
	// Control: the line written as uid:gid creates no anchor user.
	if _, ok := run(strings.Replace(string(b), anchor, "u virtrigaud-anchor 566:566 ", 1))["virtrigaud-anchor"]; ok {
		t.Error("the earlier fragment creates the anchor user: this test shows nothing")
	}
	if got := run(string(b)); fmt.Sprint(got) != fmt.Sprint(agentUsers) {
		t.Errorf("users %v, want %v", got, agentUsers)
	}
}

// TestSetupReportsAMissingUser runs the setup unit's own check with an id
// command that knows every user but one.
func TestSetupReportsAMissingUser(t *testing.T) {
	starts := parseUnit(t, setupUnit)["Service"]["ExecStart"]
	i := slices.IndexFunc(starts, func(v string) bool { return strings.Contains(v, "does not exist") })
	if i < 1 || !strings.Contains(starts[i-1], "systemd-sysusers") {
		t.Fatalf("no check right after systemd-sysusers: %q", starts)
	}
	script, ok := strings.CutPrefix(starts[i], "/bin/sh -c '")
	if !ok || !strings.HasSuffix(script, "'") {
		t.Fatalf("unexpected command %q", starts[i])
	}
	script = strings.ReplaceAll(strings.TrimSuffix(script, "'"), "$$", "$")
	for missing := range agentUsers {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "id"), []byte("#!/bin/sh\n[ \"$2\" != "+missing+" ]\n"), 0o755); err != nil { // #nosec G306 -- a test's stub
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s: %v", missing, err)
		}
		if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "<3>the user "+missing+" does not exist") {
			t.Errorf("%s is missing: %q", missing, out)
		}
	}
}
