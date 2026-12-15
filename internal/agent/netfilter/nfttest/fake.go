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

// Package nfttest is an in-memory stand-in for the nft command, for tests:
// it runs the transactions netfilter renders (one script, applied whole or
// not at all), and lists its table as nft -j does. It never touches the
// host.
package nfttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Chain is a chain of the fake table.
type Chain struct {
	// Base chains have a hook.
	Type, Hook, Policy, Dev string
	Prio                    int
	Base                    bool
	// Handle is the chain's handle, given when it is made.
	Handle int
	// Rules are the rules' texts and comments.
	Rules []Rule
}

// Rule is one rule.
type Rule struct {
	Text, Comment string
	// Expr, when set, replaces the expression List prints for the rule
	// (an external change that keeps the rule's text and comment).
	Expr []any
}

// Set is a set of the fake table.
type Set struct {
	Type  string
	Elems []string
}

// Table is one table.
type Table struct {
	Chains map[string]*Chain
	Sets   map[string]*Set
	// Flags are the table's flags ("dormant").
	Flags []string
	// Handle is the table's handle, given when it is made.
	Handle int
}

// The nft versions the fake lists as.
const (
	// V109 is nft 1.0.9 (Ubuntu 24.04): its JSON listing leaves a netdev
	// base chain's device out; the text listing prints it.
	V109 = "1.0.9"
	// V117 is nft 1.1.7: its JSON listing prints "dev".
	V117 = "1.1.7"
)

// Fake is the stand-in. Its zero value is not usable: use New.
type Fake struct {
	mu sync.Mutex
	// Tables by "family name".
	Tables map[string]*Table
	// Devices are the devices that exist (a base chain needs one).
	Devices map[string]bool
	// FailNext makes the next Run fail (whole, nothing applied).
	FailNext error
	// FailList makes List fail.
	FailList error
	// Runs counts the transactions run, Checks the check-mode ones.
	Runs, Checks int
	// Scripts are the transactions run, in order.
	Scripts []string
	// KeepBaseChains makes DeleteDevice keep the device's base chains, as
	// a kernel does that attaches them again to a new device of the name.
	KeepBaseChains bool
	// Version is the nft version the fake lists as (V109 when empty): it
	// decides whether the JSON listing names a base chain's device.
	Version string
	// FailListText makes ListText fail.
	FailListText error
	// TextDevices, when set for a chain name, replaces the devices the
	// text listing prints for that chain (an nft or an actor that
	// disagrees with the JSON listing).
	TextDevices map[string][]string
	// packets grows at every List: the counters' values differ between
	// two listings, as on a host that forwards.
	packets int
	// handle is the last handle given.
	handle int
}

// New returns an empty fake.
func New() *Fake { return &Fake{Tables: map[string]*Table{}, Devices: map[string]bool{}} }

// version is the version the fake lists as.
func (f *Fake) version() string {
	if f.Version == "" {
		return V109
	}
	return f.Version
}

func (f *Fake) clone() map[string]*Table {
	out := map[string]*Table{}
	for k, t := range f.Tables {
		nt := &Table{Chains: map[string]*Chain{}, Sets: map[string]*Set{}, Flags: slices.Clone(t.Flags), Handle: t.Handle}
		for n, c := range t.Chains {
			cc := *c
			cc.Rules = slices.Clone(c.Rules)
			nt.Chains[n] = &cc
		}
		for n, s := range t.Sets {
			nt.Sets[n] = &Set{Type: s.Type, Elems: slices.Clone(s.Elems)}
		}
		out[k] = nt
	}
	return out
}

