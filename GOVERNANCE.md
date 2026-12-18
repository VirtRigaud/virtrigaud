# VirtRigaud Governance

This document describes how VirtRigaud is run: who makes decisions, how they
are made, and how people take on and hand over responsibility. It is written
for the project as it is today, with one active maintainer, and is meant to
keep working unchanged as more maintainers join.

## Project purpose

VirtRigaud brings the Kubernetes declarative model and reconciliation loop to
virtual machines on existing hypervisors. It provides a Kubernetes API for
virtual machines, a manager that reconciles that API, and a documented gRPC
contract through which hypervisor providers carry out the work.

## Scope

This document applies to the
[VirtRigaud/virtrigaud](https://github.com/VirtRigaud/virtrigaud) repository:
the source code, the Go modules published from it, the container images,
Helm chart and binaries built from it, and its documentation. The project
website and any other repository the project maintains follow the same rules
unless that repository says otherwise.

## Principles

- Technical decisions are made in the open wherever practical: in issues,
  pull requests and Architecture Decision Records (ADRs).
- Consensus is preferred. A decision is reached by discussion first and by a
  vote only when discussion does not settle it.
- Anyone may propose a change, comment on a proposal or review a pull
  request.
- Maintainer status is based on sustained contribution, technical judgement
  and conduct. It is held by individuals, not by organisations.
- Employer affiliation alone grants no governance rights. Financial
  contributions grant no technical authority.
- Security-sensitive matters may be discussed privately until a coordinated
  disclosure, as described in [SECURITY.md](SECURITY.md).
- Decisions that change governance are recorded in this file through a pull
  request.

## Roles

### Contributors

A contributor is anyone who takes part in the project: by opening issues,
submitting pull requests, reviewing, writing documentation, testing or
helping other users. Contributors are expected to:

- follow the [Code of Conduct](CODE_OF_CONDUCT.md);
- follow [CONTRIBUTING.md](CONTRIBUTING.md), including the Developer
  Certificate of Origin sign-off on every commit;
- report security vulnerabilities privately, as described in
  [SECURITY.md](SECURITY.md).

### Reviewers

A reviewer is a contributor whom the maintainers have asked to review pull
requests in one or more areas. Reviewers are expected to give timely,
constructive reviews, to check that changes have tests and documentation, and
to escalate API, security and compatibility questions to a maintainer.
A reviewer's approval is advisory: merging remains a maintainer decision.
Reviewers are listed in [MAINTAINERS.md](MAINTAINERS.md) when the project has
any.

### Maintainers

Maintainers are listed in [MAINTAINERS.md](MAINTAINERS.md). They are
responsible for:

- reviewing and merging pull requests;
- the technical direction of the project and the ADR record;
- keeping the API, the provider contract and the Helm chart compatible as
  described in [docs/compatibility.md](docs/compatibility.md);
- releases, as described in [RELEASING.md](RELEASING.md);
- handling security reports, as described in [SECURITY.md](SECURITY.md);
- enforcing the Code of Conduct;
- deciding who holds the administrative roles described below.

### Emeritus maintainers

A maintainer who steps down, or who is moved to emeritus status for
inactivity, is listed in [EMERITUS.md](EMERITUS.md). Emeritus maintainers
have no maintainer responsibilities or permissions. Their earlier work stays
attributed to them in the Git history, the changelog and the ADRs.

### Administrative roles

Technical maintainership and administrative access are separate. The project
has the following administrative roles:

| Role | What it covers |
|------|----------------|
| Organisation owner | Owner role in the VirtRigaud GitHub organisation: membership, organisation settings, repository creation and transfer |
| Repository administrator | Admin permission on a repository: settings, rulesets, secrets, integrations |
| Release authority | Pushing release tags, which starts the release workflow, as described in [RELEASING.md](RELEASING.md) |
| Domain administration | The `virtrigaud.io` domain registration and DNS |
| Security advisory access | Access to private vulnerability reports and draft advisories, as described in [SECURITY.md](SECURITY.md) |

Holding an administrative role does not make a person a maintainer and gives
no vote in the decisions described in this document. Administrative roles
are held by maintainers wherever possible. Release authority is held only by
maintainers. When the project needs a non-maintainer to hold another
administrative role, for example to keep a second organisation owner
for account recovery, the maintainers decide by majority, record the
decision in a public pull request or issue without listing credentials, and
the person acts on the maintainers' instructions except as described under
[Succession](#succession).

## Decision-making

Decisions are approved by **a majority of the eligible maintainers**. The
eligible maintainers are the active maintainers listed in
[MAINTAINERS.md](MAINTAINERS.md), not counting a maintainer the decision is
about and not counting a maintainer who has recused themselves (see
[Conflicts of interest](#conflicts-of-interest)). A majority is more than half
of the eligible maintainers, counted against all of them and not only those
who vote: a maintainer who does not vote counts as not approving.

| Eligible maintainers | Approvals needed |
|----------------------|------------------|
| 1 | 1 |
| 2 | 2 |
| 3 | 2 |
| 4 | 3 |
| 5 | 3 |
| 6 | 4 |

A nominee is not yet a maintainer and is never counted. A contested removal
of a maintainer needs more than a majority, as described under
[Removal](#removal).

When a vote does not reach a majority, the proposal is not adopted and the
current state stays in place, so a vote cannot deadlock the project. Votes
are cast on the pull request or issue concerned, or, for matters that must
stay private, recorded by the maintainers and summarised publicly once
privacy no longer requires it.

If no maintainer is eligible, the decision cannot be made under this
document. That happens, for example, when the only active maintainer is the
subject of a proposed removal. The current state stays in place, the
limitation is stated on the issue or pull request where that is possible,
and the matter can be decided once there is an eligible maintainer. This does
not prevent a maintainer from stepping down, and it does not prevent the
appointment of maintainers by the organisation owners, the emergency
actions described under [Succession](#succession) or a
[temporary protective action](#temporary-protective-action).

| Decision | How it is made |
|----------|----------------|
| Routine changes: bug fixes, features within the current design, tests, documentation, dependency updates | A pull request reviewed and merged by a maintainer. |
| Significant architectural changes | An ADR in [`docs/adr/`](docs/adr/), proposed in a pull request with status **Proposed**, discussed in the open, and accepted by a maintainer majority. |
| Incompatible changes to the Kubernetes API, the provider gRPC contract, the SDK or the Helm chart | As for architectural changes, plus the deprecation and upgrade rules in [docs/compatibility.md](docs/compatibility.md). |
| Appointing a maintainer | A maintainer majority, as described below. Appointments are open for public comment for 14 calendar days. |
| Removing a maintainer who contests it | The higher threshold and, where required, the independent review described under [Removal](#removal). |
| Changes to this document | A pull request that changes this file, open for public comment for 14 calendar days, and approved by a maintainer majority. |
| Security emergencies | Any maintainer may act at once, as described below. |

### Changes made while the project has one maintainer

While the project has a single active maintainer, that maintainer may merge
their own pull requests once the required CI checks pass. Such changes have
not been independently reviewed, and the project does not describe them as
independently reviewed. Contributors are welcome to review any pull request,
including the maintainer's own, and review comments are addressed before or
after merge.

When the project has two or more maintainers, a pull request is merged after
approval by a maintainer other than its author, except for security
emergencies.

### Security emergencies

A maintainer may take immediate action to protect users when a vulnerability
is being exploited or disclosure is imminent: for example merging a fix
without the usual review period, publishing a release, revoking credentials
or restricting access. The action and its reasons are recorded publicly once
disclosure allows, normally in the security advisory and the changelog.

## Maintainer lifecycle

### Becoming a reviewer or a maintainer

There is no fixed number of contributions that qualifies someone. The
maintainers look for:

- sustained, relevant contributions over time, in code, review, documentation,
  testing or operations;
- an understanding of the project's architecture: the API, the reconcilers,
  the provider contract and the providers that the person works on;
- careful code review that catches correctness, compatibility and security
  problems;
- operational understanding of how VirtRigaud is installed, upgraded and run;
- constructive participation in discussions and conduct consistent with the
  Code of Conduct;
- security awareness, including the handling of credentials and private
  reports;
- willingness to take on the ongoing work of maintaining the project.

### Nomination and appointment

1. A maintainer nominates a contributor, or a contributor asks a maintainer
   to consider them. Contributors may also suggest another contributor.
2. A maintainer confirms privately that the nominee wishes to take on the
   role.
3. The nomination is opened as a public pull request that adds the nominee to
   [MAINTAINERS.md](MAINTAINERS.md) (or as a reviewer), with a short summary
   of their contributions.
4. The pull request stays open for public comment for at least 14 calendar
   days. Comments are answered before a decision. The appointment is then
   approved by a maintainer majority.
5. After the merge, the new maintainer is given the repository permissions
   the role needs, and is introduced to the release, security and
   administrative procedures.

Reviewers are appointed the same way.

### Stepping down

A maintainer may step down at any time by telling the other maintainers, in
an issue, a pull request or privately. Stepping down takes effect when they
give notice, or on a later handover date agreed with the other maintainers.
A pull request then moves their entry from [MAINTAINERS.md](MAINTAINERS.md)
to [EMERITUS.md](EMERITUS.md). They are asked, where they can, to hand over
open work, release duties and any credentials or administrative access they
hold.

### Inactivity

A maintainer is inactive when they have taken no part in reviews, issues,
pull requests, releases, security handling or other project work for 12
consecutive months. An absence the maintainer announced to the other
maintainers beforehand, such as leave, does not count towards the 12 months.

Inactivity never removes a maintainer automatically:

1. Another maintainer notifies the inactive maintainer, in a public issue
   and, where possible, privately as well, and asks whether they wish to
   continue.
2. The maintainer has 30 calendar days from the notification to respond.
3. If they confirm they wish to continue, they stay active. If they wish to
   step down, or do not respond within the 30 days, a maintainer majority,
   not counting the maintainer concerned, may move them to emeritus status.
   The decision is recorded in the pull request that moves their entry.

Moving a maintainer to emeritus status for inactivity is not a judgement of
their work. An emeritus maintainer may return through the normal appointment
process, as described under [Reinstatement](#reinstatement).

The inactivity procedure is for active maintainership. It does not delay
the emergency actions described under [Succession](#succession).

### Removal

A maintainer may be removed for a serious or repeated breach of the Code of
Conduct or of this document, or for acting against the interests of the
project or its users. Removal is proposed privately to the other maintainers,
with the reasons and the evidence, and the maintainer concerned is given at
least 14 calendar days to respond. A removed maintainer is not listed in
[EMERITUS.md](EMERITUS.md) unless the maintainers decide otherwise.

If the maintainer concerned agrees to leave, they step down as described
under [Stepping down](#stepping-down). Moving an inactive maintainer to
emeritus status follows [Inactivity](#inactivity). Everything else is a
**contested removal**, which is permanent and needs more than a majority.
The maintainer concerned never takes part in the vote, and recused
maintainers are not counted (see [Decision-making](#decision-making)):

| Eligible maintainers | What a contested removal needs |
|----------------------|--------------------------------|
| 0 | It cannot be decided through the ordinary process. |
| 1 | The approval of that maintainer and an independent review that agrees the grounds are established. One maintainer cannot complete it alone. |
| 2 | The approval of both. |
| 3 or more | The approval of at least two thirds of the eligible maintainers, rounded up: 2 of 3, 3 of 4, 4 of 5, 4 of 6. |

As elsewhere, a maintainer who does not vote counts as not approving.

#### Independent review

An independent review is a written assessment, by one or more reviewers, of
whether the grounds for the removal are established. A reviewer:

- is not, and has not been in the previous 12 months, a maintainer or
  reviewer of VirtRigaud;
- is not a party to the matter, has no conflict of interest in it (see
  [Conflicts of interest](#conflicts-of-interest)), and is not employed by the
  same organisation as the maintainer concerned or the maintainer proposing
  the removal;
- has experience of maintaining or governing an open-source project; and
- is accepted in writing by both the maintainer proposing the removal and the
  maintainer concerned. Each may decline a proposed reviewer once without
  giving reasons and further times with reasons.

The project has no standing reviewer. A reviewer is found for each case by
the maintainers concerned, and the reviewer has no authority in the project
beyond the assessment. The reviewer receives the proposal, the evidence and
the response of the maintainer concerned, and may ask either for more. A
summary of the outcome is published, without private details, once privacy
allows.

If no reviewer has been accepted by both within 30 calendar days of the
proposal, or the reviewer does not agree that the grounds are established,
the contested removal cannot be completed through the ordinary process and
the maintainer stays. The limitation is stated publicly where that is
possible.

#### Temporary protective action

Removal is permanent. Protecting the project while a matter is open is not
removal. When a maintainer's access poses an immediate risk to users, to the
project's code or accounts, or to members of the community (for example a
compromised account, malicious changes, or harassment), another maintainer,
or a holder of an administrative role as described under
[Succession](#succession), may suspend that maintainer's repository,
release, registry and security advisory access at once. A protective action:

- does not change the maintainer's status in [MAINTAINERS.md](MAINTAINERS.md)
  or their vote in other decisions;
- is told to the maintainer concerned with its reasons, except where that
  would itself create the risk (for example while their account is
  compromised);
- lasts at most 30 calendar days, and can be renewed once, for at most 30
  more, only while a removal proposal about the same matter is open;
- ends as soon as the risk has ended, for example when the maintainer has
  secured their account again; and
- is recorded publicly once that is safe, without credentials or private
  details.

When the protective action ends and no removal has been completed, the
maintainer's access is restored.

### Reinstatement

An emeritus maintainer may return to active status through the normal
appointment process. Their earlier contributions count towards the criteria
above.

### Handing over responsibilities

When a maintainer leaves active status, the remaining maintainers:

- remove or reduce their repository, organisation, registry and service
  permissions;
- rotate any shared credentials they held;
- reassign their review areas in [MAINTAINERS.md](MAINTAINERS.md) and
  `.github/CODEOWNERS`.

## Succession

VirtRigaud currently depends on a single maintainer, who also holds the
administrative roles. To keep the project able to continue if that maintainer
becomes unavailable:

- the release, security and contribution procedures are documented in this
  repository rather than held by one person;
- the project's automation (CI, releases, signing) uses repository-scoped,
  short-lived credentials where possible, so that it does not depend on a
  personal secret;
- the maintainers keep a private record of the project's administrative
  accounts and who holds access to them.

No active maintainer is able to act when every active maintainer has been
notified in a public issue, and privately where possible, and none has
responded within 30 calendar days, or when every active maintainer has said
they cannot act. In that case the owners of the VirtRigaud GitHub
organisation may appoint maintainers using the criteria and the public
nomination process above, including its 14-day comment period. Organisation
ownership does not by itself make a person a maintainer, and an owner who is
not a maintainer does not take technical decisions for the project.

Independently of any maintainer decision, a person who holds an
administrative role may act at once to protect the project's accounts and
users: for example to revoke a compromised credential, to remove access from
an account that is no longer controlled by its holder, or to restore access
to the project's own accounts. They record what they did and why in a public
issue once that is safe, without credentials. Such actions do not appoint or
remove maintainers.

## Release authority

Releases are made by maintainers. A maintainer decides when a release is
ready, prepares it and pushes the release tag; the release workflow then
builds, signs and publishes the artefacts. The procedure is described in
[RELEASING.md](RELEASING.md).

## Security decisions

Vulnerability reports are handled privately by the maintainers as described
in [SECURITY.md](SECURITY.md). The maintainers decide on severity, the fix,
the affected releases and the disclosure date, and coordinate with the
reporter. Discussions about an undisclosed vulnerability are not held in
public issues or pull requests.

## Conflict resolution

Disagreements are resolved first by discussion on the issue or pull request
concerned, with the aim of consensus. If that does not settle it, any
participant may ask the maintainers to decide. The maintainers decide by
majority; when there is no majority, the current state stays in place. While
the project has one maintainer, that maintainer's decision is final, and the
reasons are given on the issue or pull request.

Code of Conduct matters are handled under the
[Code of Conduct](CODE_OF_CONDUCT.md), not through this process.

## Conflicts of interest

A maintainer discloses any interest that could affect their judgement on a
decision, such as an employer's or a customer's interest in its outcome, and
does not vote on decisions about themselves. Where other maintainers are able
to decide, a maintainer with a conflict of interest recuses themselves and is
not counted as eligible for that decision.

While the project has one maintainer, recusal for a conflict of interest
would leave no eligible maintainer, so that maintainer decides and discloses
the interest on the issue or pull request instead. A decision about the
maintainer themselves is different: they are never eligible for it, and the
rule for decisions with no eligible maintainer applies (see
[Decision-making](#decision-making)).

## Changes to this document

This document is changed by pull request. The pull request stays open for
public comment for at least 14 calendar days before it is merged and needs
approval by a maintainer majority. Corrections that change no rule, such as
fixing a link or a typo, need no comment period.
