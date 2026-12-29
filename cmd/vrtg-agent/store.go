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

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/setaside"
)

const storeUsage = `usage: vrtg-agent store set-aside [flags]

Development builds only. Moves a quarantined operation store, whole, out of the
way, so that the agent can start a fresh one under a new enrolment. A
quarantine is never lifted in place; this is the only way back, and only on a
host that runs no VM. Read the guide first: docs/per-host-agent-development.md,
"Recovering a quarantined host".

Run it as the agent's user, with the agent's unit stopped and the signer running
with the new host key, and with the re-key's certificate. Check the unit first
(systemctl is-active vrtg-agent): an agent that still waits for its signer holds
no lock, and this command does not see it.

  --csr, --certificate, --uri or --uris-file   as for enroll install
  --dry-run                                    make every check, change nothing
  --accept-unreadable-store                    also accept a store without a
                                               quarantine record that the disk
                                               fails to read now; changes nothing
                                               for any other store

It refuses while an agent runs on the state directory, when the store is not
quarantined, while a process lives in the VM scope or the scope cannot be read,
and unless the certificate is one that enroll install would accept, of an
enrolment this host never had, at a later start epoch. A damaged store does not
prove which enrolments it had: its marker and pki/start-epoch then must.

It deletes nothing: every entry of the state directory but host-id, pki/ and the
lock is renamed into set-aside-stores/<time>-<store> in the same directory. If
it is interrupted, or the disk is full, run it again: the agent does not start
until it has finished.
`

// storeCommand runs "vrtg-agent store ...". Exit status 0 on success (or when
// a dry run finds nothing to refuse), 1 when it is refused or fails, 2 for bad
// usage.
func storeCommand(args []string, log logr.Logger, stdout, stderr io.Writer) int {
	return storeWith(args, log, stdout, stderr, realEnrollDeps(), func() error { return setaside.ScopeEmpty(nil) })
}

// storeWith is storeCommand with its dependencies: those of enroll install,
// and the look at the VM scope.
func storeWith(args []string, log logr.Logger, stdout, stderr io.Writer, deps enrollDeps, scopeEmpty func() error) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, storeUsage)
		return 2
	}
	switch args[0] {
	case "set-aside":
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, storeUsage)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown store command %q\n%s", args[0], storeUsage)
		return 2
	}
	fs := flag.NewFlagSet("store set-aside", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := registerIssued(fs)
	dryRun := fs.Bool("dry-run", false, "make every check and report it; change nothing")
	accept := fs.Bool(strings.TrimPrefix(setaside.UnreadableFlag, "--"), false, "also set aside a store without a quarantine record, if the disk fails to read it now")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	err := c.complete(deps)
	if err == nil && fs.NArg() != 0 {
		err = fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if err != nil {
		log.Error(err, "invalid configuration")
		return 2
	}
	res, err := setStoreAside(c, *dryRun, *accept, deps, scopeEmpty)
	printSetAside(stdout, res, *dryRun, err)
	if err != nil {
		log.Error(err, "store set-aside")
		return 1
	}
	if !*dryRun && !res.AlreadyDone {
		log.Info("the operation store was set aside", "archive", res.Archive, "reason", res.Reason, "entries", len(res.Moved), "resumed", res.Resumed)
	}
	return 0
}

// setStoreAside makes the checks of enroll install on the host and on the new
// certificate, those the agent makes at start on the state directory and the
// cgroup tree, and then sets the store aside.
func setStoreAside(c *issuedFlags, dryRun, acceptUnreadable bool, deps enrollDeps, scopeEmpty func() error) (setaside.Result, error) {
	cfg, probe := c.cfg, deps.probe
	fail := func(err error) (setaside.Result, error) {
		return setaside.Result{}, fmt.Errorf("%w: %w", setaside.ErrRefused, err)
	}
	for _, f := range []string{c.csrFile, c.certFile, c.urisFile} {
		if f != "" && setaside.InStateDir(cfg.StateDir, f) {
			return fail(fmt.Errorf("%s is in the state directory and would be moved away with the store; put it elsewhere, for enroll install needs it afterwards", f))
		}
	}
	o, err := installOptions(cfg, c.csrFile, c.certFile, c.uris, deps, func() error {
		return errors.Join(
			hostcheck.CheckStateDir(probe, cfg.StateDir, probe.EUID()),
			// The scope is looked for in the host's own cgroup tree.
			hostcheck.CheckNamespaces(probe), hostcheck.CheckCgroupV2(probe))
	})
	if err != nil {
		return fail(err)
	}
	cert, err := enrol.Check(o)
	if err != nil {
		return fail(err)
	}
	if err := hostcheck.CheckHostMarker(probe, cfg.StateDir, cert.HostURI, o.UID); err != nil {
		return fail(err)
	}
	return setaside.Run(setaside.Options{StateDir: cfg.StateDir, PKIDir: cfg.PKIDir(), UID: o.UID, HostURI: cert.HostURI,
		Staged: cert.Record, ScopeEmpty: scopeEmpty, MountOf: probe.MountOf, Now: deps.now, DryRun: dryRun, AcceptUnreadable: acceptUnreadable})
}

// printSetAside tells the operator what was checked, what was moved where, and
// what to do next.
func printSetAside(w io.Writer, res setaside.Result, dryRun bool, err error) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	for _, c := range res.Checks {
		switch {
		case c.Err != nil:
			p("REFUSED  %s: %v", c.Name, c.Err)
		case c.Detail != "":
			p("ok       %s (%s)", c.Name, c.Detail)
		default:
			p("ok       %s", c.Name)
		}
	}
	for _, n := range res.Notes {
		p("note     %s", n)
	}
	switch {
	case err != nil:
		return
	case dryRun && !res.AlreadyDone:
		p("dry run: nothing was changed; these entries would move to %s: %s", res.Archive, strings.Join(res.Moved, " "))
		p("they stay: %s", strings.Join(res.Kept, " "))
		return
	case res.AlreadyDone:
		p("the operation store was set aside before, to %s; there is nothing left to do", res.Archive)
	default:
		p("the operation store was set aside, nothing was deleted")
		p("  archive: %s", res.Archive)
		p("  moved:   %s", strings.Join(res.Moved, " "))
		p("  stay:    %s", strings.Join(res.Kept, " "))
	}
	p("Keep the archive: it is the only record of what ran on this host before. It takes as much space as before.")
	p("Next:")
	if res.Installed {
		p("  1. the new certificate is installed already; start the agent: systemctl start vrtg-agent")
	} else {
		p("  1. install the new certificate, with the same flags: vrtg-agent enroll install --replace ...")
		p("     (the agent refuses to start with the old one)")
		p("  2. start the agent: systemctl start vrtg-agent")
	}
	p("  then adopt each storage pool, which discards what is on it: vrtg-agent pool adopt --name <pool> --purge")
	p("  then clear the old VMs' user ids, only once every pool's trash is empty (see the guide)")
}