var (
	addTable   = regexp.MustCompile(`^add table (\S+) (\S+)$`)
	delTable   = regexp.MustCompile(`^delete table (\S+) (\S+)$`)
	addSet     = regexp.MustCompile(`^add set (\S+) (\S+) (\S+) \{ type (\S+); \}$`)
	flushSet   = regexp.MustCompile(`^flush set (\S+) (\S+) (\S+)$`)
	delSet     = regexp.MustCompile(`^delete set (\S+) (\S+) (\S+)$`)
	addElem    = regexp.MustCompile(`^add element (\S+) (\S+) (\S+) \{ (.+) \}$`)
	addBase    = regexp.MustCompile(`^add chain (\S+) (\S+) (\S+) \{ type (\S+) hook (\S+) device "([^"]+)" priority (-?\d+); policy (\S+); \}$`)
	addChain   = regexp.MustCompile(`^add chain (\S+) (\S+) (\S+)$`)
	flushChain = regexp.MustCompile(`^flush chain (\S+) (\S+) (\S+)$`)
	delChain   = regexp.MustCompile(`^delete chain (\S+) (\S+) (\S+)$`)
	addRule    = regexp.MustCompile(`^add rule (\S+) (\S+) (\S+) (.+) comment "([^"]*)"$`)
)

// Run applies script as one transaction: every line or none.
func (f *Fake) Run(script string, check bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if check {
		f.Checks++
	} else {
		f.Runs++
		f.Scripts = append(f.Scripts, script)
	}
	if err := f.FailNext; err != nil {
		f.FailNext = nil
		return err
	}
	work := f.clone()
	handle := f.handle
	for _, line := range strings.Split(strings.TrimSpace(script), "\n") {
		if err := apply(work, f.Devices, strings.TrimSpace(line), &handle); err != nil {
			return fmt.Errorf("nft: %q: %w", line, err)
		}
	}
	if !check {
		f.Tables, f.handle = work, handle
	}
	return nil
}

func table(ts map[string]*Table, fam, name string) (*Table, error) {
	t := ts[fam+" "+name]
	if t == nil {
		return nil, errors.New("no such table")
	}
	return t, nil
}

// apply applies one line; handle is the last handle given (each new table
// and chain gets the next one, as in the kernel, where a handle is never
// given twice while its table exists).
func apply(ts map[string]*Table, devs map[string]bool, line string, handle *int) error {
	if m := addTable.FindStringSubmatch(line); m != nil {
		if ts[m[1]+" "+m[2]] == nil {
			*handle++
			ts[m[1]+" "+m[2]] = &Table{Chains: map[string]*Chain{}, Sets: map[string]*Set{}, Handle: *handle}
		}
		return nil
	}
	if m := delTable.FindStringSubmatch(line); m != nil {
		if _, err := table(ts, m[1], m[2]); err != nil {
			return err
		}
		delete(ts, m[1]+" "+m[2])
		return nil
	}
	m := regexp.MustCompile(`^\S+ \S+ (\S+) (\S+) (\S+)`).FindStringSubmatch(line)
	if m == nil {
		return errors.New("syntax error")
	}
	t, err := table(ts, m[1], m[2])
	if err != nil {
		return err
	}
	switch {
	case addSet.MatchString(line):
		s := addSet.FindStringSubmatch(line)
		if cur := t.Sets[s[3]]; cur != nil {
			if cur.Type != s[4] {
				return errors.New("set exists with another type")
			}
			return nil
		}
		t.Sets[s[3]] = &Set{Type: s[4]}
	case flushSet.MatchString(line):
		s := t.Sets[m[3]]
		if s == nil {
			return errors.New("no such set")
		}
		s.Elems = nil
	case delSet.MatchString(line):
		if t.Sets[m[3]] == nil {
			return errors.New("no such set")
		}
		for _, c := range t.Chains {
			for _, r := range c.Rules {
				if strings.Contains(r.Text, "@"+m[3]+" ") || strings.HasSuffix(r.Text, "@"+m[3]) {
					return errors.New("set in use")
				}
			}
		}
		delete(t.Sets, m[3])
	case addElem.MatchString(line):
		e := addElem.FindStringSubmatch(line)
		s := t.Sets[e[3]]
		if s == nil {
			return errors.New("no such set")
		}
		for _, x := range strings.Split(e[4], ",") {
			s.Elems = append(s.Elems, strings.TrimSpace(x))
		}
	case addBase.MatchString(line):
		b := addBase.FindStringSubmatch(line)
		if !devs[b[6]] {
			return errors.New("no such device (ENOENT)")
		}
		if t.Chains[b[3]] == nil {
			var prio int
			_, _ = fmt.Sscanf(b[7], "%d", &prio)
			*handle++
			t.Chains[b[3]] = &Chain{Type: b[4], Hook: b[5], Dev: b[6], Prio: prio, Policy: b[8], Base: true, Handle: *handle}
		}
	case addChain.MatchString(line):
		if t.Chains[m[3]] == nil {
			*handle++
			t.Chains[m[3]] = &Chain{Handle: *handle}
		}
	case flushChain.MatchString(line):
		c := t.Chains[m[3]]
		if c == nil {
			return errors.New("no such chain")
		}
		c.Rules = nil
	case delChain.MatchString(line):
		if t.Chains[m[3]] == nil {
			return errors.New("no such chain")
		}
		for n, c := range t.Chains {
			for _, r := range c.Rules {
				if n != m[3] && strings.HasSuffix(r.Text, "jump "+m[3]) {
					return errors.New("chain in use")
				}
			}
		}
		delete(t.Chains, m[3])
	case addRule.MatchString(line):
		r := addRule.FindStringSubmatch(line)
		c := t.Chains[r[3]]
		if c == nil {
			return errors.New("no such chain")
		}
		for _, ref := range regexp.MustCompile(`@(\S+)`).FindAllStringSubmatch(r[4], -1) {
			if t.Sets[ref[1]] == nil {
				return errors.New("no such set " + ref[1])
			}
		}
		if j := regexp.MustCompile(`jump (\S+)$`).FindStringSubmatch(r[4]); j != nil && t.Chains[j[1]] == nil {
			return errors.New("no such chain " + j[1])
		}
		c.Rules = append(c.Rules, Rule{Text: r[4], Comment: r[5]})
	default:
		return errors.New("syntax error")
	}
	return nil
}

