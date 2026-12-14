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

// Package redact removes secrets from free text that is about to be recorded
// or shown: error texts that reach logs, stores, status conditions and
// events.
//
// It is defence in depth. The producers of those texts keep secrets out of
// them by construction (they never format request bytes, user data, URLs
// with credentials, headers or key material into an error); Text catches what
// a producer, a library or a remote peer puts there anyway.
//
// Text is deterministic and idempotent: the same input always gives the same
// output, and Text(Text(s)) == Text(s). It replaces each secret with Marker
// and keeps everything else (the error's kind, the names of steps, files and
// hosts, exit codes) so that the text stays useful for diagnosis. A caller
// that bounds the text redacts first and cuts afterwards, at a point SafeCut
// chose, so that a secret that crosses the bound is still found whole and a
// cut never splits a marker.
package redact

import (
	"regexp"
	"strings"
)

// Marker replaces every secret Text removes.
const Marker = "[REDACTED]"

var (
	// pemBlock is a PEM block (a key, a certificate, any armoured blob),
	// from its BEGIN line to its END line or, when the END line is missing
	// (the text was cut before it), to the end of the text.
	pemBlock = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{1,64}-----(?s:.*?)(?:-----END [A-Z0-9 ]{1,64}-----|\z)`)
	// userDataBody is a cloud-init user-data body (a #cloud-config
	// document, a boothook, an include list, a part handler or a script
	// with a shebang) up to the end of the text: user data is opaque and
	// holds passwords, keys and tokens anywhere in it.
	userDataBody = regexp.MustCompile(`(?s)(?:#cloud-config(?:-archive)?|#cloud-boothook|#part-handler|#include(?:-once)?|#!\s*/).*`)
	// authHeader is an Authorization or Proxy-Authorization header, or a
	// header whose name says it carries a credential, in its "Name: value"
	// form (quoted or not), with its value up to the end of the line or a
	// closing quote. The name=value form is a pair (redactPairs).
	authHeader = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|(?:set-)?cookie|x-[a-z0-9-]*(?:token|api-?key|auth|secret|signature|credential)[a-z0-9-]*)("?\s*:\s*"?)[^\r\n"]*`)
	// bearer is a bearer credential outside a header.
	bearer = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9\-._~+/]{8,}=*`)
	// urlUserinfo is the userinfo of a URL: everything between "://" and
	// the last '@' of the authority.
	urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^\s/?#@]*(?:@[^\s/?#@]*)*@`)
	// pairKey finds a key followed by its separator: key=, "key": or
	// 'key':, a YAML key at the start of a line, or a command-line flag
	// followed by a space. Whether the key is sensitive is decided by
	// sensitiveKey; the value is read by valueEnd.
	pairKey = regexp.MustCompile(`(?m)(?:([A-Za-z0-9_.\-]+)=|["']([A-Za-z0-9_.\-]+)["']\s*:\s*|^[ \t-]*([A-Za-z0-9_.\-]+):[ \t]+|(?:^|[\s"'=])(--?[A-Za-z][A-Za-z0-9_\-]*)[ \t]+)`)
	// jwt is a JSON Web Token (a JWS in compact form).
	jwt = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{4,}\.eyJ[A-Za-z0-9_\-]{4,}\.[A-Za-z0-9_\-]*`)
	// awsKeyID is an AWS access key id.
	awsKeyID = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)
)

// sensitiveWords are key components that name a secret: a key is sensitive
// when one of its components (split at '_', '-' and '.') is one of them.
var sensitiveWords = map[string]bool{
	"password": true, "passwd": true, "pass": true, "pwd": true, "passphrase": true,
	"secret": true, "token": true, "apikey": true, "accesskey": true, "secretkey": true,
	"privatekey": true, "credential": true, "credentials": true, "signature": true,
	"sig": true, "auth": true, "authorization": true, "cookie": true, "session": true,
	"sessionid": true, "otp": true,
}

// sensitiveSuffixes name a secret at the end of a key written without
// separators (PGPASSWORD, clientSecret, accessToken, apiKey).
var sensitiveSuffixes = []string{
	"password", "passwd", "passphrase", "secret", "token", "apikey", "accesskey",
	"secretkey", "privatekey", "credential", "credentials", "signature",
}

// sensitiveKey reports whether key names a secret.
func sensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimLeft(key, "-"))
	for _, part := range strings.FieldsFunc(k, func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		if sensitiveWords[part] {
			return true
		}
	}
	flat := strings.NewReplacer("_", "", "-", "", ".", "").Replace(k)
	for _, s := range sensitiveSuffixes {
		if strings.HasSuffix(flat, s) {
			return true
		}
	}
	return false
}

// valueEnd returns the end of the value that starts at s[0]: a quoted value
// up to its closing quote (or the end of the line when it has none), an
// unquoted one up to the first space or delimiter.
func valueEnd(s string) int {
	if s == "" {
		return 0
	}
	if q := s[0]; q == '"' || q == '\'' {
		if i := strings.IndexByte(s[1:], q); i >= 0 {
			return i + 2
		}
		if i := strings.IndexAny(s, "\r\n"); i >= 0 {
			return i
		}
		return len(s)
	}
	if i := strings.IndexAny(s, " \t\r\n&;,\"'<>()[]{}"); i >= 0 {
		return i
	}
	return len(s)
}

// redactPairs replaces the value of every sensitive key=value pair (and its
// quoted, YAML and command-line forms) with Marker.
func redactPairs(s string) string {
	var b strings.Builder
	last := 0
	pos := 0
	for pos < len(s) {
		m := pairKey.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		keyStart, keyEnd, group := -1, -1, 0
		for g := 1; g <= 4; g++ {
			if m[2*g] >= 0 {
				keyStart, keyEnd, group = pos+m[2*g], pos+m[2*g+1], g
				break
			}
		}
		vStart := pos + m[1]
		vEnd := vStart + valueEnd(s[vStart:])
		// An Authorization header in its "Name: value" forms is authHeader's
		// (which keeps the scheme): its scheme is not the credential.
		header := group != 1 && keyStart >= 0 && strings.HasSuffix(strings.ToLower(s[keyStart:keyEnd]), "authorization")
		if keyStart < 0 || header || !sensitiveKey(s[keyStart:keyEnd]) || strings.Contains(s[vStart:vEnd], Marker) {
			// Resume after the key, so that a pair inside it (a flag
			// followed by key=value) is still found.
			pos = max(keyEnd, pos+m[0]+1)
			continue
		}
		if vEnd == vStart {
			pos = vStart
			continue
		}
		b.WriteString(s[last:vStart])
		b.WriteString(Marker)
		last, pos = vEnd, vEnd
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// authSchemes are the HTTP authentication schemes an Authorization value
// starts with; the scheme is kept, its credential is not.
var authSchemes = map[string]bool{
	"basic": true, "bearer": true, "digest": true, "negotiate": true, "ntlm": true,
	"token": true, "apikey": true, "sharedkey": true, "aws4-hmac-sha256": true, "hoba": true, "mutual": true,
}

// rawCredential is a bare credential: a long run of token characters.
var rawCredential = regexp.MustCompile(`^[A-Za-z0-9\-._~+/=]{16,}`)

// redactHeader redacts the value of one authHeader match. A Cookie or an
// X- credential header loses its whole value. An Authorization header keeps
// its scheme and loses its credential; one whose value is neither a scheme
// with a credential nor a bare credential is ordinary text ("authorization:
// permission denied") and is kept.
func redactHeader(m string) string {
	sub := authHeader.FindStringSubmatch(m)
	head := sub[1] + sub[2]
	value := m[len(head):]
	if value == "" || strings.HasPrefix(value, Marker) {
		return m
	}
	if !strings.HasSuffix(strings.ToLower(sub[1]), "authorization") {
		return head + Marker
	}
	if scheme, _, ok := strings.Cut(value, " "); ok && authSchemes[strings.ToLower(scheme)] {
		return head + scheme + " " + Marker
	}
	if rawCredential.MatchString(value) {
		return head + Marker
	}
	return m
}

// Text returns s with every secret it recognises replaced by Marker: PEM
// blocks; cloud-init user-data bodies (#cloud-config, a boothook, a script)
// to the end of the text; the values of Authorization, Cookie and
// credential-carrying X- headers; bearer credentials; URL userinfo; the
// values of sensitive key=value, "key": value, YAML key: value and
// --flag value pairs (password, secret, token, api key, signature, sig and
// the like, as in a URL's query, an environment or a command line); JSON Web
// Tokens; and AWS access key ids. Everything else is kept as it is,
// including control characters, which a caller that needs one printable
// line replaces afterwards.
func Text(s string) string {
	if s == "" {
		return s
	}
	s = pemBlock.ReplaceAllLiteralString(s, Marker)
	s = userDataBody.ReplaceAllLiteralString(s, Marker)
	s = authHeader.ReplaceAllStringFunc(s, redactHeader)
	s = bearer.ReplaceAllString(s, "${1} "+Marker)
	s = urlUserinfo.ReplaceAllString(s, "${1}"+Marker+"@")
	s = redactPairs(s)
	s = jwt.ReplaceAllLiteralString(s, Marker)
	s = awsKeyID.ReplaceAllLiteralString(s, Marker)
	return s
}

// SafeCut returns the largest cut point at or below n that does not fall
// inside a Marker in s: n itself, or the start of the marker that spans it.
// n is clamped to [0, len(s)]. A caller that bounds a redacted text cuts it
// at SafeCut (after moving to a rune boundary), so that the result never ends
// in part of a marker.
func SafeCut(s string, n int) int {
	n = min(max(n, 0), len(s))
	lo := max(0, n-len(Marker)+1)
	hi := min(len(s), n+len(Marker)-1)
	if lo >= hi {
		return n
	}
	if i := strings.Index(s[lo:hi], Marker); i >= 0 && lo+i < n {
		return lo + i
	}
	return n
}
