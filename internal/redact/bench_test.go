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

package redact_test

import (
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/redact"
)

// adversarial are input shapes that stress each rule: many short pairs,
// many separators, many URL schemes, many PEM openers, many header names,
// a long run without a delimiter, and a realistic error text.
func adversarial(size int) map[string]string {
	rep := func(unit string) string { return strings.Repeat(unit, size/len(unit)+1)[:size] }
	return map[string]string{
		"pairs":     rep("a="),
		"colons":    rep("a:"),
		"flags":     rep("-a "),
		"schemes":   rep("a://"),
		"pem":       rep("-----BEGIN A-----"),
		"headers":   rep("Authorization: "),
		"quotes":    rep(`"a":"`),
		"run":       rep("x"),
		"sensitive": rep("password=x "),
		"pwbracket": rep("password:[") + redact.Marker,
		"pwquote":   rep("password:'") + redact.Marker,
		"jsonesc":   rep(`\"password\":\"`) + redact.Marker,
		"authzq":    rep(`Authorization="`) + redact.Marker,
		"redacted":  rep(`password:"` + redact.Marker),
		"realistic": rep("open /var/lib/virtrigaud/pools/p1/vm-1/root.raw: permission denied; https://h.example/x?token=t&a=b "),
	}
}

func BenchmarkText(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
		for name, in := range adversarial(size) {
			b.Run(name+"/"+strings.TrimSpace(byteSize(size)), func(b *testing.B) {
				b.SetBytes(int64(len(in)))
				for b.Loop() {
					redact.Text(in)
				}
			})
		}
	}
}

func byteSize(n int) string {
	if n >= 1<<20 {
		return itoa(n>>20) + "MiB"
	}
	return itoa(n>>10) + "KiB"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}
