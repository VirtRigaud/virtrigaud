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

package netfilter

// A base chain's device, when nft's JSON listing leaves it out.
//
// nft 1.0.9 (the version Ubuntu 24.04 ships, package 1.0.9-1ubuntu0.2)
// prints a netdev base chain in "nft -j list table" without its "dev"
// member; nft 1.1.7 prints "dev": "<device>". Both print the device in
// the text listing ("nft -a list table netdev vrtg"):
//
//	table netdev vrtg { # handle 4
//		chain a_<device> { # handle 10
//			type filter hook ingress device "<device>" priority -500; policy drop;
//
// (several devices are printed "devices = { … }"). The read-back then
// takes the device from the text listing, never from the chain's name: the
// text listing must hold the same table (same handle) and, for each base
// chain whose JSON names no device, a chain of the same name and handle
// with exactly one device. Anything else (no text listing, a chain missing
// from it, another handle, no device or several, a line of another shape)
// leaves the device unknown, and the filter is not intact. The two
// listings are two reads: the handles tie them to the same table and the
// same chain objects (a chain deleted and made again in between has
// another handle).

import (
	"bufio"
	"bytes"
	"regexp"
	"strconv"
	"strings"
)

// The text listing's lines the read-back uses (nft -a list table netdev
// vrtg): the table's header, a chain's header (one tab), and a base chain's
// hook line (two tabs, right after its header).
var (
	textTableRE = regexp.MustCompile(`^table ` + Family + ` ` + Table + ` \{ # handle (\d+)$`)
	textChainRE = regexp.MustCompile(`^\tchain (\S+) \{ # handle (\d+)$`)
	textHookRE  = regexp.MustCompile(`^\t\ttype \S+ hook \S+ (?:device (\S+)|devices = \{ ([^}]*) \}) priority `)
)

// textChain is one chain of the text listing.
type textChain struct {
	handle int64
	// devices are the chain's hook devices (none for a regular chain).
	devices []string
	// bad: the chain is listed twice, or its hook line is not read.
	bad bool
}

// textListing is what the read-back takes from a text listing.
type textListing struct {
	// tableHandle is the table's handle (-1: not read).
	tableHandle int64
	chains      map[string]*textChain
}

// parseText reads the table's header and its chains' headers and hook
// devices from a text listing with handles; nil when the listing is not
// one of the table (no header, or two).
func parseText(text []byte) *textListing {
	if len(text) == 0 {
		return nil
	}
	out := &textListing{tableHandle: -1, chains: map[string]*textChain{}}
	sc := bufio.NewScanner(bytes.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var cur *textChain
	first := false
	for sc.Scan() {
		line := sc.Text()
		if m := textTableRE.FindStringSubmatch(line); m != nil {
			h, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil || out.tableHandle != -1 {
				return nil
			}
			out.tableHandle = h
			continue
		}
		if m := textChainRE.FindStringSubmatch(line); m != nil {
			h, err := strconv.ParseInt(m[2], 10, 64)
			c := &textChain{handle: h, bad: err != nil}
			if prev := out.chains[m[1]]; prev != nil {
				prev.bad = true
				c = prev
			} else {
				out.chains[m[1]] = c
			}
			cur, first = c, true
			continue
		}
		if line == "\t}" {
			cur = nil
			continue
		}
		if cur == nil || !first {
			continue
		}
		// The line right after a chain's header: a base chain's hook line,
		// or the chain's first rule (a regular chain).
		first = false
		if !strings.HasPrefix(line, "\t\ttype ") {
			continue
		}
		m := textHookRE.FindStringSubmatch(line)
		if m == nil {
			cur.bad = true
			continue
		}
		if m[1] != "" {
			cur.devices = []string{unquote(m[1])}
			continue
		}
		for _, d := range strings.Split(m[2], ",") {
			cur.devices = append(cur.devices, unquote(strings.TrimSpace(d)))
		}
	}
	if sc.Err() != nil || out.tableHandle == -1 {
		return nil
	}
	return out
}

// unquote strips the double quotes nft prints around a device name.
func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// device is the one device of the base chain name with handle in the
// listing of the table with tableHandle ("" when it is not established).
func (t *textListing) device(tableHandle int64, name string, handle int64) string {
	if t == nil || t.tableHandle != tableHandle {
		return ""
	}
	c := t.chains[name]
	if c == nil || c.bad || c.handle != handle || len(c.devices) != 1 || !ValidDevice(c.devices[0]) {
		return ""
	}
	return c.devices[0]
}
