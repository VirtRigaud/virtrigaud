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

package opstore_test

import (
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// scopeRecords: this build has no VM scope records, so it must refuse a store
// that holds one.
const scopeRecords = false

// scopeOptions changes nothing in this build.
func scopeOptions(o journal.Options) journal.Options { return o }

// putScope and checkScope are never reached in this build.
func putScope(t *testing.T, _ *journal.Store)   { t.Fatal("no scope records in this build") }
func checkScope(t *testing.T, _ *journal.Store) { t.Fatal("no scope records in this build") }
