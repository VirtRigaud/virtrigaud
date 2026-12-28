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

// Command hostbundletool packs and checks the host bundle of the per-host
// agent (development builds only; hack/build-host-bundle.sh and
// hack/verify-host-bundle.sh run it from the root of a source tree):
//
//	hostbundletool pins
//	    print the pinned upstream files, "<name> <sha256> <url>" per line
//	hostbundletool gcc -gcc S
//	    check that a bundle can record the compiler's version line
//	hostbundletool layout -form F [-image]
//	    print the exact entries of a bundle, or of its system extension image,
//	    "<type> <mode> <path>" per line
//	hostbundletool pack -form F -version V -commit C -epoch N -go G -gcc S
//	    -notices DIR -agent A -helper H -launcher L
//	    [-hypervisor B -firmware W] -o TARBALL
//	    write the bundle; one that would not pass verify is not written
//	hostbundletool list FILE
//	    check the entries of a tarball or image only (paths, types, modes,
//	    owners)
//	hostbundletool verify -commit C -epoch N -notices DIR [-extract DIR]
//	    [-stage DIR] [-allow-list FILE] FILE
//	    check the entries of a tarball or image, then every file against the
//	    source tree; with -extract, then write the Go programs into DIR; with
//	    -stage, then write the tree of its system extension image into DIR,
//	    which must not exist (hack/host-sysext.sh makes the image of it); with
//	    -allow-list, then write the manager's component allow-list into FILE
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostbundle"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "hostbundletool:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("a command is required: pins, gcc, layout, pack, list or verify")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	repo := fs.String("repo", ".", "the root of the source tree")
	commit := fs.String("commit", "", "the source tree's commit")
	notices := fs.String("notices", "", "directory of the generated development attribution")
	form := fs.String("form", "", "with-upstream or without-upstream")
	extract := fs.String("extract", "", "write the verified Go programs into this directory")
	image := fs.Bool("image", false, "the entries of the system extension image")
	stage := fs.String("stage", "", "write the tree of the verified bundle's system extension image into this directory (must not exist)")
	allowList := fs.String("allow-list", "", "write the allow-list of the verified bundle into this file (must not exist)")
	output := fs.String("o", "", "the tarball to write (must not exist)")
	var info hostbundle.Info
	fs.StringVar(&info.Version, "version", "", "the prerelease version")
	fs.Int64Var(&info.Epoch, "epoch", 0, "the commit's time, in seconds since the epoch")
	fs.StringVar(&info.GoVersion, "go", "", "the Go toolchain")
	fs.StringVar(&info.GCC, "gcc", "", "the C compiler")
	var progs hostbundle.Programs
	fs.StringVar(&progs.Agent, "agent", "", "vrtg-agent")
	fs.StringVar(&progs.Helper, "helper", "", "vrtg-helper")
	fs.StringVar(&progs.Launcher, "launcher", "", "vrtg-launcher")
	fs.StringVar(&progs.Hypervisor, "hypervisor", "", "the upstream cloud-hypervisor")
	fs.StringVar(&progs.Firmware, "firmware", "", "the upstream firmware")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	source := func() (hostbundle.Source, error) {
		if *notices == "" || *commit == "" {
			return hostbundle.Source{}, errors.New("-notices and -commit are required")
		}
		pins, err := hostbundle.LoadPins(*repo)
		if err != nil {
			return hostbundle.Source{}, err
		}
		goVersion, err := hostbundle.LoadGoVersion(*repo)
		return hostbundle.Source{Repo: *repo, Commit: *commit, Epoch: info.Epoch, GoVersion: goVersion, Notices: *notices, Pins: pins}, err
	}
	switch args[0] {
	case "pins":
		p, err := hostbundle.LoadPins(*repo)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "cloud-hypervisor %s %s\nfirmware %s %s\n",
			p.Hypervisor.SHA256, p.Hypervisor.URL, p.Firmware.SHA256, p.Firmware.URL)
		return err
	case "gcc":
		return hostbundle.CheckGCC(info.GCC)
	case "layout":
		f, err := hostbundle.ParseForm(*form)
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, hostbundle.List(f, *image))
		return err
	case "pack":
		src, err := source()
		if err != nil {
			return err
		}
		if info.Form, err = hostbundle.ParseForm(*form); err != nil {
			return err
		}
		info.Commit = *commit
		tgz, err := hostbundle.Pack(src, progs, info)
		if err != nil {
			return err
		}
		return write(*output, tgz)
	case "list":
		tgz, err := read(fs.Args())
		if err != nil {
			return err
		}
		f, image, err := hostbundle.CheckListing(tgz)
		if err != nil {
			return err
		}
		what := "bundle"
		if image {
			what = "system extension image"
		}
		_, err = fmt.Fprintf(out, "the entries are exactly those of a %s %s\n", f, what)
		return err
	case "verify":
		src, err := source()
		if err != nil {
			return err
		}
		tgz, err := read(fs.Args())
		if err != nil {
			return err
		}
		b, err := hostbundle.Verify(tgz, src)
		if err != nil {
			return err
		}
		if *extract != "" {
			if err := b.Extract(*extract); err != nil {
				return err
			}
		}
		if *stage != "" {
			if err := b.Stage(*stage, src.Pins); err != nil {
				return err
			}
		}
		if *allowList != "" {
			list, err := b.AllowList()
			if err != nil {
				return err
			}
			if err := write(*allowList, list); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(out, "%s bundle of %s, commit %s, built with %s\nnot verified, the builder's word: C compiler %q\n",
			b.Info.Form, b.Info.Version, b.Info.Commit, b.Info.GoVersion, b.Info.GCC)
		return err
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// read reads the one tarball or image named, up to one byte over the size the package
// accepts. It must be a regular file.
func read(names []string) ([]byte, error) {
	if len(names) != 1 {
		return nil, errors.New("exactly one tarball or image is required")
	}
	f, err := os.Open(names[0]) // #nosec G304 G703 -- the file the caller names; its content is what is checked
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", names[0])
	}
	return io.ReadAll(io.LimitReader(f, hostbundle.MaxTarballBytes+1))
}

// write creates name with data; it never replaces a file.
func write(name string, data []byte) error {
	if name == "" {
		return errors.New("-o is required")
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302 G304 G703 -- a build output the caller names, readable like any other
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	return errors.Join(werr, f.Close())
}
