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
// Text is deterministic: the same input always gives the same output. It is
// idempotent, Text(Text(s)) == Text(s), whenever Text(s) is at most MaxInput
// bytes long (a longer output is windowed again).
// It replaces each secret with Marker and keeps everything else (the error's
// kind, the names of steps, files and hosts, exit codes) so that the text
// stays useful for diagnosis.
//
// Its cost is linear in its input (each rule is one regular-expression pass
// or one scan that never re-reads a value), and it caps its input at
// MaxInput bytes itself. A
// caller that bounds the text to n bytes redacts Window(s, 4*n) (or uses
// Bound), so that a large text costs a bounded scan, a secret that starts
// within the bound is seen whole, and a secret that crosses the window's edge
// is dropped rather than cut; it then cuts at a point SafeCut chose, so that
// a cut never splits a marker.
package redact

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Marker replaces every secret Text removes, and the tail Window drops.
const Marker = "[REDACTED]"

// MaxInput caps the text Text redacts: a longer text is first cut to its
// Window of MaxInput bytes, so that no caller can make Text scan an
// unbounded input.
const MaxInput = 64 << 10

// WindowFactor is how much more of a text than its final bound a caller
// redacts (Bound): a secret that starts within the bound is seen whole unless
// it is longer than (WindowFactor-1) times the bound.
const WindowFactor = 4

// maxKey bounds the key a pair is looked for under.
const maxKey = 128

