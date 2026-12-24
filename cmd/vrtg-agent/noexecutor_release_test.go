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
	"strings"
	"testing"
)

// checkNoExecutorLog: a release build, which has only the executor none,
// logs plain information and gives no advice it cannot follow.
func checkNoExecutorLog(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, `"level":"INFO"`) || !strings.Contains(out, "this build has no executor") {
		t.Errorf("release log: %s", out)
	}
	for _, bad := range []string{`"level":"WARN"`, "drop-in", "--executor", "ExecStop"} {
		if strings.Contains(out, bad) {
			t.Errorf("release log contains %q: %s", bad, out)
		}
	}
}
