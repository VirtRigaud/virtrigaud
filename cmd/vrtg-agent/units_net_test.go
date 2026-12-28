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
	"slices"
	"strings"
	"testing"
)

// TestNetHelperUnitProperties: the net role's unit holds CAP_NET_ADMIN only,
// in the host's network namespace but with no IP traffic, AF_UNIX and
// AF_NETLINK sockets only, /dev/net/tun as its one device, cut off from PID 1
// like the vmm and fs roles, with the other roles' common hardening, and
// its socket like theirs. The agent's unit does not pull it in: networking
// is enabled per host.
func TestNetHelperUnitProperties(t *testing.T) {
	const name = "vrtg-helper-net.service"
	u := parseUnit(t, name)
	devOnlyHeader(t, name, u)
	for key, want := range map[string]string{
		"Type": "notify", "NotifyAccess": "main", "Slice": helperSlice, "Restart": "always", "RestartSec": "2",
		"RestartPreventExitStatus": "2", "NoNewPrivileges": "yes", "AmbientCapabilities": "",
		"CapabilityBoundingSet": "CAP_NET_ADMIN", "ProtectSystem": "strict", "ProtectHome": "yes", "PrivateTmp": "yes",
		"PrivateDevices": "no", "DevicePolicy": "closed", "DeviceAllow": "/dev/net/tun rw",
		"PrivateNetwork": "no", "IPAddressDeny": "any", "PrivateIPC": "yes",
		"ProtectKernelTunables": "yes", "ProtectKernelModules": "yes", "ProtectKernelLogs": "yes", "ProtectClock": "yes",
		"ProtectHostname": "yes", "ProtectControlGroups": "yes", "ProtectProc": "default", "ProcSubset": "pid",
		"TemporaryFileSystem": "/run:ro", "BindReadOnlyPaths": "/run/systemd/notify",
		"RestrictNamespaces": "yes", "RestrictRealtime": "yes", "RestrictSUIDSGID": "yes", "LockPersonality": "yes",
		"MemoryDenyWriteExecute": "yes", "RestrictAddressFamilies": "AF_UNIX AF_NETLINK", "SystemCallArchitectures": "native",
		"SystemCallErrorNumber": "EPERM", "LimitCORE": "0", "UMask": "0077", "TasksMax": "32", "MemoryMax": "64M",
		"LogRateLimitIntervalSec": "30s", "LogRateLimitBurst": "20000",
		"ExecStart": helperBinary + " serve --role=net",
	} {
		if got := u.one(t, "Service", key); got != want {
			t.Errorf("%s: [Service] %s = %q, want %q", name, key, got, want)
		}
	}
	if filters := u["Service"]["SystemCallFilter"]; !slices.Equal(filters, []string{"@system-service", helperDenyList}) {
		t.Errorf("%s: SystemCallFilter = %q", name, filters)
	}
	for _, key := range []string{"User", "Group", "DynamicUser", "Delegate", "SecureBits", "SystemCallLog", "ReadWritePaths", "StateDirectory"} {
		if v, ok := u["Service"][key]; ok {
			t.Errorf("%s: [Service] %s = %v is set", name, key, v)
		}
	}
	for _, dep := range []string{setupUnit, "vrtg-helper-net.socket"} {
		if !slices.Contains(u.unitNames("Unit", "Requires"), dep) || !slices.Contains(u.unitNames("Unit", "After"), dep) {
			t.Errorf("%s: does not require and start after %s", name, dep)
		}
	}
	sock := parseUnit(t, "vrtg-helper-net.socket")
	devOnlyHeader(t, "vrtg-helper-net.socket", sock)
	for key, want := range map[string]string{
		"ListenSequentialPacket": helperSockDir + "/net.sock", "SocketUser": "root",
		"SocketGroup": "virtrigaud-agent", "SocketMode": "0660", "Accept": "no",
	} {
		if got := sock.one(t, "Socket", key); got != want {
			t.Errorf("net socket: [Socket] %s = %q, want %q", key, got, want)
		}
	}
	// Enabling the socket makes the agent's start pull it in, also where
	// sockets.target was started before the unit existed (a system extension
	// merged during the boot); it is up before the agent.
	if got := sock.unitNames("Install", "WantedBy"); !slices.Equal(got, []string{"sockets.target", agentUnit}) {
		t.Errorf("net socket: [Install] WantedBy = %v", got)
	}
	if !slices.Contains(sock.unitNames("Unit", "Before"), agentUnit) {
		t.Errorf("net socket: not ordered before %s", agentUnit)
	}
	dropIn := parseUnit(t, upholdsDropIn)
	for section, keys := range dropIn {
		for k := range keys {
			if slices.Contains(dropIn.unitNames(section, k), "vrtg-helper-net.socket") {
				t.Errorf("%s: [%s] %s starts the net socket on every host", upholdsDropIn, section, k)
			}
		}
	}
	agent := parseUnit(t, agentUnit)
	for _, key := range []string{"Wants", "Requires", "After"} {
		for _, n := range agent.unitNames("Unit", key) {
			if strings.HasPrefix(n, "vrtg-helper-net") {
				t.Errorf("agent: %s=%s: networking must be enabled per host", key, n)
			}
		}
	}
}