// maxPad bounds the blanks around a pair's separator.
const maxPad = 8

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
	// cookieHeader is a Cookie or Set-Cookie header in its "Name: value"
	// form, with its value up to the end of the line or a closing quote.
	cookieHeader = regexp.MustCompile(`(?i)\b((?:set-)?cookie"?[ \t]*:[ \t]*"?)[^\r\n"]*`)
	// xHeader is an X- header whose name says it carries a credential, in
	// its "Name: value" form, with its quoted value or the first token of
	// its value.
	xHeader = regexp.MustCompile(`(?i)\b(x-[a-z0-9-]*(?:token|api-?key|auth|secret|signature|credential)[a-z0-9-]*"?[ \t]*:[ \t]*)(?:"[^"\r\n]*"?|[^\s"]+)`)
	// bearer is a bearer credential outside a header.
	bearer = regexp.MustCompile(`(?i)\b(bearer)[ \t]+[A-Za-z0-9\-._~+/]{8,}=*`)
	// urlUserinfo is the userinfo of a URL: everything between "://" and
	// the last '@' of the authority.
	urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^\s/?#@]*(?:@[^\s/?#@]*)*@`)
	// jwt is a JSON Web Token (a JWS in compact form), also one cut in its
	// payload or before its signature.
	jwt = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{4,}\.eyJ[A-Za-z0-9_\-]*(?:\.[A-Za-z0-9_\-]*)?`)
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
	"secretkey", "privatekey", "credential", "credentials", "signature", "authorization",
}

// strongWords are the components that name a secret even in prose: a key
// followed by ": " in the middle of a line ("password: hunter2") is a pair
// only when it has one of them (or ends with one), so that "parse token:
// unexpected end of input" is kept.
var strongWords = map[string]bool{
	"password": true, "passwd": true, "passphrase": true, "secret": true, "apikey": true,
	"accesskey": true, "secretkey": true, "privatekey": true,
}

// strongSuffixes are the suffixes of strongWords' keys written without
// separators (clientSecret, PGPASSWORD).
var strongSuffixes = []string{"password", "passwd", "passphrase", "secret", "apikey", "accesskey", "secretkey", "privatekey"}

// keyParts splits a lower-case key into its components and its flat form.
func keyParts(key string) ([]string, string) {
	k := strings.ToLower(strings.TrimLeft(key, "-"))
	parts := strings.FieldsFunc(k, func(r rune) bool { return r == '_' || r == '-' || r == '.' })
	return parts, strings.Join(parts, "")
}

// matchKey reports whether one of key's components is in words or its flat
// form ends with one of suffixes.
func matchKey(key string, words map[string]bool, suffixes []string) bool {
	parts, flat := keyParts(key)
	for _, p := range parts {
		if words[p] {
			return true
		}
	}
	for _, s := range suffixes {
		if strings.HasSuffix(flat, s) {
			return true
		}
	}
	return false
}

// sensitiveKey reports whether key names a secret.
func sensitiveKey(key string) bool { return matchKey(key, sensitiveWords, sensitiveSuffixes) }

// strongKey reports whether key names a secret even in prose.
func strongKey(key string) bool { return matchKey(key, strongWords, strongSuffixes) }

// authorizationKey reports whether key is an Authorization header's name
// (Authorization, Proxy-Authorization, HTTP_AUTHORIZATION).
func authorizationKey(key string) bool {
	_, flat := keyParts(key)
	return strings.HasSuffix(flat, "authorization")
}

// authSchemes are the HTTP authentication schemes an Authorization value
// starts with; the scheme is kept, its credential is not.
var authSchemes = map[string]bool{
	"basic": true, "bearer": true, "digest": true, "negotiate": true, "ntlm": true,
	"token": true, "apikey": true, "sharedkey": true, "aws4-hmac-sha256": true, "hoba": true, "mutual": true,
}

// isKeyByte reports whether c may be part of a pair's key.
func isKeyByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
}

// isCredentialByte reports whether c may be part of a bare credential.
func isCredentialByte(c byte) bool {
	return isKeyByte(c) || c == '~' || c == '+' || c == '/' || c == '='
}

// isLetter reports whether c is an ASCII letter.
func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// isBlank reports whether c is a space or a tab.
func isBlank(c byte) bool { return c == ' ' || c == '\t' }

// isSpace reports whether c is ASCII white space.
func isSpace(c byte) bool { return isBlank(c) || c == '\n' || c == '\r' || c == '\v' || c == '\f' }

// keyBefore returns the start of the key that ends at end (exclusive): the
// run of key bytes before it, at most maxKey long. It is end when there is
// none.
func keyBefore(s string, end int) int {
	start := end
	for start > 0 && end-start < maxKey && isKeyByte(s[start-1]) {
		start--
	}
	return start
}

// pairForm is how a pair's key and value are written.
type pairForm int

const (
	// formEquals is key=value (also key = value): a query, an
	// environment, a command line, an INI file.
	formEquals pairForm = iota
	// formQuoted is "key": value or 'key': value (also \"key\": in a
	// quoted text): JSON.
	formQuoted
	// formTight is key:value with nothing between: a Go map ("%v" of a
	// map, a url.Values or an http.Header).
	formTight
	// formLine is key: value at the start of a line: YAML.
	formLine
	// formProse is key: value in the middle of a line.
	formProse
	// formFlag is --key value: a command line.
	formFlag
)

// weakWords are the sensitiveWords that are also ordinary words ("sig:
// verified", "pass: 2 of 3", "session: closed"): they name a secret in a
// key=value pair, a JSON key, a Go map or a flag; at the start of a line
// only when the value looks like a credential (rawCredential).
var weakWords = map[string]bool{"sig": true, "pass": true, "session": true, "cookie": true}

// lineWords are the sensitiveWords that name a secret as a YAML key.
var lineWords = func() map[string]bool {
	w := map[string]bool{}
	for k := range sensitiveWords {
		if !weakWords[k] {
			w[k] = true
		}
	}
	return w
}()

// sensitiveFor reports whether key names a secret in form: in prose only a
// strong key does (redactPairs further requires a credential-like value of
// a weak key at the start of a line, weakAtLineStart).
func sensitiveFor(key string, form pairForm) bool {
	switch form {
	case formProse:
		return strongKey(key) || authorizationKey(key)
	case formLine:
		return sensitiveKey(key)
	}
	return sensitiveKey(key)
}

// weakAtLineStart reports whether key names a secret at the start of a line
// only when its value looks like a credential.
func weakAtLineStart(key string) bool { return !matchKey(key, lineWords, sensitiveSuffixes) }

// quotedEnd returns the end (exclusive) of the quoted value at s[i:], which
// starts with its opening quote: a backslash-escaped quote ("\"") opens a
// value that the next escaped quote closes; a plain quote one that the next
// unescaped same quote closes. A value whose quote is not closed runs to the
// end of the line.
func quotedEnd(s string, i int) int {
	if s[i] == '\\' {
		q := s[i+1]
		for j := i + 2; j+1 < len(s); j++ {
			if s[j] == '\n' || s[j] == '\r' {
				return j
			}
			if s[j] == '\\' && s[j+1] == q {
				return j + 2
			}
		}
		return lineEnd(s, i)
	}
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case q:
			return j + 1
		case '\n', '\r':
			return j
		}
	}
	return len(s)
}

// lineEnd returns the end of the line s[i:] is on.
func lineEnd(s string, i int) int {
	if j := strings.IndexAny(s[i:], "\r\n"); j >= 0 {
		return i + j
	}
	return len(s)
}

// tokenEnd returns the end of the unquoted value token at s[i:]: the first
// white space, or the '&' that separates a URL query's parameters. Every
// other byte (';', ',', '(', ']', a quote) is part of the token: a secret
// may hold it, and a value cut short would leak its tail.
func tokenEnd(s string, i int) int {
	for j := i; j < len(s); j++ {
		if isSpace(s[j]) || s[j] == '&' {
			return j
		}
	}
	return len(s)
}

// opensQuote reports whether a quoted value starts at s[i:].
func opensQuote(s string, i int) bool {
	return s[i] == '"' || s[i] == '\'' || s[i] == '`' || s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\'')
}

