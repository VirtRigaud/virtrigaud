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
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// managerSubprocessCrashAtEnv carries the --dev-crash-at value
// TestDevCrashFlag_DevBuild's child process starts main() with.
const managerSubprocessCrashAtEnv = "VIRTRIGAUD_TEST_DEV_CRASH_AT"

// TestDevCrashFlag_DevBuild: a development build refuses an invalid
// --dev-crash-at value at startup (exit 1), and accepts a valid one (the
// child then stops only because it finds no cluster).
func TestDevCrashFlag_DevBuild(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = []string{"manager", "--dev-crash-at=" + os.Getenv(managerSubprocessCrashAtEnv)}
		main()
		return
	}
	run := func(value string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDevCrashFlag_DevBuild$") // #nosec G204 -- re-runs this test binary
		cmd.Env = append(os.Environ(), managerSubprocessEnv+"=1", managerSubprocessCrashAtEnv+"="+value,
			"KUBECONFIG="+t.TempDir()+"/none", "KUBERNETES_SERVICE_HOST=", "HOME="+t.TempDir())
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "the manager must exit: %s", out)
		assert.Equal(t, 1, exitErr.ExitCode())
		return string(out)
	}
	assert.Contains(t, run("after-sent"), "unknown crash point")
	assert.NotContains(t, run("after-send:2"), "invalid --dev-crash-at")
}
