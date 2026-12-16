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

package cloudhypervisor

import (
	"context"
	"io/fs"
)

// HoldVMForTest takes vm's lock as a running step does; the returned
// function gives it back.
func (e *Executor) HoldVMForTest(vm string) func() {
	release, _ := e.vmLocks.acquire(context.Background(), vm, false)
	return release
}

// BeginStopForTest marks StopAll begun, as its first step does.
func (e *Executor) BeginStopForTest() { e.stopping.Store(true) }

// SetFileDeviceForTest replaces the device read of the runtime directory's
// one-file-system check; the returned function restores it.
func SetFileDeviceForTest(f func(fi fs.FileInfo) (uint64, bool)) func() {
	old := fileDevice
	fileDevice = f
	return func() { fileDevice = old }
}
