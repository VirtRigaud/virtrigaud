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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The record of the non-Go components of the development artefacts,
// relative to the main module.
const (
	// defaultHostRecord is the reviewed list of non-Go components.
	defaultHostRecord = "hack/third-party-notices/host-components.json"
	// hostTextsDir holds the licence texts of the components, by SHA-256.
	hostTextsDir = "texts/host"
	// hostRecordVer is the format version of host-components.json.
	hostRecordVer = 1
)

// HostRecord is the maintainers' record of the non-Go components the
// development artefacts contain (host-components.json): what each one is,
// where it comes from, its licences and the licence files that go with it.
type HostRecord struct {
	// Schema is the format version of this file.
	Schema int `json:"schema"`
	// Accepted are the licence identifiers reviewed for the non-Go
	// components and for the Rust packages of their crate lists. A crate's
	// declared licence expression must be satisfiable with them.
	Accepted []string `json:"accepted"`
	// Conditions records, per accepted identifier, what distributing it
	// needs beyond reproducing the texts; rendered with the notices.
	Conditions map[string]string `json:"conditions"`
	// Components are the non-Go components, in the order rendered.
	Components []*HostComponent `json:"components"`
	// Excluded are programs deliberately not distributed, with the reason.
	Excluded []Exclusion `json:"excluded"`
	// LicenseStatements names, by name@version, the crates whose only
	// legal file is a notice (AUTHORS, COPYRIGHT) that carries their
	// licence statement and texts, with the reason it is accepted as such.
	LicenseStatements map[string]string `json:"licenseStatements,omitempty"`
}

// HostComponent is one non-Go component of a development artefact.
type HostComponent struct {
	// Name identifies the component.
	Name string `json:"name"`
	// Version is the upstream version or build.
	Version string `json:"version"`
	// Artefacts says where the component is, for example "host bundle
	// /usr/lib/virtrigaud/vrtg-launcher (statically linked)".
	Artefacts []string `json:"artefacts"`
	// Licenses are the reviewed licence identifiers of what is distributed.
	Licenses []string `json:"licenses"`
	// Upstream is the file the artefact contains or is built from.
	Upstream string `json:"upstream"`
	// SHA256 is the pinned digest of Upstream; empty when the build host
	// supplies the component (see Note).
	SHA256 string `json:"sha256,omitempty"`
	// Pin names the repository file that pins Upstream.
	Pin string `json:"pin,omitempty"`
	// SourceCode is where the corresponding source is published.
	SourceCode string `json:"sourceCode"`
	// Note says what the component contributes, what the attribution
	// covers and what it does not.
	Note string `json:"note"`
	// Files are the licence and notice files, with the URL each was taken
	// from; their texts are stored by SHA-256 under texts/host/.
	Files []LegalFile `json:"files"`
	// CratesFile names a crate list (cloud-hypervisor-crates.json) of the
	// Rust packages compiled into the component; only in the record.
	CratesFile string `json:"cratesFile,omitempty"`
	// Crates is the crate list, in a generated inventory only.
	Crates *CrateList `json:"crates,omitempty"`
}

// Exclusion is a program that no development artefact contains.
type Exclusion struct {
	// Name is the program.
	Name string `json:"name"`
	// Reason says why it is not distributed and what replaces it.
	Reason string `json:"reason"`
}

// loadHostRecord reads the record, the crate lists it names and every
// licence text, and checks them: each text must have its recorded digest,
// each component and crate a licence file and licences that are accepted.
func loadHostRecord(path string) (*HostRecord, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the record named on the command line of this build tool
	if err != nil {
		return nil, fmt.Errorf("read host component record: %w", err)
	}
	var rec HostRecord
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return nil, fmt.Errorf("parse host component record %s: %w", path, err)
	}
	if rec.Schema != hostRecordVer {
		return nil, fmt.Errorf("%s: schema %d, want %d", path, rec.Schema, hostRecordVer)
	}
	dir := filepath.Dir(path)
	var problems []string
	used := map[string]bool{}
	for _, c := range rec.Components {
		if c.Crates != nil {
			return nil, fmt.Errorf("%s: component %s: crates is generated; name the list in cratesFile", path, c.Name)
		}
		problems = append(problems, rec.checkComponent(c)...)
		for i := range c.Files {
			if err := loadText(filepath.Join(dir, hostTextsDir), &c.Files[i]); err != nil {
				return nil, fmt.Errorf("component %s: %w", c.Name, err)
			}
		}
		if c.CratesFile == "" {
			continue
		}
		cl, err := loadCrateList(filepath.Join(dir, c.CratesFile))
		if err != nil {
			return nil, fmt.Errorf("component %s: %w", c.Name, err)
		}
		problems = append(problems, rec.checkCrates(cl, used)...)
		c.Crates = cl
	}
	for k := range rec.LicenseStatements {
		if !used[k] {
			problems = append(problems, fmt.Sprintf("licenseStatements: %s is in no crate list", k))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("%s: %s", path, strings.Join(dedupe(problems), "; "))
	}
	return &rec, nil
}

