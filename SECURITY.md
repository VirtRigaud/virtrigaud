# Security Policy

## Reporting a vulnerability

**Do not report security vulnerabilities in public issues, pull requests or
other public channels.**

Report vulnerabilities privately through GitHub private vulnerability
reporting: open the repository's **Security** tab and choose **Report a
vulnerability**, or go directly to
<https://github.com/VirtRigaud/virtrigaud/security/advisories/new>.
The report is visible only to you and the maintainers.

If that form is not available, open a public issue titled
`Security contact request` that contains **no details** of the problem, and a
maintainer will arrange a private channel with you.

### What to include

- The affected component (manager, a provider, the Helm chart, a CLI, the
  SDK) and the versions or commits you tested.
- The configuration needed to reproduce the problem, such as the provider,
  the hypervisor and the relevant chart values.
- A description of the vulnerability and its impact: what an attacker can do
  and what access they need first.
- Steps to reproduce, or a proof of concept.
- Whether the issue is already known to others or public.

Remove credentials, internal hostnames and addresses, and customer data from
the report. If you need to share such information to demonstrate the issue,
say so and the maintainers will agree how.

## What happens next

1. **Acknowledgement.** A maintainer acknowledges the report in the private
   advisory. Responses are best effort: the project is maintained by
   volunteers and does not commit to fixed response times.
2. **Triage.** The maintainers confirm the issue, assess its severity and
   identify the affected releases. They may ask you for more information.
3. **Fix.** The fix is developed privately, normally in the advisory's
   temporary private fork, and tested before release. You are invited to
   review it.
4. **Release.** The fix is released in a new version of each supported release
   line (see [Supported versions](#supported-versions)).
5. **Disclosure.** The maintainers publish a GitHub security advisory, request
   a CVE identifier where appropriate, and describe the fix in the release
   notes and in the `### Security` section of [CHANGELOG.md](CHANGELOG.md).
   The disclosure date is agreed with the reporter. Reporters are credited in
   the advisory unless they ask not to be.

If a vulnerability is being actively exploited, the maintainers may shorten
this process, as described in
[GOVERNANCE.md](GOVERNANCE.md#security-emergencies).

## Supported versions

Security fixes are made on `main` and released in a new patch release of the
current release line. Which releases are supported, and what that means, is
described in [docs/compatibility.md](docs/compatibility.md#supported-releases).

Features that exist only in development builds (built with the
`virtrigaud_dev` tag) are not part of any release. Reports about them are
welcome and are handled the same way, but they do not lead to a release.

## Scope

In scope: the code in this repository and the artefacts built from it, which
are the container images, the Helm chart, the CLI binaries and the Go
modules.

Out of scope: vulnerabilities in the hypervisors themselves or in third-party
dependencies, unless VirtRigaud's use of them makes the problem exploitable.
Report those to their maintainers; tell us if VirtRigaud needs to react.

## Staying up to date

- Watch the repository's releases, or subscribe to its security advisories,
  to be notified of fixes.
- Read the `### Security` sections of [CHANGELOG.md](CHANGELOG.md) and the
  upgrade notes in [docs/upgrading.md](docs/upgrading.md) before upgrading.
- Verify the images and files you download, as described in
  [RELEASING.md](RELEASING.md#verifying-a-release).

## Security documentation

- [docs/security/threat-model.md](docs/security/threat-model.md): the security
  architecture, trust boundaries, safeguards and known limitations.
- The operator-facing security guide on the website:
  <https://virtrigaud.io/docs/security/>.