// valueSpan returns the span of the value at s[i:] (a quoted value, a
// bracketed one or a token) and whether it is quoted or bracketed.
func valueSpan(s string, i int) (end int, wrapped bool) {
	switch {
	case opensQuote(s, i):
		return quotedEnd(s, i), true
	case s[i] == '[':
		if j := strings.IndexAny(s[i:], "]\r\n"); j >= 0 && s[i+j] == ']' {
			return i + j + 1, true
		}
		return lineEnd(s, i), true
	}
	return tokenEnd(s, i), false
}

// redactValue returns the replacement of the value of key at s[i:] written
// in form, and the value's end; ok is false when the value is to be kept
// (empty, already redacted, or prose).
func redactValue(s string, i int, key string, form pairForm) (repl string, end int, ok bool) {
	if i >= len(s) || isSpace(s[i]) || strings.HasPrefix(s[i:], Marker) {
		return "", i, false
	}
	end, wrapped := valueSpan(s, i)
	if wrapped && redactedAlready(s[i:end], key) {
		return "", end, false
	}
	if k := strings.Index(s[i:end], Marker); k >= 0 {
		// An unclosed quoted or bracketed value ran into a marker an
		// earlier pass (or Window) put later on the line: the value ends
		// before it, at the white space before the marker's token, or at
		// the marker itself.
		end = i + k
		if w := strings.LastIndexAny(s[i:end], " \t"); w >= 0 {
			end = i + w
		}
		for end > i && isBlank(s[end-1]) {
			end--
		}
		if end == i {
			return "", i + k, false
		}
	}
	if !authorizationKey(key) {
		if s[i] == '[' {
			return "[" + Marker + "]", end, true
		}
		return Marker, end, true
	}
	// An Authorization value keeps its scheme: "Basic cred", "[Basic
	// cred]", "\"Basic cred\"". A bracketed or quoted value is a credential
	// whatever it holds; a bare one in prose only when it has a scheme or
	// looks like a credential.
	open, close := "", ""
	inner := s[i:end]
	if wrapped {
		w := 1
		if s[i] == '\\' {
			w = 2
		}
		open = s[i : i+w]
		inner = s[i+w : end]
		want := open
		if open == "[" {
			want = "]"
		}
		if strings.HasSuffix(inner, want) {
			close, inner = want, inner[:len(inner)-len(want)]
		}
	} else if scheme, ok := schemeAt(s, i); ok {
		// Scheme and credential are two tokens: keep the first, redact
		// the second.
		credStart := i + len(scheme) + 1
		for credStart < len(s) && isBlank(s[credStart]) {
			credStart++
		}
		if credStart >= len(s) || isSpace(s[credStart]) || strings.HasPrefix(s[credStart:], Marker) {
			return "", credStart, false
		}
		credEnd, _ := valueSpan(s, credStart)
		return s[i:credStart] + Marker, credEnd, true
	}
	if scheme, _, ok := strings.Cut(inner, " "); ok && authSchemes[strings.ToLower(scheme)] {
		return open + scheme + " " + Marker + close, end, true
	}
	if !wrapped && (form == formProse || form == formLine) && !rawCredential(inner) {
		return "", end, false
	}
	return open + Marker + close, end, true
}

// redactedAlready reports whether the quoted or bracketed value v is one
// Text wrote: its content starts with Marker, or, for an Authorization
// value, with a scheme followed by Marker. A marker later in a value was put
// there by another rule, and the value before it is still redacted.
func redactedAlready(v, key string) bool {
	w := 1
	if v[0] == '\\' {
		w = 2
	}
	inner := v[min(w, len(v)):]
	if strings.HasPrefix(inner, Marker) {
		return true
	}
	if !authorizationKey(key) {
		return false
	}
	scheme, rest, ok := strings.Cut(inner, " ")
	return ok && authSchemes[strings.ToLower(scheme)] && strings.HasPrefix(rest, Marker)
}