// checkComponent returns the problems of one component's record.
func (rec *HostRecord) checkComponent(c *HostComponent) []string {
	var problems []string
	if c.Name == "" || c.Version == "" || c.Upstream == "" || c.SourceCode == "" || len(c.Artefacts) == 0 {
		problems = append(problems, fmt.Sprintf("component %q: name, version, artefacts, upstream and sourceCode are required", c.Name))
	}
	if len(c.Licenses) == 0 {
		problems = append(problems, fmt.Sprintf("component %s: no licence recorded", c.Name))
	}
	for _, l := range c.Licenses {
		if !contains(rec.Accepted, l) {
			problems = append(problems, fmt.Sprintf("component %s: licence %q is not accepted", c.Name, l))
		}
	}
	hasLicense := false
	for _, f := range c.Files {
		if f.Kind == KindLicense {
			hasLicense = true
		}
		if f.URL == "" {
			problems = append(problems, fmt.Sprintf("component %s: %s has no source URL", c.Name, f.Path))
		}
	}
	if !hasLicense {
		problems = append(problems, fmt.Sprintf("component %s: no licence file", c.Name))
	}
	for _, e := range rec.Excluded {
		if strings.EqualFold(e.Name, c.Name) {
			problems = append(problems, fmt.Sprintf("component %s is also listed as excluded", c.Name))
		}
	}
	return problems
}

// checkCrates returns one problem per crate without a licence file, whose
// declared licence cannot be satisfied with the accepted list, or that
// declares "A AND B" without a text for each operand. AUTHORS and
// COPYRIGHT files are notices: they stand for the licence file only for a
// crate named in LicenseStatements. used collects the names it used.
func (rec *HostRecord) checkCrates(cl *CrateList, used map[string]bool) []string {
	var problems []string
	for _, c := range cl.Crates {
		e, err := parseLicense(c.License)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("crate %s: %v", c.key(), err))
		case !e.satisfied(rec.Accepted):
			problems = append(problems, fmt.Sprintf("crate %s: licence %q is not accepted; it needs a maintainer review (docs/licensing.md)", c.key(), c.License))
		default:
			problems = append(problems, andTextProblems(c, e, rec.Accepted)...)
		}
		hasLicense := false
		for _, f := range c.Files {
			if f.Kind == KindLicense {
				hasLicense = true
			}
		}
		if _, ok := rec.LicenseStatements[c.key()]; ok {
			used[c.key()] = true
			if hasLicense {
				problems = append(problems, fmt.Sprintf("crate %s ships a licence file; remove it from licenseStatements", c.key()))
			}
			hasLicense = len(c.Files) > 0
		}
		if !hasLicense {
			problems = append(problems, fmt.Sprintf("crate %s: no licence file", c.key()))
		}
	}
	return problems
}

// loadCrateList reads a crate list and the texts of its files from the
// texts directory named after it (texts/<list without .json>/).
func loadCrateList(path string) (*CrateList, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a crate list next to the host component record
	if err != nil {
		return nil, err
	}
	var cl CrateList
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cl); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cl.Schema != crateListVer {
		return nil, fmt.Errorf("%s: schema %d, want %d", path, cl.Schema, crateListVer)
	}
	texts := filepath.Join(filepath.Dir(path), "texts", strings.TrimSuffix(filepath.Base(path), ".json"))
	for _, c := range cl.Crates {
		for i := range c.Files {
			if err := loadText(texts, &c.Files[i]); err != nil {
				return nil, fmt.Errorf("crate %s: %w", c.key(), err)
			}
		}
	}
	return &cl, nil
}

