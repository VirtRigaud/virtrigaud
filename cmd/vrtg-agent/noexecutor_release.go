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

import "github.com/go-logr/logr"

// logNoExecutor reports, in a release build, that shutdown-vms stopped
// nothing: this build has only the executor none and runs no VMs, so there is
// nothing to advise and nothing wrong.
func logNoExecutor(log logr.Logger) {
	log.Info("this build has no executor, so shutdown-vms stopped nothing")
}
