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

package providerv1

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// These tests pin the network authorisation wire shape carried in the
// signed CreateRequest (field 13) and PowerRequest (field 7).

func fullNICAuthorization() *NICAuthorization {
	return &NICAuthorization{Name: "eth0", CatalogEntry: "prod", PhysicalNetwork: "datacenter", AccessVlan: 120, Mtu: 9000,
		GuestMtu: 1500, Mac: fill(0x02, 6), AntiSpoof: AntiSpoofMode_ANTI_SPOOF_MODE_NONE,
		Addresses: []*AuthorizedAddress{{Ip: fill(0x0a, 4), PrefixLen: 24}}}
}

func fullNetworkAuthorization() *NetworkAuthorization {
	return &NetworkAuthorization{Version: 1, Nics: []*NICAuthorization{fullNICAuthorization()}}
}

func TestNetworkAuthorization_RoundTrip(t *testing.T) {
	for _, m := range []proto.Message{fullNetworkAuthorization(), fullNICAuthorization(), &AuthorizedAddress{Ip: fill(0x0a, 16), PrefixLen: 64}} {
		assertEveryFieldSet(t, m)
		if got := roundTrip(t, m); !proto.Equal(got, m) {
			t.Errorf("round trip = %v, want %v", got, m)
		}
	}
	if got := roundTrip(t, &CreateRequest{Name: "vm", NetworkAuthorization: fullNetworkAuthorization()}); !proto.Equal(got.GetNetworkAuthorization(), fullNetworkAuthorization()) {
		t.Errorf("CreateRequest.network_authorization = %v", got.GetNetworkAuthorization())
	}
	if got := roundTrip(t, &PowerRequest{Id: "vm", NetworkAuthorization: fullNetworkAuthorization()}); !proto.Equal(got.GetNetworkAuthorization(), fullNetworkAuthorization()) {
		t.Errorf("PowerRequest.network_authorization = %v", got.GetNetworkAuthorization())
	}
	if (&CreateRequest{}).GetNetworkAuthorization() != nil || (&PowerRequest{}).GetNetworkAuthorization() != nil {
		t.Error("an unset network authorisation is not nil")
	}
}

// TestNetworkAuthorization_FieldNumbers pins the field numbers the spec
// fixes: they are part of the signed request bytes.
func TestNetworkAuthorization_FieldNumbers(t *testing.T) {
	want := map[string]map[string]protoreflect.FieldNumber{
		"provider.v1.CreateRequest":        {"network_authorization": 13},
		"provider.v1.PowerRequest":         {"network_authorization": 7},
		"provider.v1.NetworkAuthorization": {"version": 1, "nics": 2},
		"provider.v1.NICAuthorization": {"name": 1, "catalog_entry": 2, "physical_network": 3, "access_vlan": 4, "mtu": 5,
			"guest_mtu": 6, "mac": 7, "anti_spoof": 8, "addresses": 9},
		"provider.v1.AuthorizedAddress": {"ip": 1, "prefix_len": 2},
	}
	msgs := map[string]proto.Message{
		"provider.v1.CreateRequest": &CreateRequest{}, "provider.v1.PowerRequest": &PowerRequest{},
		"provider.v1.NetworkAuthorization": &NetworkAuthorization{}, "provider.v1.NICAuthorization": &NICAuthorization{},
		"provider.v1.AuthorizedAddress": &AuthorizedAddress{},
	}
	for name, fields := range want {
		d := msgs[name].ProtoReflect().Descriptor()
		if string(d.FullName()) != name {
			t.Fatalf("message %s is %s", name, d.FullName())
		}
		for f, num := range fields {
			fd := d.Fields().ByName(protoreflect.Name(f))
			if fd == nil || fd.Number() != num {
				t.Errorf("%s.%s: %v, want number %d", name, f, fd, num)
			}
		}
		if name != "provider.v1.CreateRequest" && name != "provider.v1.PowerRequest" && d.Fields().Len() != len(fields) {
			t.Errorf("%s has %d fields, want %d", name, d.Fields().Len(), len(fields))
		}
	}
	ev := AntiSpoofMode(0).Descriptor().Values()
	for n, v := range map[string]protoreflect.EnumNumber{"ANTI_SPOOF_MODE_UNSPECIFIED": 0, "ANTI_SPOOF_MODE_NONE": 1,
		"ANTI_SPOOF_MODE_MAC_ONLY": 2, "ANTI_SPOOF_MODE_STRICT": 3} {
		if e := ev.ByName(protoreflect.Name(n)); e == nil || e.Number() != v {
			t.Errorf("enum %s: %v, want %d", n, e, v)
		}
	}
	if ev.Len() != 4 {
		t.Errorf("AntiSpoofMode has %d values, want 4", ev.Len())
	}
}
