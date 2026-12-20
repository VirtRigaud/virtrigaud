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

package daemon

import (
	"fmt"
	"os"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// devJournalHooks returns no hook in a release build, and refuses to start
// when the development crash environment is set: a release agent never runs
// with a crash point or a shrunken anchor rotation armed, and never ignores
// a request for one without saying so (a release build refuses
// Options.Hooks before it gets here).
func devJournalHooks(logr.Logger, func(journal.Point)) (journal.Hooks, int64, error) {
	for _, name := range []string{DevCrashEnv, DevAnchorRotateEnv} {
		if os.Getenv(name) != "" {
			return journal.Hooks{}, 0, fmt.Errorf("%s is set, and the development crash hooks are not compiled into this build "+
				"(they need the virtrigaud_dev build tag)", name)
		}
	}
	return journal.Hooks{}, 0, nil
}
