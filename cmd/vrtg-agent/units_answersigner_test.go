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
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestAnswerSignerUnitProperties: the host answer signer's unit runs as its
// own user (neither the agent's nor the host key signer's), with the same
// confinement as the host key signer's, writes only its socket directory
// (its key is read only), and depends on no unit of the agent's.
func TestAnswerSignerUnitProperties(t *testing.T) {
	u := parseUnit(t, answerSignerUnit)
	for key, want := range map[string]string{
		"Type": "notify", "NotifyAccess": "main", "NoNewPrivileges": "yes", "Restart": "always", "KillMode": "process",
		"CapabilityBoundingSet": "", "AmbientCapabilities": "", "User": "virtrigaud-answer-signer", "Group": "virtrigaud-answer-signer",
		"LimitCORE": "0", "MemorySwapMax": "0", "ReadWritePaths": "/run/virtrigaud-answer-signer", "UMask": "0077",
		"SystemCallErrorNumber": "EPERM", "ProtectSystem": "strict", "ProtectHome": "yes", "RestartPreventExitStatus": "2",
		"ProtectProc": "invisible", "PrivateIPC": "yes", "PrivateNetwork": "yes", "PrivateTmp": "yes", "PrivateDevices": "yes",
		"RestrictAddressFamilies": "AF_UNIX", "MemoryDenyWriteExecute": "yes", "SystemCallArchitectures": "native",
		"RestrictNamespaces": "yes", "LockPersonality": "yes", "RestrictSUIDSGID": "yes", "ProtectKernelTunables": "yes",
		"ProtectKernelModules": "yes", "ProtectKernelLogs": "yes", "ProtectControlGroups": "yes", "ProtectClock": "yes",
		"ProtectHostname": "yes", "RestrictRealtime": "yes",
	} {
		if got := u.one(t, "Service", key); got != want {
			t.Errorf("[Service] %s = %q, want %q", key, got, want)
		}
	}
	if got := u["Service"]["SystemCallFilter"]; !slices.Equal(got, []string{"@system-service", "~@privileged"}) {
		t.Errorf("SystemCallFilter = %v", got)
	}
	if u.one(t, "Service", "ExecStart") != binaryPath+" answer-signer run" {
		t.Errorf("ExecStart = %q", u.one(t, "Service", "ExecStart"))
	}
	for _, other := range []string{agentUnit, signerUnit} {
		o := parseUnit(t, other)
		for _, key := range []string{"User", "Group"} {
			if u.one(t, "Service", key) == o.one(t, "Service", key) {
				t.Errorf("[Service] %s is %s's: the users must be separate", key, other)
			}
		}
	}
	for _, key := range []string{"Delegate", "Slice", "PrivateUsers", "StateDirectory", "ExecReload"} {
		if _, ok := u["Service"][key]; ok {
			t.Errorf("[Service] %s is set", key)
		}
	}
	for section, keys := range u {
		for _, k := range dependencyKeys {
			for _, v := range keys[k] {
				if strings.Contains(v, agentUnit) || strings.Contains(v, bootStartUnit) || strings.Contains(v, "vrtg-vm-shutdown") {
					t.Errorf("[%s] %s=%s: the answer signer depends on nothing of the agent", section, k, v)
				}
			}
		}
	}
	sysusers, err := os.ReadFile(filepath.Join(unitDir, "virtrigaud-agent.sysusers.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sysusers), "u virtrigaud-answer-signer ") {
		t.Errorf("sysusers does not declare the answer signer's user")
	}
	tmpfiles, err := os.ReadFile(filepath.Join(unitDir, "virtrigaud-agent.tmpfiles.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"d /var/lib/virtrigaud-answer-signer 0700 virtrigaud-answer-signer virtrigaud-answer-signer -",
		"d /run/virtrigaud-answer-signer     2750 virtrigaud-answer-signer virtrigaud-agent -",
	} {
		if !strings.Contains(string(tmpfiles), want) {
			t.Errorf("tmpfiles lacks %q", want)
		}
	}
}
