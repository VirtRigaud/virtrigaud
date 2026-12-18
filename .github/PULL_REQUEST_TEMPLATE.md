## Summary

<!-- What this change does and why. Link the issue it addresses: "Fixes #123". -->

## Type of change

- [ ] Bug fix
- [ ] New feature
- [ ] Documentation
- [ ] Refactoring or tests only
- [ ] CI, build or release

## Checklist

- [ ] Tests cover the change, including failure paths (or explain why not).
- [ ] Documentation and examples are updated for user-visible changes.
- [ ] A `CHANGELOG.md` entry is added for user-visible changes.
- [ ] Generated files are current (`make generate gen-crds`, `make proto`).
- [ ] I have reviewed and tested any generated material in this change; see [Assisted contributions](../CONTRIBUTING.md#assisted-contributions).
- [ ] Every commit is signed off (`git commit -s`); see [CONTRIBUTING.md](../CONTRIBUTING.md#developer-certificate-of-origin).

## Compatibility

- [ ] No change to the Kubernetes API, the provider gRPC contract, the SDK or the Helm chart values.
- [ ] Or: the change is compatible, or the incompatibility, the upgrade path and the ADR are described below.

<!-- Describe API, contract, chart or default-behaviour changes and the upgrade impact. -->

## Providers

<!-- Which providers are affected (vSphere, libvirt, clustered libvirt, Proxmox VE, mock),
     and how each was tested: unit tests, a lab, or not tested. -->

## Security

<!-- Does the change touch credentials, Secrets, RBAC, TLS, admission, or data sent to a
     hypervisor? If so, describe the impact. Do not describe undisclosed vulnerabilities
     here: see SECURITY.md. -->