// schemeAt returns the authentication scheme that starts at s[i:] and is
// followed by a blank.
func schemeAt(s string, i int) (string, bool) {
	j := i
	for j < len(s) && !isSpace(s[j]) && j-i < 32 {
		j++
	}
	if j >= len(s) || !isBlank(s[j]) {
		return "", false
	}
	return s[i:j], authSchemes[strings.ToLower(s[i:j])]
}

// rawCredential reports whether v is a bare credential: at least 16 token
// characters.
func rawCredential(v string) bool {
	if len(v) < 16 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !isCredentialByte(c) {
			return false
		}
	}
	return true
}

// proseCredential reports whether v, the value of a weak key in prose,
// looks like a credential: a bare credential (rawCredential) with a digit,
// which a long ordinary word does not have.
func proseCredential(v string) bool {
	return rawCredential(v) && strings.ContainsAny(v, "0123456789")
}

// atLineStart reports whether only blanks and list dashes are between the
// start of the line and s[i].
func atLineStart(s string, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch s[j] {
		case '\n', '\r':
			return true
		case ' ', '\t', '-':
		default:
			return false
		}
	}
	return true
}

// keyBoundary reports whether a key may start at s[start]: at the start of
// the text or after a byte that is not part of a word.
func keyBoundary(s string, start int) bool {
	if start == 0 {
		return true
	}
	c := s[start-1]
	return !isKeyByte(c) && c != ':' && c != '/'
}

// pairAt looks for a pair whose separator is at s[i] ('=' or ':') or whose
// flag starts at s[i] ('-'). It returns the key, the form and where the
// value starts; ok is false when there is none.
func pairAt(s string, i int) (key string, form pairForm, vStart int, ok bool) {
	switch s[i] {
	case '=':
		end := i
		for p := 0; end > 0 && p < maxPad && isBlank(s[end-1]); p++ {
			end--
		}
		start := keyBefore(s, end)
		if start == end {
			return "", 0, 0, false
		}
		v := i + 1
		for p := 0; v < len(s) && p < maxPad && isBlank(s[v]); p++ {
			v++
		}
		return s[start:end], formEquals, v, true
	case ':':
		end := i
		quoted := false
		if end > 0 && (s[end-1] == '"' || s[end-1] == '\'') {
			quoted = true
			end--
		}
		if quoted && end > 0 && s[end-1] == '\\' {
			end--
		}
		start := keyBefore(s, end)
		if start == end || !keyBoundary(s, start) {
			return "", 0, 0, false
		}
		if quoted {
			q := start - 1
			if q < 0 || (s[q] != '"' && s[q] != '\'') {
				return "", 0, 0, false
			}
		}
		v := i + 1
		pad := 0
		for ; v < len(s) && pad < maxPad && isBlank(s[v]); pad++ {
			v++
		}
		switch {
		case quoted:
			return s[start:end], formQuoted, v, true
		case atLineStart(s, start) && pad > 0:
			return s[start:end], formLine, v, true
		case pad == 0:
			return s[start:end], formTight, v, true
		default:
			return s[start:end], formProse, v, true
		}
	case '-':
		if i > 0 && !isSpace(s[i-1]) && s[i-1] != '"' && s[i-1] != '\'' && s[i-1] != '=' {
			return "", 0, 0, false
		}
		j := i + 1
		if j < len(s) && s[j] == '-' {
			j++
		}
		if j >= len(s) || !isLetter(s[j]) {
			return "", 0, 0, false
		}
		end := j
		for end < len(s) && end-j < maxKey && (isKeyByte(s[end]) && s[end] != '.') {
			end++
		}
		if end >= len(s) || !isBlank(s[end]) {
			return "", 0, 0, false
		}
		v := end
		for p := 0; v < len(s) && p < maxPad && isBlank(s[v]); p++ {
			v++
		}
		return s[i:end], formFlag, v, true
	}
	return "", 0, 0, false
}

// redactPairs replaces the value of every sensitive pair with Marker: a
// key=value pair (a URL query, an environment, a command line, an INI line),
// a JSON "key": value, a Go map's key:value, a YAML key: value, a key: value
// in prose for a strong key, and a --flag value. An Authorization value
// keeps its scheme. It makes one pass over s: each separator looks back at
// most maxKey bytes for its key, and the pass resumes after every value it
// scanned, redacted or kept, so its cost is linear in len(s).
func redactPairs(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '=' && c != ':' && c != '-' {
			continue
		}
		key, form, vStart, ok := pairAt(s, i)
		if !ok {
			continue
		}
		switch {
		case form == formProse && !sensitiveFor(key, form):
			// A weak key in prose ("api token: ghp_…") only before a
			// credential-like value: long, with a digit.
			if !sensitiveKey(key) || !proseCredential(s[vStart:tokenEnd(s, vStart)]) {
				continue
			}
		case !sensitiveFor(key, form):
			continue
		case form == formLine && weakAtLineStart(key) && !rawCredential(s[vStart:tokenEnd(s, vStart)]):
			continue
		}
		repl, vEnd, ok := redactValue(s, vStart, key, form)
		if !ok {
			// The value kept is not scanned again.
			i = max(i, vEnd-1)
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:vStart])
		b.WriteString(repl)
		last = vEnd
		i = vEnd - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// Window returns s when it is at most n bytes long. Otherwise it returns the
