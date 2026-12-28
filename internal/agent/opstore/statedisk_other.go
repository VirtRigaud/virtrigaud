//go:build !linux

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

package opstore

import "errors"

// dirStateDisk measures nothing off Linux, so new operations are refused; the
// agent runs on Linux only.
type dirStateDisk string

// StateDisk implements StateDiskSource.
func (dirStateDisk) StateDisk() (DiskSpace, error) {
	return DiskSpace{}, errors.New("the state filesystem's free space is measured on Linux only")
}
