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

package netclaim

import (
	"errors"
	"testing"
)

func TestParseIP(t *testing.T) {
	ok := map[string]string{
		"192.0.2.10":           "192.0.2.10",
		"2001:DB8:0::10":       "2001:db8::10",
		"2001:db8:0:0:0:0:0:1": "2001:db8::1",
		"10.0.0.1":             "10.0.0.1",
	}
	for in, want := range ok {
		a, err := ParseIP(in)
		if err != nil || a.String() != want {
			t.Errorf("ParseIP(%q) = %v, %v; want %s", in, a, err, want)
		}
	}
	bad := map[string]error{
		"ff":                ErrUnparsable,
		"":                  ErrUnparsable,
		"192.0.2.10/24":     ErrUnparsable,
		" 192.0.2.10":       ErrUnparsable,
		"0192.0.2.10":       ErrUnparsable,
		"fe80::1%eth0":      ErrZone,
		"::ffff:192.0.2.10": ErrMapped,
		"0.0.0.0":           ErrSpecial,
		"255.255.255.255":   ErrSpecial,
		"::":                ErrSpecial,
		"127.0.0.1":         ErrSpecial,
		"::1":               ErrSpecial,
		"224.0.0.1":         ErrSpecial,
		"ff02::1":           ErrSpecial,
		"169.254.1.1":       ErrSpecial,
		"fe80::1":           ErrSpecial,
	}
	for in, want := range bad {
		if _, err := ParseIP(in); !errors.Is(err, want) {
			t.Errorf("ParseIP(%q) error = %v, want %v", in, err, want)
		}
	}
}

func TestParseMAC(t *testing.T) {
	c, hw, err := ParseMAC("02:AB:cd:00:00:01")
	if err != nil || c != "02:ab:cd:00:00:01" || !LocallyAdministered(hw) {
		t.Fatalf("ParseMAC = %q, %v, %v", c, hw, err)
	}
	if _, hw, err := ParseMAC("00:50:56:00:00:01"); err != nil || LocallyAdministered(hw) {
		t.Fatalf("universal MAC: %v, %v", hw, err)
	}
	bad := map[string]error{
		"01:00:5e:00:00:01": ErrMACNotUnicast,
		"ff:ff:ff:ff:ff:ff": ErrMACNotUnicast,
		"00:00:00:00:00:00": ErrMACZero,
		"02:00:00:00:00":    ErrUnparsable,
		"00:00:00:00:fe:80:00:00:00:00:00:00:02:00:5e:10": ErrUnparsable,
		"zz:00:00:00:00:01": ErrUnparsable,
	}
	for in, want := range bad {
		if _, _, err := ParseMAC(in); !errors.Is(err, want) {
			t.Errorf("ParseMAC(%q) error = %v, want %v", in, err, want)
		}
	}
}
