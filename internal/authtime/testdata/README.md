# Roughtime test vectors

`roughtime_ietf_draft08_001.json` and `roughtime_ietf_draft11_010.json` are copied
unchanged from the `protocol/testdata` directory of `github.com/cloudflare/roughtime`
at pseudo-version `v0.0.0-20260428204837-75645289794c`, licensed under the Apache
License, Version 2.0 (Copyright Cloudflare, Inc.). Each holds a root key seed, an online
key seed, one batch of recorded requests and the server's recorded replies, whose
delegation window is Unix time 0 to 100.
