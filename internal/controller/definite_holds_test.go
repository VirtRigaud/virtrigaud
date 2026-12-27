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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A force-delete releases a VM at once only from a hold that names definite
// evidence (holdEvidence). This test lists every place that names one, so a new
// one, or one that moved, fails here until it was reviewed: the evidence must be
// a verified answer the host signed for a request of this reconcile, or a fact
// that no retry, later read, rollout or restart changes.

// definiteHold is one (file, function, evidence) triple.
type definiteHold struct{ file, function, evidence string }

// definiteHolds is the reviewed list, with the number of references.
var definiteHolds = map[definiteHold]int{
	// Verified answers signed for the request this reconcile made.
	{"virtualmachine_operation_answers.go", "driveSigned", "evidenceSignedQuarantine"}:     1, // agent state QUARANTINED
	{"virtualmachine_operation_answers.go", "driveSigned", "evidenceSignedRetired"}:        1, // RETIRED under an earlier enrolment
	{"virtualmachine_operation_answers.go", "driveSigned", "evidenceSignedUnknownToAgent"}: 1, // UNKNOWN_TO_AGENT
	{"virtualmachine_operation_answers.go", "driveSigned", "evidenceSignedOutcomeUnknown"}: 1, // OUTCOME_UNKNOWN, no other state
	{"host_ledger_retire.go", "retireAnswer", "evidenceSignedQuarantine"}:                  2, // QUARANTINED, and op_trace_found, which quarantines
	// The VM's Delete ended FAILED_DIRTY on a signed answer: now, or as its
	// marker records.
	{"virtualmachine_operation_identity.go", "closeAttempt", "evidenceDeleteDirty"}: 1,
	{"virtualmachine_operation_identity.go", "startAttempt", "evidenceDeleteDirty"}: 1,
	// The authenticated ledger record of the operation's store is archived.
	{"host_ledger_retire.go", "storeLost", "evidenceStoreReplaced"}: 1,
	// The VM's own status, read whole: an id or a binding and no Create.
	{"virtualmachine_operation_identity.go", "identityDelete", "evidenceRecordLost"}: 1,
	// The Host object as read: spec.revoked, which cannot be cleared, or a
	// deletion time, with its enrolment gone.
	{"virtualmachine_force_hold.go", "hostGone", "evidenceHostRevoked"}: 1,
	{"virtualmachine_force_hold.go", "hostGone", "evidenceHostDeleted"}: 1,
}

// findDefiniteHolds lists the references to evidence constants, the settle
// calls without one, and the writes of forceHold.evidence and forceFacts.hold
// outside their setters, in the non-test files of dir.
func findDefiniteHolds(t *testing.T, dir string) (map[definiteHold]int, []string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	found, other, fset := map[definiteHold]int{}, []string{}, token.NewFileSet()
	isEvidence := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && strings.HasPrefix(id.Name, "evidence") && id.Name != "evidence"
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		base := filepath.Base(path)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					if isEvidence(x) {
						found[definiteHold{base, fn.Name.Name, x.Name}]++
					}
				case *ast.CallExpr:
					if calleeName(x) == "settle" && (len(x.Args) != 1 || !isEvidence(x.Args[0])) {
						other = append(other, fmt.Sprintf("%s: %s settles on something that is no evidence constant", base, fn.Name.Name))
					}
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						sel, ok := l.(*ast.SelectorExpr)
						if ok && (sel.Sel.Name == "evidence" && fn.Name.Name != "settle" || sel.Sel.Name == "hold" && fn.Name.Name != "facts") {
							other = append(other, fmt.Sprintf("%s: %s sets %s", base, fn.Name.Name, sel.Sel.Name))
						}
					}
				}
				return true
			})
		}
	}
	return found, other
}

func TestDefiniteHolds_EverySiteIsReviewed(t *testing.T) {
	found, other := findDefiniteHolds(t, ".")
	assert.Equal(t, definiteHolds, found, "a hold became definite, or no longer is: review its evidence, then update definiteHolds "+
		"and the table in docs/operation-grants-manager.md")
	assert.Empty(t, other)
}
