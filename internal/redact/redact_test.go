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
	"time"
	"unicode/utf8"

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
		// Go formatting of headers, maps and quoted JSON.
		{name: "http.Header %v",
			in:      "request map[Authorization:[Basic dXNlcjpwYXNz] X-Api-Key:[k123456] Accept:[application/json]] failed",
			want:    "request map[Authorization:[Basic " + m + "] X-Api-Key:" + m + " Accept:[application/json]] failed",
			secrets: []string{"dXNlcjpwYXNz", "k123456"}},
		{name: "url.Values %v",
			in:      "query map[password:[hunter2] token:[tok1] user:[bob]]",
			want:    "query map[password:[" + m + "] token:[" + m + "] user:[bob]]",
			secrets: []string{"hunter2", "tok1"}},
		{name: "map %v",
			in:      "config map[password:hunter2 token:tok1 user:bob]",
			want:    "config map[password:" + m + " token:" + m + " user:bob]",
			secrets: []string{"hunter2", "tok1"}},
		{name: "%q of JSON",
			in:      `decode "{\"password\":\"hunter2\",\"user\":\"bob\"}": bad`,
			want:    `decode "{\"password\":` + m + `,\"user\":\"bob\"}": bad`,
			secrets: []string{"hunter2"}},
		{name: "authorization pair keeps the scheme",
			in:      "env Authorization=Basic dXNlcjpwYXNz HTTP_AUTHORIZATION=Bearer abc.def next",
			want:    "env Authorization=Basic " + m + " HTTP_AUTHORIZATION=Bearer " + m + " next",
			secrets: []string{"dXNlcjpwYXNz", "abc.def"}},
		{name: "ini pair with blanks",
			in:      "aws_secret_access_key = wJalrXUtnFEMIK7MDENG\nregion = eu",
			want:    "aws_secret_access_key = " + m + "\nregion = eu",
			secrets: []string{"wJalrXUtnFEMIK7MDENG"}},
		{name: "password in prose",
			in:      "login failed password: hunter2 retry",
			want:    "login failed password: " + m + " retry",
			secrets: []string{"hunter2"}},
		{name: "values with delimiters are redacted whole",
			in:      "a password=ab;cd b secret=x,y(z)[w] c token=ab'cd d",
			want:    "a password=" + m + " b secret=" + m + " c token=" + m + " d",
			secrets: []string{"cd", "y(z)", "[w]"}},
		{name: "escaped quote inside a quoted value",
			in:      `password="ab\"cd" next`,
			want:    "password=" + m + " next",
			secrets: []string{"ab", "cd"}},
		{name: "bracketed authorization value",
			in:      "Authorization: [Negotiate YIIabc123]",
			want:    "Authorization: [Negotiate " + m + "]",
			secrets: []string{"YIIabc123"}},
		{name: "x header keeps the rest of the line",
			in:      "X-Auth-Token: s3cr3tvalue connection refused",
			want:    "X-Auth-Token: " + m + " connection refused",
			secrets: []string{"s3cr3tvalue"}},
		// An unclosed value that runs into a marker another rule wrote.
		{name: "unclosed json value before a url",
			in:      `unmarshal {"password":"hunter2 truncated; fetch https://u:p@img/x`,
			want:    `unmarshal {"password":` + m + ` https://` + m + `@img/x`,
			secrets: []string{"hunter2", "u:p"}},
		{name: "unclosed quoted value before a bearer",
			in: `password="hunter2 Authorization: Bearer abcdefghijkl`,
			// The value runs to the bearer's marker: over-redacted, never leaked.
			want:    `password=` + m + ` ` + m,
			secrets: []string{"hunter2", "abcdefghijkl"}},
		{name: "unclosed single-quoted value before an x header",
			in:      `token='t0k3n-value x-api-key: k1`,
			want:    `token=` + m + ` ` + m,
			secrets: []string{"t0k3n", "k1"}},
		{name: "unclosed bracketed value before a cookie",
			in:      `password:[hunter2 cookie: a=b`,
			want:    `password:[` + m + `] ` + m,
			secrets: []string{"hunter2", "a=b"}},
		{name: "closed quoted value with a url inside",
			in:      `password="hunter2 https://u:p@h/x" next`,
			secrets: []string{"hunter2", "u:p"},
			want:    `password=` + m + ` https://` + m + `@h/x" next`},
		// YAML keys that are also ordinary words.
		{name: "yaml registry auth",
			in:      "auths:\n  registry.example:\n    auth: dXNlcjpodW50ZXIy\n",
			want:    "auths:\n  registry.example:\n    auth: " + m + "\n",
			secrets: []string{"dXNlcjpodW50ZXIy"}},
		{name: "yaml weak keys with credentials",
			in:      "session: 8f14e45fceea167a5a36dedd4bea2543\nsig: MEUCIQDabcdefghijklmn\notp: 123456",
			want:    "session: " + m + "\nsig: " + m + "\notp: " + m,
			secrets: []string{"8f14e45f", "MEUCIQ", "123456"}},
		{name: "authorization at a line start in prose",
			in:   "authorization: permission denied",
			want: "authorization: permission denied"},
		{name: "weak key in prose before a credential",
			in:      "api token: ghp_abcdefghijklmnop1234 rejected",
			want:    "api token: " + m + " rejected",
			secrets: []string{"ghp_abcdefghijklmnop1234"}},
		{name: "quoted x header",
			in:      `X-Auth-Token: "tok one" rest`,
			want:    "X-Auth-Token: " + m + " rest",
			secrets: []string{"tok", "one"}},
		{name: "jwt cut in its payload",
			in:      "verify eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn",
			want:    "verify " + m,
			secrets: []string{"eyJzdWIi"}},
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
		"sig: verified; pass: 2 of 3; session: closed; auth: denied",
		"sig: verified\npass: 2 of 3\nsession: closed",
		"parse token: authentication_required_by_server; session: reestablishment",
		"dial tcp 10.0.0.1:443: connect: connection refused",
		"invalid --verbose value; map[name:vm-1 uid:300006]",
		"retry in 5s: the image -o raw is 10 GiB",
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
		"map[Authorization:[Basic x]]", `{\"token\":\"a\"}`, "Authorization=Basic x", "k = v",
		"password: a b", `password="a\"b"`, "a=a=a=a=",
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

