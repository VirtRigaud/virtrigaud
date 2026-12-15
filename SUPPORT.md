# Support

VirtRigaud is maintained by volunteers. Support is provided on a best-effort
basis through the channels below; there is no guaranteed response time and no
commercial support offered by the project.

## Where to go

| You want to | Use |
|-------------|-----|
| Report a bug | A [bug report](https://github.com/VirtRigaud/virtrigaud/issues/new?template=bug_report.yml) |
| Report a problem specific to one provider (vSphere, libvirt, Proxmox VE, clustered) | A bug report, with the provider and the hypervisor version filled in |
| Ask for a feature or discuss an idea | A [feature request](https://github.com/VirtRigaud/virtrigaud/issues/new?template=feature_request.yml) |
| Ask for support of another hypervisor | A [provider request](https://github.com/VirtRigaud/virtrigaud/issues/new?template=provider_request.yml) |
| Propose a significant design change | An [architecture proposal](https://github.com/VirtRigaud/virtrigaud/issues/new?template=architecture_proposal.yml), then an [ADR](docs/adr/README.md) |
| Report a documentation problem | A [documentation issue](https://github.com/VirtRigaud/virtrigaud/issues/new?template=documentation.yml) |
| Ask a usage question | A [question](https://github.com/VirtRigaud/virtrigaud/issues/new?template=question.yml) |
| Report a security vulnerability | **Not a public issue.** Follow [SECURITY.md](SECURITY.md) |
| Report a Code of Conduct concern | Follow [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md#reporting) |

## Before you ask

- Read the documentation at [virtrigaud.io](https://virtrigaud.io/) and the
  in-tree references in [`docs/`](docs/README.md), in particular
  [docs/upgrading.md](docs/upgrading.md) when a problem appeared after an
  upgrade.
- Search the [existing issues](https://github.com/VirtRigaud/virtrigaud/issues?q=is%3Aissue),
  including closed ones.
- Check the conditions on the affected resources
  (`kubectl describe virtualmachine <name>`, `kubectl get provider -o yaml`)
  and the logs of the manager and the provider.

## What to include, and what not to

Include the VirtRigaud version, the Kubernetes version, the provider and the
hypervisor version, how VirtRigaud was installed, the resource conditions and
the relevant log lines.

Do **not** post credentials, tokens, private keys, kubeconfigs, certificates,
Secret contents, internal hostnames or IP addresses, or customer data. Redact
them from manifests and logs before you post. If a problem cannot be described
without such information, say so in the issue and a maintainer will suggest a
way forward.

## Supported versions

Which releases receive fixes is described in
[docs/compatibility.md](docs/compatibility.md#supported-releases).