// List lists table family name as nft -j list table does; an absent table
// is an error.
func (f *Fake) List(family, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailList != nil {
		return nil, f.FailList
	}
	t := f.Tables[family+" "+name]
	if t == nil {
		return nil, errors.New("Error: No such file or directory")
	}
	var objs []map[string]any
	objs = append(objs, map[string]any{"metainfo": map[string]any{"version": f.version(), "json_schema_version": 1}})
	f.packets++
	to := map[string]any{"family": family, "name": name, "handle": t.Handle}
	if len(t.Flags) == 1 {
		to["flags"] = t.Flags[0]
	} else if len(t.Flags) > 1 {
		to["flags"] = t.Flags
	}
	objs = append(objs, map[string]any{"table": to})
	names := func(m map[string]*Chain) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	for _, n := range names(t.Chains) {
		c := t.Chains[n]
		o := map[string]any{"family": family, "table": name, "name": n, "handle": c.Handle}
		if c.Base {
			o["type"], o["hook"], o["prio"], o["policy"] = c.Type, c.Hook, c.Prio, c.Policy
			if f.version() != V109 {
				o["dev"] = c.Dev
			}
		}
		objs = append(objs, map[string]any{"chain": o})
	}
	var sn []string
	for k := range t.Sets {
		sn = append(sn, k)
	}
	slices.Sort(sn)
	for _, n := range sn {
		s := t.Sets[n]
		o := map[string]any{"family": family, "table": name, "name": n, "type": s.Type, "handle": 3}
		if len(s.Elems) > 0 {
			o["elem"] = s.Elems
		}
		objs = append(objs, map[string]any{"set": o})
	}
	for _, n := range names(t.Chains) {
		for i, r := range t.Chains[n].Rules {
			objs = append(objs, map[string]any{"rule": map[string]any{"family": family, "table": name, "chain": n,
				"handle": 10 + i, "comment": r.Comment, "expr": f.expr(r)}})
		}
	}
	return json.Marshal(map[string]any{"nftables": objs})
}

