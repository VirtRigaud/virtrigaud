# Contributing to VirtRigaud

Thank you for your interest in contributing to VirtRigaud. This guide covers
how to set up a development environment, how to build and test changes, and
how pull requests are reviewed. How the project makes decisions and how
contributors become reviewers and maintainers is described in
[GOVERNANCE.md](GOVERNANCE.md).

All participants are expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Ways to contribute

- **Report a bug or request a feature** through
  [GitHub issues](https://github.com/VirtRigaud/virtrigaud/issues/new/choose).
  The issue forms ask for the information the maintainers need.
- **Report a security vulnerability privately**, never in a public issue. See
  [SECURITY.md](SECURITY.md).
- **Improve the documentation.** The in-tree references live in
  [`docs/`](docs/README.md); user guides live in the website repository (see
  [Documentation changes](#documentation-changes)).
- **Fix a bug or implement a feature.** For anything larger than a small fix,
  open an issue first so the approach can be agreed before you invest time.
- **Review pull requests.** Reviews from contributors are welcome on any pull
  request.
- **Write a provider** for another hypervisor. See
  [docs/provider-development.md](docs/provider-development.md).

If you are new to the project, issues labelled
[`good first issue`](https://github.com/VirtRigaud/virtrigaud/labels/good%20first%20issue)
or [`help wanted`](https://github.com/VirtRigaud/virtrigaud/labels/help%20wanted),
when there are any, are a good place to start. Usage questions are covered in
[SUPPORT.md](SUPPORT.md).

## Project architecture

Start with [docs/architecture.md](docs/architecture.md) for the components and
how they interact, then the [Architecture Decision Records](docs/adr/README.md)
for the decisions that bind the codebase. The repository layout:

| Path | Contents |
|------|----------|
| `api/infra.virtrigaud.io/` | Go types of the custom resources: the single source of truth for the CRDs |
| `cmd/` | Binaries: the manager, the providers, the CLIs |
| `internal/controller/` | The reconcilers |
| `internal/providers/` | The in-tree provider implementations (vSphere, libvirt, Proxmox, mock, clustered) |
| `internal/transport/grpc/` | The manager's gRPC client to providers |
| `proto/` | Separate Go module: the provider gRPC contract and its generated code |
| `sdk/` | Separate Go module: the SDK for provider authors |
| `charts/virtrigaud/` | The Helm chart |
| `config/` | Kustomize manifests and the generated CRDs |
| `docs/` | In-tree references and ADRs |
| `examples/` | Example manifests |
| `test/` | Integration, end-to-end, conformance and performance tests |
| `hack/` | Development and CI scripts |

## Development setup

### Prerequisites

- Go, at the version in [`go.mod`](go.mod)
- Docker (for images, kind and the end-to-end tests)
- A Kubernetes cluster for running locally: [kind](https://kind.sigs.k8s.io/) is
  what the development scripts use
- kubectl
- Helm 3
- make

### Clone and build

```bash
git clone https://github.com/VirtRigaud/virtrigaud.git
cd virtrigaud

# Build once; the Makefile downloads the tools it needs (controller-gen,
# golangci-lint, buf, setup-envtest) into ./bin, each by the target that uses it
make build

# Install pre-commit hooks (optional)
pip install pre-commit
pre-commit install
```

`make help` lists every target with a short description.

### Running locally

```bash
# Build the images and deploy to a local kind cluster
make dev-deploy

# Rebuild and restart after code changes
make dev-reload

# Watch for changes and reload automatically
make dev-watch

# Status and logs
make dev-status
make dev-logs

# Remove the deployment
make dev-cleanup
```

`make run` runs the manager against the cluster in your current kubeconfig
from your workstation, after `make install` has installed the CRDs.

## Making changes

### API changes

The Go types in `api/infra.virtrigaud.io/` are the single source of truth for
the CRDs. Never edit the generated files (`config/crd/bases/`,
`zz_generated.deepcopy.go`) by hand.

```bash
# After editing api/infra.virtrigaud.io/v1beta1/*_types.go
make generate        # DeepCopy code
make gen-crds        # regenerates config/crd/bases/ (committed)
make gen-helm-crds   # regenerates charts/virtrigaud/crds/ (gitignored)
```

`config/crd/bases/` is checked into git. `charts/virtrigaud/crds/` is
gitignored and generated at package time: `release.yml` runs
`make gen-helm-crds` immediately before `helm package`.

> **Installing the chart from a checkout.** A fresh checkout has an empty
> `charts/virtrigaud/crds/` (only `.gitkeep`). If you `helm install` or
> `helm upgrade` straight from `charts/virtrigaud` without regenerating first,
> the chart ships no CRDs, or stale ones. On upgrade the `crd-upgrade-job` hook
> server-side applies whatever CRDs were packaged, so a stale set prunes fields
> from the live CRDs. Always run `make gen-helm-crds` first, or use
> `make helm-template`, `make helm-package` or `make helm-lint`, which
> regenerate for you.

The *Verify Generated Files* CI job runs `make verify-helm-crds`, which
regenerates both trees and checks that they match. Upgrading CRDs on an
existing installation needs a new chart release or
`kubectl apply -f config/crd/bases` (the chart's `crds/` directory is
install-only).

API changes must follow [docs/compatibility.md](docs/compatibility.md).
Incompatible changes need an ADR first.

### Provider contract changes

The provider gRPC contract is defined in `proto/`. After editing a `.proto`
file:

```bash
make proto           # regenerate the Go code with buf
make proto-lint      # buf lint
make proto-breaking  # buf breaking-change check against main
```

A new RPC must be implemented, or answered with `Unimplemented` and declared
through the capabilities mechanism, by every in-tree provider. Contract
compatibility rules are in [docs/compatibility.md](docs/compatibility.md).

### Code style

- Format with `make fmt` and lint with `make lint` (golangci-lint, configured
  in [`.golangci.yml`](.golangci.yml)).
- Wrap errors with context, take `context.Context` as the first parameter of
  any I/O function, and log through the structured logger.
- Add GoDoc to exported identifiers.
- Never log, store or expose credentials, including in resource status,
  events or error messages.
- YAML uses two-space indentation and is checked by `yamllint`
  ([`.yamllint`](.yamllint)).

## Testing

```bash
# Unit tests (downloads the envtest binaries on first run; writes cover.out)
make test

# Vet and test a development build (-tags virtrigaud_dev) with the race
# detector (hack/test-dev.sh). Needs helm
make test-dev

# CI runs the same in parts (hack/test-dev.sh); hack/shard-tests.py splits the
# controller package so that every test and Ginkgo spec runs in exactly one shard:
#   TEST_DEV_SCOPE=rest make test-dev                            every package but the controller's
#   TEST_DEV_SCOPE=controller TEST_DEV_SHARD=2/4 make test-dev   shard 2 of 4 of the controller package
# To prove the shards cover every controller test and spec exactly once:
#   hack/shard-tests.py check ./internal/controller 4 -tags virtrigaud_dev

# Integration tests under test/integration/ (no cluster needed)
make test-integration

# End-to-end tests (needs kind; run against an isolated cluster)
make test-e2e

# One package or one provider
go test ./internal/controller/...
go test ./internal/providers/vsphere/...
```

### Provider conformance tests

```bash
# A clustered Provider's gRPC contract (host routing, owner checks,
# HOST_UNAVAILABLE, task references, ListVMs): no cluster or hypervisor needed;
# also part of make test
make test-conformance-clustered
```

A new clustered Provider reuses that suite by writing an adapter; see
[`test/conformance/README.md`](test/conformance/README.md). The `vcts` tool
validates conformance specifications and runs the conformance profiles
against a provider; see [docs/cli-tools.md](docs/cli-tools.md#vcts).

### Validating locally before a pull request

```bash
make ci                       # tests, lint, proto lint, generation, CRDs, vet
make verify-project           # project documentation and metadata checks
make gosec                    # security scan of the Go code
./hack/test-ci-locally.sh     # a fuller local run of the CI workflow
./hack/test-helm-locally.sh   # install the chart into a kind cluster
```

CI fails on every `gosec` finding. Fix it, or accept it with a
`// #nosec Gxxx -- reason` comment on the line it names; the reason must say
why the code is safe there. Dismissing the alert on GitHub is not enough.

## Documentation changes

- In-tree references (`docs/`, `README.md`, the files in the repository root)
  are changed in this repository, in the same pull request as the code they
  describe.
- The user guides published at [virtrigaud.io](https://virtrigaud.io/) are
  maintained in the website repository,
  [projectbeskar/virtrigaud-website](https://github.com/projectbeskar/virtrigaud-website).
- Verify every command, flag and field you document against the code, and
  check that links resolve (`make verify-project` checks the links between
  Markdown files in this repository).
- User-visible changes need a [CHANGELOG.md](CHANGELOG.md) entry.

## Commits

### Commit messages

Use the [Conventional Commits](https://www.conventionalcommits.org/) form that
the history follows:

```
<type>(<scope>): <description>

[optional body]

[optional footer(s)]
```

Types: `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `chore`, `ci`,
`build`. Examples:

```
feat(vsphere): add graceful shutdown support
fix(crd): resolve powerState validation conflict
docs(upgrade): add CRD synchronization guide
```

### Developer Certificate of Origin

VirtRigaud uses the [Developer Certificate of Origin](https://developercertificate.org/)
(DCO). By adding a `Signed-off-by` line to a commit you certify that you wrote
the change or otherwise have the right to submit it under the project's
licence, the Apache License 2.0. The project does not use a contributor
licence agreement.

Sign off each commit with `-s`:

```bash
git commit -s -m "fix(libvirt): ..."
```

This adds a trailer with the name and email of your Git identity:

```
Signed-off-by: Your Name <you@example.com>
```

The sign-off must match the commit's author: one `Signed-off-by` trailer in
the trailer block at the end of the message must carry the commit's author
email, compared without regard to case. The **DCO** CI check verifies every
commit of a pull request and names any commit that is missing a matching
sign-off, with the author identity it compared against. Merge commits are
skipped, but the commits they bring in are checked. The only exemption is
for Dependabot's own pull requests, which sign off with an address other than
the author address; a bot-like author name exempts nothing. To fix your own
commits:

```bash
# The last commit
git commit --amend --signoff --no-edit

# Every commit of your branch
git rebase --signoff origin/main

git push --force-with-lease
```

Only sign off your own work. Never add a sign-off on behalf of someone else.
You can run the same check locally:

```bash
hack/check-dco.sh origin/main HEAD
```

### Assisted contributions

You may use code completion, generators or AI assistants to prepare a
contribution. The same rules apply as to any other change you submit. You
are responsible for:

- understanding every change in the pull request and being able to explain
  it in review;
- reviewing generated code, tests and documentation as carefully as your own;
- testing the change as described in [Testing](#testing);
- having the right to submit the material under the Apache License 2.0, and
  checking that it does not reproduce third-party code whose licence or
  attribution you cannot carry over;
- keeping any third-party copyright or licence notice that applies to the
  material;
- not including confidential information, credentials or data you are not
  allowed to share, in the change or in the tool's input.

Your `Signed-off-by` certifies the contribution under the DCO whichever tools
you used. Say in the pull request description when a substantial part of the
change was generated, so reviewers know where to look closely. You do not
need to share prompts or tool transcripts. Only a person can sign off: a
tool cannot certify the DCO on your behalf.

## Pull requests

1. Fork the repository and create a branch from `main`.
2. Make your change, with tests and documentation.
3. Run the relevant local checks (see above).
4. Open a pull request and complete the template.
5. Respond to review comments. Push follow-up commits rather than force
   pushing during review, so that reviewers can see what changed.

Two checks decide whether CI passed: **CI Summary**, which passes only when
every job of the CI workflow succeeded or was skipped by its own condition,
and **DCO**. The individual jobs show where a failure is.

### What reviewers look for

- The change does what the pull request says, and no more.
- Tests cover the new behaviour and the failure paths.
- The generated files are current (`make generate gen-crds`, `make proto`).
- Documentation and the changelog are updated for user-visible changes.
- The change keeps API, provider contract and chart compatibility, or
  documents the break and the upgrade path.
- Credentials and other sensitive data are not logged, stored in status or
  exposed in events.
- Every commit is signed off.

Pull requests are merged by a maintainer once CI passes and review comments
are resolved. How reviews work while the project has a single maintainer is
described in [GOVERNANCE.md](GOVERNANCE.md#changes-made-while-the-project-has-one-maintainer).
The maintainers aim to respond to pull requests, but response times are
best effort.

## Proposing features and architecture changes

- **Features:** open a feature request issue describing the problem, the use
  case and the hypervisors it concerns.
- **Significant design changes:** open an architecture proposal issue, then
  an [ADR](docs/adr/README.md) in a pull request with status **Proposed**.
  This applies to new CRDs, incompatible API or contract changes, new
  provider categories and cross-cutting changes such as transport or
  security models.
- **New providers:** see [docs/provider-development.md](docs/provider-development.md),
  and open a provider request issue to discuss whether the provider belongs
  in this repository or in its own.

## Contributor progression

Contributors who take part regularly, in code, reviews, documentation,
testing or support, may be invited to become reviewers and later
maintainers. The criteria and the process are in
[GOVERNANCE.md](GOVERNANCE.md#maintainer-lifecycle).

## Releases

Releases are made by maintainers. The procedure is in
[RELEASING.md](RELEASING.md).

## Common issues

### CRD generation

```bash
make gen-crds        # config/crd/bases/
make gen-helm-crds   # charts/virtrigaud/crds/ (do not commit)
```

### Test failures

```bash
go test -v ./internal/controller/...
```

`make test` downloads the envtest binaries into `bin/k8s/`; delete that
directory to fetch them again.

### Development environment

```bash
make dev-cleanup
make dev-deploy
kubectl logs -n virtrigaud-system deployment/virtrigaud-manager
```

## Recognition

Contributions are recorded in the Git history, in the
[CHANGELOG.md](CHANGELOG.md) entries for the changes they made, and in the
GitHub contributor graph.
