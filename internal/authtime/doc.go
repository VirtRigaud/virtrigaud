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

// Package authtime is the manager's authenticated time client: Roughtime
// (IETF draft-08 and draft-11 framing) against configured servers whose
// long-term Ed25519 keys are pinned trust anchors.
//
// Every reply is verified under its pinned key for a fresh nonce (the
// github.com/cloudflare/roughtime protocol package does the parsing and
// the signature and Merkle checks; this package adds no cryptography), and
// kept as Evidence that anyone holding the key can verify again. A Clock
// samples the reset sources as one chain (each request's nonce is derived
// from the previous reply, so the replies' order is provable), requires a
// quorum of independent sources whose readings overlap, refuses an
// agreement before its persisted floor, and persists the raised floor
// before the agreement is used. Between agreements it extrapolates the last
// one on the monotonic clock, widened by a drift bound, for at most a
// configured offline duration; past it, authenticated time is unavailable
// and whatever needs it fails closed. Proof sources are queried one at a
// time with a nonce bound to a host's time challenge, and their replies
// are relayed to the host, which verifies them itself.
//
// Independence is an administrator's assertion (each source names its
// operator); the package refuses sources that share a key, an address or
// an operator, and a sample in which two sources answer from one network
// address. It cannot tell two servers of one operator apart from two
// operators' servers when the configuration says otherwise.
//
// See docs/authenticated-time.md.
package authtime
