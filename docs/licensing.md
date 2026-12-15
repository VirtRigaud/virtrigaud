# Licensing

## Project licence

VirtRigaud is licensed under the [Apache License, Version 2.0](../LICENSE).
Contributions are accepted under the same licence, certified by the Developer
Certificate of Origin sign-off on each commit (see
[CONTRIBUTING.md](../CONTRIBUTING.md#developer-certificate-of-origin)). The
project does not use a contributor licence agreement.

Go source files carry the Apache License 2.0 header from
[`hack/boilerplate.go.txt`](../hack/boilerplate.go.txt). Code generated from
the `.proto` files keeps the header the generators write.

## Go dependencies

The Go modules of this repository (the root module, `sdk/` and `proto/`) are
checked with [go-licenses](https://github.com/google/go-licenses):

```bash
make verify-licenses        # fail on a licence that is not allowed, or unknown
make third-party-licenses   # CSV of every dependency and its licence
```

The *License Check* CI job runs `make verify-licenses` on every push and pull
request. The allowed licences are listed in
[`hack/check-licenses.sh`](../hack/check-licenses.sh):

- Apache-2.0
- BSD-2-Clause
- BSD-3-Clause
- MIT
- ISC

These are the licences of the current dependency tree. A dependency under any
other licence, or one whose licence go-licenses cannot identify, fails the
check. Adding a licence to the list is a maintainer decision, recorded in the
pull request that introduces the dependency.

## Container images and bundled tools

`make verify-licenses` covers Go modules only. The container images also
contain operating system packages from their base images, and some provider
images install additional tools from the distribution, for example
`qemu-utils` in the vSphere provider image and the libvirt client tools in
the libvirt provider image. Those packages keep their own licences, which
include copyleft licences such as the GPL. Changes that add a package or a
binary to an image are reviewed for their licence and distribution
requirements in the pull request that adds them.

The SPDX software bills of materials published with each release list the
packages in each image (see [RELEASING.md](../RELEASING.md#release-artefacts)).

## Third-party notices

Some Apache-2.0 dependencies include a `NOTICE` file. `make
third-party-licenses` lists every dependency with the URL of its licence, as
a starting point for attribution. The release artefacts do not yet include a
collected third-party notices file.

## Documentation and assets

Documentation in this repository is licensed under the Apache License 2.0
with the code. The [Code of Conduct](../CODE_OF_CONDUCT.md) is adapted from
the Contributor Covenant and keeps its Creative Commons Attribution 4.0
licence and attribution.
