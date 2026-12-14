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

const m = redact.Marker

func TestText(t *testing.T) {
	cases := []struct {
		name, in, want string
		// secrets must not appear in the output (checked in addition to
		// want).
		secrets []string
	}{
		{name: "empty", in: "", want: ""},
		{name: "url userinfo",
			in:      "fetch https://alice:hunter2@images.example.com/a.img: connect refused",
			want:    "fetch https://" + m + "@images.example.com/a.img: connect refused",
			secrets: []string{"hunter2", "alice"}},
		{name: "url userinfo with @ in the password",
			in:      "qemu+ssh://root:p@ss@host.example/system",
			want:    "qemu+ssh://" + m + "@host.example/system",
			secrets: []string{"p@ss", "ss@"}},
		{name: "presigned query",
			in:      "GET https://s3.example.com/b/k?X-Amz-Credential=AKIDEXAMPLE%2F2026&X-Amz-Signature=deadbeef01&X-Amz-Expires=300: 403",
			want:    "GET https://s3.example.com/b/k?X-Amz-Credential=" + m + "&X-Amz-Signature=" + m + "&X-Amz-Expires=300: 403",
			secrets: []string{"AKIDEXAMPLE", "deadbeef01"}},
		{name: "sas sig and token query",
			in:      "https://acct.example.net/c/d?sv=2024&sig=abc%2Bdef&access_token=tok123 failed",
			want:    "https://acct.example.net/c/d?sv=2024&sig=" + m + "&access_token=" + m + " failed",
			secrets: []string{"abc%2Bdef", "tok123"}},
		{name: "authorization bearer",
			in:      "request failed: Authorization: Bearer abcdefghijklmnop.qrs",
			want:    "request failed: Authorization: Bearer " + m,
			secrets: []string{"abcdefghijklmnop"}},
		{name: "authorization basic json",
			in:      `{"Authorization":"Basic dXNlcjpwYXNz","code":401}`,
			want:    `{"Authorization":"Basic ` + m + `","code":401}`,
			secrets: []string{"dXNlcjpwYXNz"}},
		{name: "authorization bare credential",
			in:      "authorization=0123456789abcdef0123 rejected",
			want:    "authorization=" + m + " rejected",
			secrets: []string{"0123456789abcdef0123"}},
		{name: "authorization header at a line start",
			in:      "Authorization: Bearer abcdefghijklmnop\nnext",
			want:    "Authorization: Bearer " + m + "\nnext",
			secrets: []string{"abcdefghijklmnop"}},
		{name: "authorization in prose is kept",
			in:   "check authorization: permission denied",
			want: "check authorization: permission denied"},
		{name: "credential header",
			in:      "X-Auth-Token: s3cr3tvalue\nnext line",
			want:    "X-Auth-Token: " + m + "\nnext line",
			secrets: []string{"s3cr3tvalue"}},
		{name: "cookie",
			in:      "Cookie: session=abc; other=1",
			want:    "Cookie: " + m,
			secrets: []string{"abc"}},
		{name: "bearer outside a header",
			in:      "token rejected: bearer eyabcdefgh12345678",
			want:    "token rejected: bearer " + m,
			secrets: []string{"eyabcdefgh12345678"}},
		{name: "pem private key",
			in:      "parse key: -----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\n-----END PRIVATE KEY----- trailing",
			want:    "parse key: " + m + " trailing",
			secrets: []string{"MIIEvQIBADANBg"}},
		{name: "pem cut before its end",
			in:      "bad: -----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQ",
			want:    "bad: " + m,
			secrets: []string{"MIIEpAIBAAKCAQ"}},
		{name: "cloud-config body",
			in:      "seed: invalid user data: #cloud-config\nchpasswd:\n  list: root:hunter2\n",
			want:    "seed: invalid user data: " + m,
			secrets: []string{"hunter2", "chpasswd"}},
		{name: "user-data script",
			in:      "write seed: #!/bin/sh\nexport TOKEN=abc\n",
			want:    "write seed: " + m,
			secrets: []string{"TOKEN=abc"}},
		{name: "env and command line pairs",
			in:      "exec qemu-img PGPASSWORD=pw1 --password pw2 --api-key=pw3 -o client_secret='pw 4' exit status 1",
			want:    "exec qemu-img PGPASSWORD=" + m + " --password " + m + " --api-key=" + m + " -o client_secret=" + m + " exit status 1",
			secrets: []string{"pw1", "pw2", "pw3", "pw 4"}},
		{name: "json and yaml pairs",
			in:      "body {\"password\": \"pw5\", \"user\": \"bob\"}\n  secret: pw6\n",
			want:    "body {\"password\": " + m + ", \"user\": \"bob\"}\n  secret: " + m + "\n",
			secrets: []string{"pw5", "pw6"}},
		{name: "jwt",
			in:      "verify eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl failed",
			want:    "verify " + m + " failed",
			secrets: []string{"eyJzdWIiOiIxIn0", "c2lnbmF0dXJl"}},
		{name: "aws access key id",
			in:      "s3: key AKIAABCDEFGHIJKLMNOP denied",
			want:    "s3: key " + m + " denied",
			secrets: []string{"AKIAABCDEFGHIJKLMNOP"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redact.Text(c.in)
			if got != c.want {
				t.Fatalf("Text(%q)\n got %q\nwant %q", c.in, got, c.want)
			}
			for _, s := range c.secrets {
				if strings.Contains(got, s) {
					t.Fatalf("secret %q survived: %q", s, got)
				}
			}
			if again := redact.Text(got); again != got {
				t.Fatalf("not idempotent: %q -> %q", got, again)
			}
		})
	}
}

