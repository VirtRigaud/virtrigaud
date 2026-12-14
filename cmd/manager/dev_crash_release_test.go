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
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDevCrashFlag_ReleaseBuildRefusesAtStartup: a release build stops at
// once (exit 1, before any cluster connection) when --dev-crash-at is set,
// with an error that says the hook is not compiled in.
func TestDevCrashFlag_ReleaseBuildRefusesAtStartup(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = []string{"manager", "--dev-crash-at=after-send"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDevCrashFlag_ReleaseBuildRefusesAtStartup$") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), managerSubprocessEnv+"=1",
		"KUBECONFIG="+t.TempDir()+"/none", "KUBERNETES_SERVICE_HOST=", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the manager must exit: %s", out)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "invalid --dev-crash-at")
	assert.Contains(t, string(out), "not compiled into this build")
}
