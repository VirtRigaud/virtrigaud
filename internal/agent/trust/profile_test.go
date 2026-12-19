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

package trust_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
)

// The optional recovery profile file: absent is standard; "standard" or
// "regulated" (surrounding white space ignored) is taken; anything else,
// and a file that cannot be read for another reason than its absence (here
// a symbolic link), is refused rather than read as standard.
func TestLoadConfigRecoveryProfile(t *testing.T) {
	p := trusttest.New(t)
	load := func(content *string, link bool) (*trust.Config, error) {
		dir := filepath.Join(t.TempDir(), "trust")
		p.WriteTrust(t, dir)
		path := filepath.Join(dir, trust.FileRecoveryProfile)
		switch {
		case link:
			target := filepath.Join(t.TempDir(), "profile")
			if err := os.WriteFile(target, []byte(trust.RecoveryProfileRegulated), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		case content != nil:
			if err := os.WriteFile(path, []byte(*content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return trust.LoadConfig(dir, nil)
	}
	str := func(s string) *string { return &s }
	for name, tc := range map[string]struct {
		content *string
		want    string
	}{
		"absent":    {nil, trust.RecoveryProfileStandard},
		"standard":  {str("standard\n"), trust.RecoveryProfileStandard},
		"regulated": {str(" regulated\n"), trust.RecoveryProfileRegulated},
	} {
		cfg, err := load(tc.content, false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.RecoveryProfile != tc.want {
			t.Fatalf("%s: profile %q, want %q", name, cfg.RecoveryProfile, tc.want)
		}
	}
	for name, content := range map[string]string{"empty": "", "unknown": "strict\n", "two": "regulated\nstandard\n"} {
		if _, err := load(str(content), false); !errors.Is(err, trust.ErrConfig) {
			t.Fatalf("%s: %v, want a refusal", name, err)
		}
	}
	if _, err := load(nil, true); !errors.Is(err, trust.ErrConfig) {
		t.Fatalf("a symbolic link: %v, want a refusal", err)
	}
}