// start of s, up to byte n-len(Marker)-1, followed by a space and Marker
// (which says that the rest was dropped). The token the cut would split is
// dropped whole, back to the white space before it, so that a secret that
// crosses the edge (a URL's userinfo cut before its '@') is never kept in
// part; only a token longer than n/2 is cut instead (at a rune boundary,
// dropping a URL authority the cut left unfinished), so that a long run
// without white space keeps its start.
func Window(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := max(n-len(Marker)-1, 0)
	i := cut
	for i > 0 && !isSpace(s[i-1]) {
		i--
	}
	if cut-i > n/2 {
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		i = cut - len(unfinishedAuthority(s[i:cut]))
	}
	for i > 0 && isSpace(s[i-1]) {
		i--
	}
	if i == 0 {
		return Marker
	}
	return s[:i] + " " + Marker
}

// unfinishedAuthority returns the end of tok that is the authority of a URL
// the cut left unfinished (after the last "://", with no '/', '?' or '#'
// after it): it may hold userinfo whose '@' was cut off, so Window drops it.
// It is "" when tok holds no such authority.
func unfinishedAuthority(tok string) string {
	j := strings.LastIndex(tok, "://")
	if j < 0 {
		return ""
	}
	rest := tok[j+len("://"):]
	if strings.ContainsAny(rest, "/?#") {
		return ""
	}
	return rest
}

// Text returns s with every secret it recognises replaced by Marker: PEM
// blocks; cloud-init user-data bodies (#cloud-config, a boothook, a script)
// to the end of the text; the values of Cookie and credential-carrying X-
// headers; bearer credentials; URL userinfo; the values of sensitive pairs
// (password, secret, token, api and access keys, credential, signature, sig,
// auth, session) written as key=value (a URL's query, an environment, a
// command line, an INI line), as JSON, as a Go map, as YAML, in prose (for a
// password, a secret or a key) or as --flag value, an Authorization value
// keeping its scheme; JSON Web Tokens; and AWS access key ids. Everything
// else is kept as it is, including control characters, which a caller that
// needs one printable line replaces afterwards.
//
// A text longer than MaxInput is first cut to Window(s, MaxInput).
func Text(s string) string {
	if s == "" {
		return s
	}
	s = Window(s, MaxInput)
	if strings.Contains(s, "-----BEGIN ") {
		s = pemBlock.ReplaceAllLiteralString(s, Marker)
	}
	if strings.Contains(s, "#") {
		s = userDataBody.ReplaceAllLiteralString(s, Marker)
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "cookie") {
		s = cookieHeader.ReplaceAllString(s, "${1}"+Marker)
	}
	if strings.Contains(lower, "x-") {
		s = xHeader.ReplaceAllStringFunc(s, func(m string) string {
			sub := xHeader.FindStringSubmatch(m)
			if strings.HasPrefix(m[len(sub[1]):], Marker) {
				return m
			}
			return sub[1] + Marker
		})
	}
	if strings.Contains(lower, "bearer") {
		s = bearer.ReplaceAllString(s, "${1} "+Marker)
	}
	if strings.Contains(s, "://") {
		s = urlUserinfo.ReplaceAllString(s, "${1}"+Marker+"@")
	}
	s = redactPairs(s)
	if strings.Contains(s, "eyJ") {
		s = jwt.ReplaceAllLiteralString(s, Marker)
	}
	if strings.Contains(s, "AKIA") || strings.Contains(s, "ASIA") {
		s = awsKeyID.ReplaceAllLiteralString(s, Marker)
	}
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

// Bound returns s redacted and bounded to n bytes: Text of Window(s,
// WindowFactor*n), then, when that is longer than n, cut at a rune boundary
// and never inside a marker, to leave room for ellipsis, which is appended.
// n must be larger than len(ellipsis).
func Bound(s string, n int, ellipsis string) string {
	s = Text(Window(s, WindowFactor*n))
	if len(s) <= n {
		return s
	}
	cut := n - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:SafeCut(s, cut)] + ellipsis
}
