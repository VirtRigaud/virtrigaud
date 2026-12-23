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

// Command third-party-notices generates and checks the third-party
// attribution shipped with VirtRigaud's release artefacts.
//
//	generate       write THIRD_PARTY_NOTICES, third-party-components.json and
//	               LICENSE for each component (and optionally their union)
//	classify       compare go-licenses' classification with the review record,
//	               or rewrite the record from it (-update)
//	check-binary   check that every module in a Go binary is attributed
//	crates         list what to download for a Cargo.lock, or write the
//	               crate list of its packages from the downloaded archives
//
// The dev aggregate (generate -aggregate dev) covers the development
// builds and adds the non-Go components of host-components.json.
//
// It uses only the go command and the module cache: run `go mod download`
// first when the cache is empty. See docs/licensing.md.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// defaultReview is the review record, relative to the main module.
const defaultReview = "hack/third-party-notices/licenses.json"

// errProblems reports that problems were printed.
var errProblems = errors.New("third-party attribution problems found")

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "third-party-notices:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `usage:
  third-party-notices generate -o DIR [-component a,b] [-platform os/arch[+cgo],...] [-aggregate NAME] [-review FILE] [-host FILE]
  third-party-notices generate -o DIR -component NAME -binary PATH
  third-party-notices classify -go-licenses PATH [-update] [-review FILE]
  third-party-notices check-binary -inventory FILE BINARY...
  third-party-notices crates -lock Cargo.lock -list
  third-party-notices crates -lock Cargo.lock -lock-url URL -dir DIR -o FILE -texts DIR`)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		usage(stderr)
		return errors.New("no command")
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", ".", "main module directory")
	review := fs.String("review", defaultReview, "licence review record, relative to -C")
	switch cmd {
	case "generate":
		out := fs.String("o", "", "output directory")
		comps := fs.String("component", "", "comma-separated components (default: all)")
		plats := fs.String("platform", "", "comma-separated platforms, replacing the release platforms")
		agg := fs.String("aggregate", "", "also write the union of the components under this name")
		bin := fs.String("binary", "", "a built binary of the one selected component: take the platform from it, then check it against the result")
		self := fs.String("self", "github.com/projectbeskar/virtrigaud", "the project's module path")
		host := fs.String("host", defaultHostRecord, "record of the non-Go components of the dev aggregate, relative to -C")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *out == "" {
			return errors.New("generate: -o is required")
		}
		if *bin == "" {
			return generate(ctx, Runner{Dir: *dir}, reviewFile(*dir, *review), reviewFile(*dir, *host), *out, split(*comps), split(*plats), *agg, stderr)
		}
		if len(split(*comps)) != 1 || *plats != "" || *agg != "" {
			return errors.New("generate: -binary needs exactly one -component and no -platform or -aggregate")
		}
		p, err := platformOf(*bin)
		if err != nil {
			return err
		}
		if err := generate(ctx, Runner{Dir: *dir}, reviewFile(*dir, *review), "", *out, split(*comps), []string{p.String()}, "", stderr); err != nil {
			return err
		}
		inv, err := readInventory(filepath.Join(*out, split(*comps)[0], InventoryFile))
		if err != nil {
			return err
		}
		problems, err := checkBinary(*bin, inv, *self)
		if err != nil {
			return err
		}
		if err := report(problems, stderr); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "Attribution for %s (%s) written to %s and checked against %s.\n", inv.Component, p, *out, *bin)
		return nil
	case "classify":
		gl := fs.String("go-licenses", "", "path to the go-licenses binary")
		update := fs.Bool("update", false, "rewrite the review record from the classifier")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *gl == "" {
			return errors.New("classify: -go-licenses is required")
		}
		return classify(ctx, Runner{Dir: *dir}, reviewFile(*dir, *review), *gl, *update, stdout, stderr)
	case "crates":
		lock := fs.String("lock", "", "the Cargo.lock to attribute")
		list := fs.Bool("list", false, "print what to download (crates.io URL, pinned SHA-256, archive name; git packages) and exit")
		lockURL := fs.String("lock-url", "", "where the Cargo.lock was downloaded from (recorded)")
		crateDir := fs.String("dir", "", "directory of the downloaded .crate archives and git package files")
		out := fs.String("o", "", "crate list to write")
		texts := fs.String("texts", "", "directory of the licence texts, stored by SHA-256")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *lock == "" {
			return errors.New("crates: -lock is required")
		}
		lockBytes, err := os.ReadFile(*lock) // #nosec G304 G703 -- the Cargo.lock named on the command line of this build tool
		if err != nil {
			return err
		}
		pkgs, err := parseCargoLock(bytes.NewReader(lockBytes))
		if err != nil {
			return err
		}
		if *list {
			return crateFetchList(pkgs, stdout)
		}
		if *lockURL == "" || *crateDir == "" || *out == "" || *texts == "" {
			return errors.New("crates: -lock-url, -dir, -o and -texts are required")
		}
		sum := sha256.Sum256(lockBytes)
		cl, err := buildCrateList(pkgs, *crateDir, LockRef{URL: *lockURL, SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			return err
		}
		if err := writeCrateList(cl, *out, *texts); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "wrote %s (%d crates, %d workspace members); review the diff before committing\n", *out, len(cl.Crates), len(cl.Workspace))
		return nil
	case "check-binary":
		invPath := fs.String("inventory", "", "third-party-components.json to check against")
		self := fs.String("self", "github.com/projectbeskar/virtrigaud", "the project's module path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *invPath == "" || fs.NArg() == 0 {
			return errors.New("check-binary: -inventory and at least one binary are required")
		}
		inv, err := readInventory(*invPath)
		if err != nil {
			return err
		}
		var problems []string
		for _, bin := range fs.Args() {
			p, err := checkBinary(bin, inv, *self)
			if err != nil {
				return err
			}
			problems = append(problems, p...)
			if len(p) == 0 {
				_, _ = fmt.Fprintf(stdout, "ok   %s: every module is attributed in %s\n", bin, inv.Component)
			}
		}
		return report(problems, stderr)
	default:
		usage(stderr)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// generate writes the attribution of the selected components. The dev
// aggregate also carries the non-Go components of hostPath.
func generate(ctx context.Context, r Runner, reviewPath, hostPath, out string, comps, plats []string, aggregate string, stderr io.Writer) error {
	rev, err := loadReview(reviewPath)
	if err != nil {
		return err
	}
	selected, err := selectComponents(allComponents(), defaultComponents(aggregate), comps, plats)
	if err != nil {
		return err
	}
	var host *HostRecord
	if aggregate == AggregateDev {
		for _, c := range selected {
			if len(c.Tags) == 0 {
				return fmt.Errorf("generate: the %s aggregate covers development components only; %s is a release component", AggregateDev, c.Name)
			}
		}
		if host, err = loadHostRecord(hostPath); err != nil {
			return err
		}
	}
	std, err := r.stdlib(ctx)
	if err != nil {
		return err
	}
	projectLicense, err := os.ReadFile(filepath.Join(r.Dir, ProjectFile))
	if err != nil {
		return fmt.Errorf("project licence: %w", err)
	}
	var problems []string
	var invs []*Inventory
	for _, c := range selected {
		mods, err := r.collect(ctx, c)
		if err != nil {
			return err
		}
		problems = append(problems, rev.apply(mods)...)
		invs = append(invs, newInventory(c, std, mods))
	}
	if err := report(dedupe(problems), stderr); err != nil {
		return err
	}
	for _, inv := range invs {
		if err := inv.write(filepath.Join(out, inv.Component), projectLicense); err != nil {
			return err
		}
	}
	if aggregate != "" {
		agg := mergeInventories(aggregate, invs)
		if host != nil {
			host.attach(agg)
		}
		if err := agg.write(filepath.Join(out, aggregate), projectLicense); err != nil {
			return err
		}
	}
	return nil
}

// classify runs go-licenses over every component (release and
// development) and platform and compares
// the result with the review record, or rewrites the record.
func classify(ctx context.Context, r Runner, reviewPath, goLicenses string, update bool, stdout, stderr io.Writer) error {
	rev, err := loadReview(reviewPath)
	if err != nil {
		return err
	}
	self, err := r.mainModulePath(ctx)
	if err != nil {
		return err
	}
	var all []*Module
	var csv bytes.Buffer
	for _, c := range allComponents() {
		mods, err := r.collect(ctx, c)
		if err != nil {
			return err
		}
		all = append(all, mods...)
		goflags := "GOFLAGS=-mod=readonly"
		if len(c.Tags) > 0 {
			goflags += " -tags=" + strings.Join(c.Tags, ",")
		}
		for _, p := range c.Platforms {
			cmd := exec.CommandContext(ctx, goLicenses, append(append([]string{"report"}, c.Packages...), "--ignore", self)...) // #nosec G204 G702 -- goLicenses is the path of the go-licenses tool given to this build tool; arguments are the release package list, passed as argv without a shell
			cmd.Dir = r.Dir
			cmd.Env = append(os.Environ(), "GOOS="+p.GOOS, "GOARCH="+p.GOARCH, "CGO_ENABLED="+p.CGO, goflags)
			var errBuf bytes.Buffer
			cmd.Stdout, cmd.Stderr = &csv, &errBuf
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("go-licenses report for %s on %s: %w: %s", c.Name, p, err, lastLines(errBuf.String(), 5))
			}
		}
	}
	classified, err := classifierReport(&csv, all)
	if err != nil {
		return err
	}
	if update {
		rev.update(classified, all)
		b, err := rev.marshal()
		if err != nil {
			return err
		}
		if err := os.WriteFile(reviewPath, b, 0o644); err != nil { // #nosec G306 G703 -- licenses.json is a committed, public source file at a path the maintainer names; the umask still applies
			return err
		}
		_, _ = fmt.Fprintf(stdout, "wrote %s (%d modules); review the diff before committing\n", reviewPath, len(rev.Modules))
		return nil
	}
	problems := rev.compare(classified, all)
	for path := range rev.Modules {
		found := false
		for _, m := range all {
			if m.Path == path {
				found = true
				break
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%s: in the review record but in no release or development artefact; run make update-notices-review", path))
		}
	}
	if err := report(dedupe(problems), stderr); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Licence classification matches the review record for %d modules.\n", len(rev.Modules))
	return nil
}

// reviewFile resolves the review record path against the module directory
// unless it is absolute.
func reviewFile(dir, review string) string {
	if filepath.IsAbs(review) {
		return review
	}
	return filepath.Join(dir, review)
}

func report(problems []string, w io.Writer) error {
	if len(problems) == 0 {
		return nil
	}
	for _, p := range problems {
		_, _ = fmt.Fprintln(w, "  -", p)
	}
	return fmt.Errorf("%w (%d); see docs/licensing.md", errProblems, len(problems))
}

func dedupe(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func split(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