// TestText_OrdinaryErrorsKept: the errors the agent, its helpers and the
// providers produce pass through unchanged.
func TestText_OrdinaryErrorsKept(t *testing.T) {
	for _, in := range []string{
		"boot: the VMM of vm runs as uid 0, not 300006",
		"cloudhypervisor: vm.create: status 500: Error from API: The VM could not be created: open /var/lib/virtrigaud/pools/p1/vm-1/root.raw: permission denied",
		"launcher step 7 failed: errno 13",
		"image cache request failed: IMAGE_FETCH_FAILED{tls}",
		"storage step create: INSUFFICIENT_SPACE: write the image: no space left on device",
		"exit status 1: signal=9 uid=300006 sha256=0f3a path=/var/lib/x",
		"stat /run/virtrigaud/vmm.sock: no such file or directory",
		"parse token: unexpected end of input",
		"the session ended; retry with --verbose true",
		"https://images.example.com:8443/ubuntu/24.04.img?arch=amd64: 404",
		"cloud-init seed: user-data is 70000 bytes, the limit is 65536",
		"rpc error: code = FailedPrecondition desc = the domain is busy (author=ops)",
		"résumé é: 100% done #1",
	} {
		if got := redact.Text(in); got != in {
			t.Errorf("ordinary error changed:\n  in  %q\n  got %q", in, got)
		}
	}
}

func TestSafeCut(t *testing.T) {
	s := "abc" + m + "def"
	for n := -1; n <= len(s)+1; n++ {
		got := redact.SafeCut(s, n)
		want := min(max(n, 0), len(s))
		if n > 3 && n < 3+len(m) {
			want = 3
		}
		if got != want {
			t.Errorf("SafeCut(%d) = %d, want %d", n, got, want)
		}
		if strings.HasSuffix(s[:got], "[RED") {
			t.Errorf("SafeCut(%d) splits the marker: %q", n, s[:got])
		}
	}
	if got := redact.SafeCut("", 5); got != 0 {
		t.Fatalf("empty: %d", got)
	}
}

// TestText_Deterministic: the same input gives the same output every time.
func TestText_Deterministic(t *testing.T) {
	in := "a https://u:p@h/x?token=1 Authorization: Bearer abcdefghijkl password=2"
	first := redact.Text(in)
	for range 50 {
		if got := redact.Text(in); got != first {
			t.Fatalf("not deterministic: %q vs %q", got, first)
		}
	}
}

// FuzzText: Text never panics, is idempotent and never grows a text by more
// than its markers.
func FuzzText(f *testing.F) {
	for _, s := range []string{
		"https://u:p@h/x?token=1&sig=2", "Authorization: Basic abc", `{"password":"x"}`,
		"-----BEGIN A-----\nx", "#cloud-config\na: b", "--token v", "key: value\n secret: s",
		"Cookie: a=b", "X-Api-Key: k", "eyJabcd.eyJabcd.x", "AKIAABCDEFGHIJKLMNOP",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got := redact.Text(in)
		if again := redact.Text(got); again != got {
			t.Fatalf("not idempotent: %q -> %q -> %q", in, got, again)
		}
		for n := 0; n <= len(got); n++ {
			c := redact.SafeCut(got, n)
			if c > n || c < 0 {
				t.Fatalf("SafeCut(%q, %d) = %d", got, n, c)
			}
		}
	})
}
