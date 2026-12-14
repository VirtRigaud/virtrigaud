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

package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nftScript is a stand-in nft: it prints its arguments and its input.
const nftScript = "#!/bin/sh\necho \"$0 $*\"\ncat\n"

// nftFixture makes root/bin/nft (the stand-in) below a private root owned
// by the test's uid, and returns the realNft that checks it as root's.
func nftFixture(t *testing.T) (realNft, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(bin, "nft")
	if err := os.WriteFile(p, []byte(nftScript), 0o755); err != nil { // #nosec G306 -- an executable test stand-in
		t.Fatal(err)
	}
	return realNft{path: p, owner: uint32(os.Getuid()), chainRoot: root}, root // #nosec G115 -- a uid
}

// TestNftBinaryRunsTheCheckedFile: the stand-in runs through its verified
// descriptor, with the arguments and input given.
func TestNftBinaryRunsTheCheckedFile(t *testing.T) {
	n, _ := nftFixture(t)
	out, err := n.exec("flush-me\n", "-c", "-f", "-")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); !strings.HasPrefix(got, nftExecPath+" -c -f -\n") || !strings.HasSuffix(got, "flush-me\n") {
		t.Fatalf("the stand-in printed %q", got)
	}
}

// TestNftBinaryRefusals: every way the binary or a directory above it can be
// swapped by somebody other than its owner is refused before it runs (the
// former path check followed a symbolic link and checked no directory).
func TestNftBinaryRefusals(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, n *realNft, root string){
		"symbolic link to a good binary": func(t *testing.T, n *realNft, root string) {
			link := filepath.Join(root, "bin", "nft-link")
			if err := os.Symlink(n.path, link); err != nil {
				t.Fatal(err)
			}
			n.path = link
		},
		"symbolic link directory on the way": func(t *testing.T, n *realNft, root string) {
			if err := os.Symlink(filepath.Join(root, "bin"), filepath.Join(root, "sbin")); err != nil {
				t.Fatal(err)
			}
			n.path = filepath.Join(root, "sbin", "nft")
		},
		"group-writable directory above": func(t *testing.T, n *realNft, root string) {
			if err := os.Chmod(filepath.Join(root, "bin"), 0o775); err != nil {
				t.Fatal(err)
			}
		},
		"world-writable root": func(t *testing.T, n *realNft, root string) {
			if err := os.Chmod(root, 0o757); err != nil {
				t.Fatal(err)
			}
		},
		"group-writable binary": func(t *testing.T, n *realNft, root string) {
			if err := os.Chmod(n.path, 0o775); err != nil {
				t.Fatal(err)
			}
		},
		"set-uid binary": func(t *testing.T, n *realNft, root string) {
			if err := os.Chmod(n.path, os.ModeSetuid|0o755); err != nil {
				t.Fatal(err)
			}
		},
		"another owner": func(t *testing.T, n *realNft, root string) { n.owner++ },
		"a directory":   func(t *testing.T, n *realNft, root string) { n.path = filepath.Join(root, "bin") },
		"not clean":     func(t *testing.T, n *realNft, root string) { n.path = filepath.Join(root, "bin") + "/../bin/nft" },
		"outside root":  func(t *testing.T, n *realNft, root string) { n.path = "/usr/sbin/nft" },
	} {
		t.Run(name, func(t *testing.T) {
			n, root := nftFixture(t)
			mutate(t, &n, root)
			if _, err := n.exec("", "-j", "list", "ruleset"); !errors.Is(err, errNftUnverified) {
				t.Fatalf("ran: %v", err)
			}
		})
	}
}
