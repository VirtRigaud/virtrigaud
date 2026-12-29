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

package setaside

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
)

// cgroupTree makes a directory tree that is read as a cgroup v2 tree: each key
// is a cgroup, its value "<populated> <pids...>".
func cgroupTree(t *testing.T, groups map[string]string) func() (cgroupfs.Dir, error) {
	t.Helper()
	root := t.TempDir()
	for g, v := range groups {
		d := filepath.Join(root, g)
		must(t, os.MkdirAll(d, 0o700))
		pop, procs, _ := strings.Cut(v, " ")
		must(t, os.WriteFile(filepath.Join(d, "cgroup.events"), []byte("populated "+pop+"\nfrozen 0\n"), 0o600))
		must(t, os.WriteFile(filepath.Join(d, "cgroup.procs"), []byte(strings.ReplaceAll(procs, " ", "\n")), 0o600))
	}
	return func() (cgroupfs.Dir, error) {
		return cgroupfs.Open(root, cgroupfs.Options{Statfs: func(_ int, st *unix.Statfs_t) error {
			st.Type = unix.CGROUP2_SUPER_MAGIC
			return nil
		}})
	}
}

const scope = "vrtg.slice/vrtg-vms.scope"

func TestScopeEmpty(t *testing.T) {
	quiet := func(more ...string) map[string]string {
		g := map[string]string{"vrtg.slice": "1", scope: "1", scope + "/anchor": "1 100", scope + "/vms": "0", scope + "/helpers": "0"}
		for i := 0; i < len(more); i += 2 {
			g[more[i]] = more[i+1]
		}
		return g
	}
	for name, tc := range map[string]struct {
		groups map[string]string
		busy   string
	}{
		"no slice: a host rebooted with a quarantined store": {groups: map[string]string{"system.slice": "1"}},
		"no scope":                   {groups: map[string]string{"vrtg.slice": "1"}},
		"only the anchor":            {groups: quiet()},
		"stopped VMs' leaves":        {groups: quiet(scope+"/vms/vm-1", "0")},
		"a VM":                       {groups: quiet(scope+"/vms", "1", scope+"/vms/vm-1", "1 200"), busy: "vms"},
		"a helper":                   {groups: quiet(scope+"/helpers", "1"), busy: "helpers"},
		"a second process in anchor": {groups: quiet(scope+"/anchor", "1 100 101"), busy: "anchor"},
		"a cgroup below the anchor":  {groups: quiet(scope+"/anchor/x", "0"), busy: "anchor"},
		"an unknown cgroup":          {groups: quiet(scope+"/other", "1"), busy: "other"},
		"a process in the scope":     {groups: quiet(scope, "1 300"), busy: "vrtg-vms.scope"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ScopeEmpty(cgroupTree(t, tc.groups))
			if tc.busy == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if tc.busy != "" && (!errors.Is(err, errScopeBusy) || !strings.Contains(err.Error(), tc.busy)) {
				t.Errorf("%v, want busy in %s", err, tc.busy)
			}
		})
	}
	for name, edit := range map[string]func(root string) error{
		"no events file": func(r string) error { return os.Remove(filepath.Join(r, scope, "vms", "cgroup.events")) },
		"a malformed one": func(r string) error {
			return os.WriteFile(filepath.Join(r, scope, "vms", "cgroup.events"), []byte("x"), 0o600)
		},
		"no scope events": func(r string) error { return os.Remove(filepath.Join(r, scope, "cgroup.events")) },
		"no procs file":   func(r string) error { return os.Remove(filepath.Join(r, scope, "cgroup.procs")) },
		"a file as slice": func(r string) error {
			return errors.Join(os.RemoveAll(filepath.Join(r, "vrtg.slice")), os.WriteFile(filepath.Join(r, "vrtg.slice"), nil, 0o600))
		},
		"a link as scope": func(r string) error {
			return errors.Join(os.RemoveAll(filepath.Join(r, scope)), os.Symlink(r, filepath.Join(r, scope)))
		},
		"no anchor's file": func(r string) error { return os.Remove(filepath.Join(r, scope, "anchor", "cgroup.procs")) },
	} {
		t.Run("unreadable: "+name, func(t *testing.T) {
			open := cgroupTree(t, quiet())
			d, err := open()
			must(t, err)
			root, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(d.Fd()))
			must(t, err)
			_ = d.Close()
			must(t, edit(root))
			if err := ScopeEmpty(open); err == nil || !strings.Contains(err.Error(), "cannot be read") {
				t.Errorf("%v, want a refusal", err)
			}
		})
	}
	if err := ScopeEmpty(func() (cgroupfs.Dir, error) { return cgroupfs.Open(t.TempDir(), cgroupfs.Options{}) }); !errors.Is(err, cgroupfs.ErrNotCgroup2) {
		t.Errorf("not a cgroup tree: %v", err)
	}
}