func TestWindow(t *testing.T) {
	if got := redact.Window("short text", 64); got != "short text" {
		t.Fatalf("a text within the window changed: %q", got)
	}
	in := "fetch https://admin:hunter2@images.example.com/x failed"
	for n := len(m) + 2; n < len(in); n++ {
		got := redact.Window(in, n)
		if len(got) > n {
			t.Fatalf("n %d: %d bytes", n, len(got))
		}
		if !strings.HasSuffix(got, m) {
			t.Fatalf("n %d: the dropped tail is not marked: %q", n, got)
		}
		for _, s := range []string{"admin", "hunt"} {
			if strings.Contains(redact.Text(got), s) {
				t.Fatalf("n %d: part of the userinfo kept: %q", n, got)
			}
		}
	}
	if got := redact.Window(strings.Repeat("x", 100), 50); got != strings.Repeat("x", 39)+" "+m {
		t.Fatalf("one long token keeps its start: %q", got)
	}
	if got := redact.Window("ab "+strings.Repeat("é", 50), 50); len(got) > 50 || !utf8.ValidString(got) {
		t.Fatalf("a long token is cut at a rune boundary: %q", got)
	}
}

// TestBound: a secret that crosses the bound at any offset, or the window's
// edge, never survives; the result is at most n bytes and never ends inside
// a marker.
func TestBound(t *testing.T) {
	const n = 128
	for pad := 0; pad <= 5*n; pad++ {
		for _, secret := range []string{" password=" + strings.Repeat("S", 40), " https://u:" + strings.Repeat("S", 40) + "@h/x"} {
			got := redact.Bound(strings.Repeat("p", pad)+secret+" tail", n, "...")
			if strings.Contains(got, "SS") || strings.Contains(got, "u:S") {
				t.Fatalf("pad %d: secret survives: %q", pad, got)
			}
			if len(got) > n {
				t.Fatalf("pad %d: %d bytes", pad, len(got))
			}
			body := strings.TrimSuffix(got, "...")
			if i := strings.LastIndex(body, "["); i >= 0 && !strings.HasPrefix(body[i:], m) {
				t.Fatalf("pad %d: a marker is split: %q", pad, body[i:])
			}
		}
	}
	if got := redact.Bound("disk full", n, "..."); got != "disk full" {
		t.Fatalf("short: %q", got)
	}
}

// TestText_Linear: Text caps its input and its cost is linear: the shapes
// that made the pair scan quadratic finish well inside the bound, and a
// 4 MiB text (a gRPC message's size) costs no more than MaxInput bytes.
func TestText_Linear(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	const limit = 2 * time.Second
	for name, in := range adversarial(4 << 20) {
		start := time.Now()
		got := redact.Text(in)
		if d := time.Since(start); d > limit {
			t.Errorf("%s: %v for 4 MiB (capped at %d bytes)", name, d, redact.MaxInput)
		}
		if len(got) > 2*redact.MaxInput {
			t.Errorf("%s: %d bytes out", name, len(got))
		}
	}
}

// TestBound_QuotedValueAcrossTheWindow: a long quoted value (an STS JSON
// SessionToken) that the window cuts runs into the window's marker; it is
// still redacted, at every bound and offset.
func TestBound_QuotedValueAcrossTheWindow(t *testing.T) {
	for _, n := range []int{256, 512, 1024, 4096} {
		for _, pre := range []int{10, n / 2, n - 20} {
			in := strings.Repeat("p", pre) + ` {"SessionToken":"` + strings.Repeat("J", redact.WindowFactor*n) + `"}`
			got := redact.Bound(in, n, "...")
			if strings.Contains(got, "JJJJ") || len(got) > n {
				t.Fatalf("n %d pre %d: %q", n, pre, got[max(0, len(got)-40):])
			}
		}
	}
}