// expr is the rule's expression as nft -j prints it, in the stand-in's
// shape: the match (one statement holding its text), a counter, the
// verdict.
func (f *Fake) expr(r Rule) []any {
	if r.Expr != nil {
		return r.Expr
	}
	counter := map[string]any{"counter": map[string]any{"packets": f.packets, "bytes": 64 * f.packets}}
	match, verdict, found := strings.Cut(r.Text, "counter")
	if !found {
		return []any{map[string]any{"match": r.Text}}
	}
	var out []any
	if m := strings.TrimSpace(match); m != "" {
		out = append(out, map[string]any{"match": map[string]any{"op": "==", "text": m}})
	}
	out = append(out, counter)
	switch v := strings.TrimSpace(verdict); {
	case v == "":
	case strings.HasPrefix(v, "jump "):
		out = append(out, map[string]any{"jump": map[string]any{"target": strings.TrimPrefix(v, "jump ")}})
	default:
		out = append(out, map[string]any{v: nil})
	}
	return out
}

// ListText lists table family name as nft -a list table does (text, with
// handles); an absent table is an error. Only the shape the read-back uses
// is faithful: the headers with their handles and a base chain's hook line.
func (f *Fake) ListText(family, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailListText != nil {
		return nil, f.FailListText
	}
	t := f.Tables[family+" "+name]
	if t == nil {
		return nil, errors.New("Error: No such file or directory")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "table %s %s { # handle %d\n", family, name, t.Handle)
	if len(t.Flags) > 0 {
		fmt.Fprintf(&b, "\tflags %s\n", strings.Join(t.Flags, ","))
	}
	var sn []string
	for k := range t.Sets {
		sn = append(sn, k)
	}
	slices.Sort(sn)
	for _, n := range sn {
		s := t.Sets[n]
		fmt.Fprintf(&b, "\tset %s { # handle 3\n\t\ttype %s\n", n, s.Type)
		if len(s.Elems) > 0 {
			fmt.Fprintf(&b, "\t\telements = { %s }\n", strings.Join(s.Elems, ", "))
		}
		b.WriteString("\t}\n\n")
	}
	var cn []string
	for k := range t.Chains {
		cn = append(cn, k)
	}
	slices.Sort(cn)
	for _, n := range cn {
		c := t.Chains[n]
		fmt.Fprintf(&b, "\tchain %s { # handle %d\n", n, c.Handle)
		if c.Base {
			devs := []string{c.Dev}
			if d, ok := f.TextDevices[n]; ok {
				devs = d
			}
			fmt.Fprintf(&b, "\t\ttype %s hook %s", c.Type, c.Hook)
			switch len(devs) {
			case 0:
			case 1:
				fmt.Fprintf(&b, " device %q", devs[0])
			default:
				q := make([]string, len(devs))
				for i, d := range devs {
					q[i] = fmt.Sprintf("%q", d)
				}
				fmt.Fprintf(&b, " devices = { %s }", strings.Join(q, ", "))
			}
			fmt.Fprintf(&b, " priority %d; policy %s;\n", c.Prio, c.Policy)
		}
		for i, r := range c.Rules {
			fmt.Fprintf(&b, "\t\t%s comment %q # handle %d\n", r.Text, r.Comment, 10+i)
		}
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")
	return []byte(b.String()), nil
}

// DeleteDevice removes a device the way the kernel does: its base chains
// go with it (sets and regular chains stay), unless KeepBaseChains.
func (f *Fake) DeleteDevice(dev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Devices, dev)
	if f.KeepBaseChains {
		return
	}
	for _, t := range f.Tables {
		for n, c := range t.Chains {
			if c.Base && c.Dev == dev {
				delete(t.Chains, n)
			}
		}
	}
}

// Chain returns a chain of table family name (nil: none).
func (f *Fake) Chain(family, name, chain string) *Chain {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.Tables[family+" "+name]
	if t == nil {
		return nil
	}
	return t.Chains[chain]
}

// Mutate runs fn on the fake's tables under its lock (an external actor's
// change).
func (f *Fake) Mutate(fn func(ts map[string]*Table)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.Tables)
}