// loadText reads a legal file's text from dir/<sha256> and checks it.
func loadText(dir string, f *LegalFile) error {
	if !sha256Hex.MatchString(f.SHA256) {
		return fmt.Errorf("%s: %q is not a SHA-256", f.Path, f.SHA256)
	}
	if f.Kind != KindLicense && f.Kind != KindNotice && f.Kind != KindPatents {
		return fmt.Errorf("%s: unknown kind %q", f.Path, f.Kind)
	}
	b, err := os.ReadFile(filepath.Join(dir, f.SHA256)) // #nosec G304 -- a content-addressed licence text in the repository
	if err != nil {
		return fmt.Errorf("%s: text: %w", f.Path, err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != f.SHA256 {
		return fmt.Errorf("%s: text %s has SHA-256 %s", f.Path, filepath.Join(dir, f.SHA256), got)
	}
	f.content = b
	return nil
}

// licenseSatisfied reports whether an SPDX licence expression can be met
// with the accepted identifiers: every operand of AND, and one of OR. An
// identifier WITH an exception is one operand ("Apache-2.0 WITH
// LLVM-exception"). The legacy "/" separator means OR.
func licenseSatisfied(expr string, accepted []string) (bool, error) {
	e, err := parseLicense(expr)
	if err != nil {
		return false, err
	}
	return e.satisfied(accepted), nil
}

// licenseExpr is a parsed SPDX licence expression: an identifier (op
// empty), or the AND or OR of its kids.
type licenseExpr struct {
	op   string
	id   string
	kids []*licenseExpr
}

// parseLicense parses an SPDX licence expression.
func parseLicense(expr string) (*licenseExpr, error) {
	toks := tokenizeLicense(expr)
	if len(toks) == 0 {
		return nil, fmt.Errorf("no licence declared")
	}
	p := &licenseParser{toks: toks}
	e, err := p.or()
	if err != nil {
		return nil, fmt.Errorf("licence %q: %w", expr, err)
	}
	if p.pos != len(p.toks) {
		return nil, fmt.Errorf("licence %q: unexpected %q", expr, p.toks[p.pos])
	}
	return e, nil
}

func (e *licenseExpr) satisfied(accepted []string) bool {
	switch e.op {
	case "AND":
		for _, k := range e.kids {
			if !k.satisfied(accepted) {
				return false
			}
		}
		return true
	case "OR":
		for _, k := range e.kids {
			if k.satisfied(accepted) {
				return true
			}
		}
		return false
	}
	return contains(accepted, e.id)
}

// acceptedIDs returns the accepted identifiers in the expression.
func (e *licenseExpr) acceptedIDs(accepted []string) []string {
	if e.op == "" {
		if contains(accepted, e.id) {
			return []string{e.id}
		}
		return nil
	}
	var out []string
	for _, k := range e.kids {
		out = append(out, k.acceptedIDs(accepted)...)
	}
	return out
}

func (e *licenseExpr) String() string {
	if e.op == "" {
		return e.id
	}
	parts := make([]string, 0, len(e.kids))
	for _, k := range e.kids {
		parts = append(parts, k.String())
	}
	return "(" + strings.Join(parts, " "+e.op+" ") + ")"
}

func tokenizeLicense(expr string) []string {
	expr = strings.NewReplacer("(", " ( ", ")", " ) ", "/", " OR ").Replace(expr)
	return strings.Fields(expr)
}

type licenseParser struct {
	toks []string
	pos  int
}

func (p *licenseParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *licenseParser) or() (*licenseExpr, error) {
	return p.list("OR", p.and)
}

func (p *licenseParser) and() (*licenseExpr, error) {
	return p.list("AND", p.operand)
}

// list parses next (op next)* and returns the single operand alone.
func (p *licenseParser) list(op string, next func() (*licenseExpr, error)) (*licenseExpr, error) {
	first, err := next()
	if err != nil {
		return nil, err
	}
	kids := []*licenseExpr{first}
	for p.peek() == op {
		p.pos++
		k, err := next()
		if err != nil {
			return nil, err
		}
		kids = append(kids, k)
	}
	if len(kids) == 1 {
		return first, nil
	}
	return &licenseExpr{op: op, kids: kids}, nil
}

func (p *licenseParser) operand() (*licenseExpr, error) {
	switch t := p.peek(); t {
	case "":
		return nil, fmt.Errorf("expression ends early")
	case "(":
		p.pos++
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.peek() != ")" {
			return nil, fmt.Errorf("missing )")
		}
		p.pos++
		return e, nil
	case ")", "AND", "OR", "WITH":
		return nil, fmt.Errorf("unexpected %q", t)
	default:
		p.pos++
		id := t
		if p.peek() == "WITH" {
			p.pos++
			exc := p.peek()
			if exc == "" || exc == "(" || exc == ")" {
				return nil, fmt.Errorf("WITH needs an exception")
			}
			p.pos++
			id = t + " WITH " + exc
		}
		return &licenseExpr{id: id}, nil
	}
}

// licenseMarkers are phrases that identify a licence text, matched
// case-insensitively with whitespace collapsed. They are used only to
// check that a package declaring "A AND B" ships a text for each operand.
var licenseMarkers = map[string][]string{
	"Apache-2.0":   {"apache license", "version 2.0"},
	"BSD-2-Clause": {"redistribution and use in source and binary forms"},
	"BSD-3-Clause": {"redistribution and use in source and binary forms"},
	"ISC":          {"permission to use, copy, modify, and"},
	"MIT":          {"permission is hereby granted, free of charge"},
	"MPL-2.0":      {"mozilla public license version 2.0"},
	"Unicode-3.0":  {"unicode license v3"},
	"Zlib":         {"this notice may not be removed or altered from any source distribution"},
}

// textMatches reports whether a licence text carries the markers of id
// (an identifier WITH an exception matches by its licence).
func textMatches(id string, content []byte) (bool, error) {
	base, _, _ := strings.Cut(id, " WITH ")
	markers, ok := licenseMarkers[base]
	if !ok {
		return false, fmt.Errorf("no text marker is known for %s", base)
	}
	text := strings.ToLower(strings.Join(strings.Fields(string(content)), " "))
	for _, m := range markers {
		if !strings.Contains(text, m) {
			return false, nil
		}
	}
	return true, nil
}

// andTextProblems returns a problem for each AND operand of a crate's
// licence for which no licence file of the crate carries the text of an
// accepted identifier of that operand.
func andTextProblems(c *Crate, e *licenseExpr, accepted []string) []string {
	if e.op != "AND" {
		return nil
	}
	var problems []string
	for _, k := range e.kids {
		found := false
		var errs []string
		for _, id := range k.acceptedIDs(accepted) {
			for _, f := range c.Files {
				if f.Kind != KindLicense {
					continue
				}
				ok, err := textMatches(id, f.content)
				if err != nil {
					errs = append(errs, err.Error())
					continue
				}
				found = found || ok
			}
		}
		if !found {
			msg := fmt.Sprintf("crate %s: licence %q needs a text for each AND operand; none of its licence files is a %s text", c.key(), c.License, k)
			if len(errs) > 0 {
				msg += " (" + strings.Join(dedupe(errs), "; ") + ")"
			}
			problems = append(problems, msg)
		}
	}
	return problems
}

// licenseOperands returns the identifiers of an SPDX expression, an
// identifier WITH an exception as one operand.
func licenseOperands(expr string) []string {
	var out []string
	toks := tokenizeLicense(expr)
	for i := 0; i < len(toks); i++ {
		switch t := toks[i]; t {
		case "(", ")", "AND", "OR", "WITH":
		default:
			if i+2 < len(toks) && toks[i+1] == "WITH" {
				t = t + " WITH " + toks[i+2]
				i += 2
			}
			out = append(out, t)
		}
	}
	return out
}

// attach adds the record's components, exclusions and the conditions of
// the licences they use to an inventory.
func (rec *HostRecord) attach(inv *Inventory) {
	inv.Components = rec.Components
	inv.Excluded = rec.Excluded
	used := map[string]bool{}
	for _, c := range rec.Components {
		for _, l := range c.Licenses {
			used[l] = true
		}
		if c.Crates == nil {
			continue
		}
		for _, cr := range c.Crates.Crates {
			for _, l := range licenseOperands(cr.License) {
				used[l] = true
			}
		}
	}
	for id, cond := range rec.Conditions {
		if used[id] {
			if inv.Conditions == nil {
				inv.Conditions = map[string]string{}
			}
			inv.Conditions[id] = cond
		}
	}
}
