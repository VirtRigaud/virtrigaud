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

package controller

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/yaml"

	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// The chart's alerts on the state filesystem of the per-host agents: what they
// fire on, for how long, how loud, and that every series they name is one the
// manager exports.
func TestHostStateDisk_ChartAlerts(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	out, err := exec.Command(helm, "template", "rel", filepath.Join("..", "..", "charts", "virtrigaud"), // #nosec G204 -- fixed arguments
		"--set", "observability.prometheus.enabled=true", "--set", "observability.prometheus.prometheusRule.enabled=true",
		"--api-versions", "monitoring.coreos.com/v1", "-s", "templates/prometheusrule.yaml").CombinedOutput()
	require.NoError(t, err, string(out))
	var rule struct {
		Spec struct {
			Groups []struct {
				Name  string `json:"name"`
				Rules []struct {
					Alert       string            `json:"alert"`
					Expr        string            `json:"expr"`
					For         string            `json:"for"`
					Labels      map[string]string `json:"labels"`
					Annotations map[string]string `json:"annotations"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(out, &rule))

	metrics.SetHostAgentStateDisk("ns", "chart-alerts", metrics.HostAgentStateDisk{InodesLimited: true})
	t.Cleanup(func() { metrics.DeleteHostAgentStateDisk("ns", "chart-alerts") })
	exported := map[string]bool{}
	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	for _, f := range families {
		exported[f.GetName()] = true
	}
	got := map[string]string{}
	for _, g := range rule.Spec.Groups {
		if g.Name != "virtrigaud.agent-state-disk.rules" {
			continue
		}
		for _, r := range g.Rules {
			got[r.Alert] = r.Labels["severity"] + " " + r.For
			names := regexp.MustCompile(`virtrigaud_\w+`).FindAllString(r.Expr, -1)
			assert.NotEmpty(t, names, r.Alert)
			for _, n := range names {
				assert.True(t, exported[n], "%s names %s, which the manager does not export", r.Alert, n)
			}
			assert.Contains(t, r.Annotations["description"], stateDiskDoc, r.Alert)
			switch r.Alert {
			case "VirtRigaudHostAgentStateDiskRefusing":
				// One alert for both causes: it neither starts again when they
				// alternate nor pages twice.
				assert.Equal(t, "max by (namespace, host) (virtrigaud_host_agent_state_disk_refusing) == 1", r.Expr)
				assert.Contains(t, r.Annotations["description"], "low on free space or inodes, or cannot be measured")
				assert.Contains(t, r.Annotations["description"], HostConditionAgentStateDiskPressure)
			}
		}
	}
	assert.Equal(t, map[string]string{"VirtRigaudHostAgentStateDiskRefusing": "critical 1m",
		"VirtRigaudHostAgentStateDiskNearlyLow": "warning 15m"}, got)
}
