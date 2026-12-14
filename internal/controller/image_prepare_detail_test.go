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

package controller

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

func TestSanitizeProviderDetail(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"nil": {nil, ""},
		"a categorized error renders its message only": {
			contracts.NewInvalidSpecError("image prepare: bad path", errors.New("rpc error: code = InvalidArgument")),
			"image prepare: bad path"},
		"control characters and newlines become one space": {
			errors.New("line one\nline two\r\n\tthree\x1b[31m"), "line one line two three [31m"},
		"URL userinfo is removed": {
			errors.New("download https://user:s3cret@images.example.com/a.qcow2?x=1 failed; retry ftp://u@h"),
			"download https://images.example.com/a.qcow2?x=1 failed; retry ftp://h"},
		"an '@' after the authority is kept": {
			errors.New("GET https://images.example.com/a@b.qcow2: 404"), "GET https://images.example.com/a@b.qcow2: 404"},
		"invalid UTF-8 becomes a space": {errors.New("bad \xff byte"), "bad byte"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizeProviderDetail(tc.err))
		})
	}

	t.Run("secrets are redacted", func(t *testing.T) {
		got := sanitizeProviderDetail(errors.New("import https://images.example.com/a.qcow2?X-Amz-Signature=imgsig42 " +
			"Authorization: Bearer imgbearer42imgbearer42\npassword=imgpw42"))
		for _, s := range []string{"imgsig42", "imgbearer42", "imgpw42"} {
			assert.NotContains(t, got, s)
		}
		assert.Equal(t, "import https://images.example.com/a.qcow2?X-Amz-Signature=[REDACTED] "+
			"Authorization: Bearer [REDACTED] password=[REDACTED]", got)
	})

	t.Run("a secret across the bound is redacted whole and no marker is split", func(t *testing.T) {
		for pad := 200; pad <= maxProviderDetailBytes; pad++ {
			got := sanitizeProviderDetail(errors.New(strings.Repeat("p", pad) + " token=" + strings.Repeat("S", 40)))
			assert.NotContains(t, got, "SS", "pad %d", pad)
			assert.LessOrEqual(t, len(got), maxProviderDetailBytes)
			body := strings.TrimSuffix(got, providerDetailEllipsis)
			if i := strings.LastIndex(body, "["); i >= 0 {
				assert.True(t, strings.HasPrefix(body[i:], "[REDACTED]"), "pad %d: %q", pad, body[i:])
			}
		}
	})

	t.Run("a very large detail costs a bounded scan", func(t *testing.T) {
		start := time.Now()
		got := sanitizeProviderDetail(errors.New("import password=imgpw42 " + strings.Repeat("a=", 2<<20)))
		assert.Less(t, time.Since(start), 2*time.Second)
		assert.NotContains(t, got, "imgpw42")
		assert.LessOrEqual(t, len(got), maxProviderDetailBytes)
	})

	t.Run("a long detail is cut on a rune boundary", func(t *testing.T) {
		got := sanitizeProviderDetail(errors.New(strings.Repeat("é", 400)))
		assert.LessOrEqual(t, len(got), maxProviderDetailBytes)
		assert.True(t, utf8.ValidString(got))
		assert.True(t, strings.HasSuffix(got, providerDetailEllipsis))
	})
}
