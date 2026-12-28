//go:build !virtrigaud_dev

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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReleaseBuildHasNoStoreSetAside: a release build's store command does
// nothing: exit 1 with a message naming the development build, and nothing in
// the state directory changes.
func TestReleaseBuildHasNoStoreSetAside(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "quarantine"), []byte("io_error"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"store"}, {"store", "set-aside"}, {"store", "set-aside", "--state-dir=" + dir, "--csr=a", "--certificate=b", "--uri=c"}} {
		var stdout, stderr bytes.Buffer
		if code := realMain(args, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "development builds") {
			t.Errorf("%v: exit %d\n%s", args, code, stderr.String())
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "quarantine" {
		t.Errorf("the state directory changed: %v %v", entries, err)
	}
}
