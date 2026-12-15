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
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDevCrashPoints_ListEveryCrashPoint: every operationCrashPoint constant
// declared in this package is a point --dev-crash-at accepts, so a new crash
// point cannot be left out of devCrashPoints. It reads the constants from
// the package's source, not from a hand-kept list.
func TestDevCrashPoints_ListEveryCrashPoint(t *testing.T) {
	declared := declaredCrashPoints(t)
	require.NotEmpty(t, declared)
	for _, p := range declared {
		assert.True(t, slices.Contains(devCrashPoints, p), "crash point %q is missing from devCrashPoints", p)
	}
	assert.Len(t, devCrashPoints, len(declared), "devCrashPoints lists a point twice or a point that is not declared")
	assert.Contains(t, DevCrashPointNames(), string(crashAfterClaimsAcquired))
	assert.Contains(t, DevCrashPointNames(), string(crashAfterClaimsInUse))
}

// declaredCrashPoints returns the values of the operationCrashPoint
// constants declared in this package's non-test source.
func declaredCrashPoints(t *testing.T) []operationCrashPoint {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var points []operationCrashPoint
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f) //nolint:gosec // a source file of this package, globbed in its own directory
		require.NoError(t, err)
		file, err := parser.ParseFile(fset, f, src, 0)
		require.NoError(t, err, f)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				typ, ok := vs.Type.(*ast.Ident)
				if !ok || typ.Name != "operationCrashPoint" {
					continue
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					require.True(t, ok && lit.Kind == token.STRING, "crash point %v is not a string literal", v)
					s, err := strconv.Unquote(lit.Value)
					require.NoError(t, err)
					points = append(points, operationCrashPoint(s))
				}
			}
		}
	}
	return points
}
