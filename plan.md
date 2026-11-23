# Public Release Readiness Plan

Updated: 2026-11-23

Keep the repository private until the publication checks below are complete.
Start with item 2, then continue with items 1, 3, 4, 5, 6, and 7.

## Completed Locally

- Credential redaction runs before stderr and non-JSON stdout truncation.
- Failed balance measurements return ERROR; insufficient legacy samples warn.
- CSV write, flush, and close failures propagate to a nonzero runner exit.
- Regression tests cover these changes, including CLI output failures.
- CI defines Linux/macOS tests, vulnerability scans, four-platform builds, and
  tag-triggered draft releases with checksums.
- Apache-2.0 is added and included in release artifacts.
- Local tests, workflow validation, and all four binary builds/scans have passed.

## 1. Fix Multi-Host URI Handling (Complete Locally)

- [x] Replace generic URL parsing in `tasks/check_cluster_stability.js` with
  MongoDB-aware handling of seed-list connection strings.
- [x] Test multi-host, SRV, and IPv6 inputs while preserving authentication,
  TLS options, and direct-member connection behavior.

All seven tasks retain native mongosh connection handling for their original
source/destination URIs. The stability check now replaces the seed authority with
the discovered member before using a single-host URL parser. Direct connections
preserve credentials, database paths, explicit TLS/authentication settings, and
the existing port/timeout rules. SRV authentication defaults are inherited from
the authenticated seed's `connectionStatus`, including DNS TXT defaults. Standard
shard connections no longer force TLS or `authSource=admin` when omitted.

Verified on 2026-11-20: 64 stability/URI tests cover every task's single-host,
multi-host, IPv6, and SRV handoff, direct-member conversion, authentication/TLS
options, and failure behavior. Go runner tests verify unchanged stdin delivery
and credential isolation for multi-host, SRV, and IPv6 inputs. The full race-enabled
Go suite (including the JavaScript suites), vet, and local binary build passed.

Live read-only self-comparisons against the reachable Atlas cluster passed all
seven checks using both SRV and a DNS-derived six-host standard URI for source
and destination. Every direct stability member was available. These probes test
URI compatibility, not migration readiness. The originally configured source
failed an independent server-selection probe, so the intended source-to-destination
run could not complete. IPv6 has regression coverage, not live IPv6 validation.
These changes are local and have not yet been committed or verified in hosted CI.

## 2. Commit, Push, and Verify CI (Complete)

- [x] Review and stage only the intended fixes, tests, documentation, license,
  workflow, and this plan; keep generated binaries and reports out of Git.
- [x] Run the local test, workflow, formatting, and secret checks before pushing.
- [x] Commit and push the reviewed changes to `main` without rewriting history.
- [x] Verify the hosted CI run for the pushed commit; repair CI blockers and
  rerun checks if needed.

Do not change repository visibility, create release tags, or publish a release
as part of this item.

Local gates passed on 2026-11-16: race-enabled Go tests (including the JavaScript
suites), vet, workflow validation, source vulnerability scanning, formatting,
Gitleaks on source/configuration, and a URI-specific check of intended files.
The URI matches were known test fixtures. Commit `0ddeb18` is pushed to `main`.
The first hosted run could not acquire an ARM macOS runner. Commit `76cb501`
switched to `macos-15-intel` and updated actionlint to `v1.7.12` without removing
any test or release-build gates.

Verified hosted run for `76cb501`:
https://github.com/idarowan/migration-cutover-readiness-check/actions/runs/43887840463

Linux tests, macOS Intel tests, security/workflow checks, and all four release
builds/scans passed. The draft-release job correctly skipped the non-tag push.
The repository remains private; no release tag or release was created.

## 3. Confirm Publication Rights and Dependency Notices (Rights Pending)

- [ ] Confirm the copyright holder and authority to publish the project.
- [x] Review dependency licenses and include required third-party notices with
  distributed binaries. The project license does not replace dependency terms.

Dependency work is complete locally. [Third-party notices](THIRD_PARTY_NOTICES.md)
cover the five production Go modules, Unicode data, the Go runtime/standard
library, and additional notices embedded in selected Go sources. All four release
targets use the same external modules with CGO disabled. Test-only dependencies
and separately installed tools are not part of the distributed binaries.

The workflow now includes the notices in each artifact, the release checksums,
and draft-release attachments. `TestThirdPartyNotices` checks compiler/module
versions and retained upstream license/patent text. Re-review embedded notices
when dependencies or the compiler change. These item-3 changes have not yet been
committed, pushed, or verified in hosted CI.

Publication rights remain unconfirmed: obtain the exact copyright holder's name
and authorization to publish under Apache-2.0, including any necessary employer,
customer, or contributor permissions. Choosing a license or passing the dependency
checks does not establish those rights. No project copyright holder is asserted
by this review; keep the repository private pending confirmation and the remaining
publication checks.

## 4. Clean Repository Metadata (Complete Locally)

- [x] Untrack the root and `tasks/` Finder metadata files while retaining their
  ignore rule.
- [x] Remove the misleading `.gitignore` rules for `go.sum` and `main_test.go`.

The two Finder-file removals are staged; local copies remain unchanged and
ignored. `go.sum` and `main_test.go` remain tracked and are no longer ignored.
Git tracking and ignore-rule checks passed. These item-4 changes have not yet
been committed or pushed.

## 5. Run Live-Cluster and Platform Validation (Complete)

- [x] Exercise the runner against replica-set and sharded MongoDB deployments,
  including permission failures and unavailable measurements.
- [x] Test supported runtime platforms/architectures; cross-compilation and
  mocked responses do not establish live-cluster compatibility.

Completion confirmed by the repository owner on 2026-11-19. This records the
owner's validation confirmation; it does not claim a new platform test run by
the assistant.

## 6. Finish the Public-Content Audit (Complete for Available Content)

- [x] Repeat the final secret review across the intended Git history and refs.
- [x] Review GitHub PRs, issues, attachment references, and available Actions
  logs/artifacts for credentials, customer data, and other private information.
- [x] Assess secret remediation: no confirmed real secret was found in the
  reviewed repository content, so this audit did not require credential rotation.
  Any subsequently identified real secret must be revoked/rotated and retained
  copies addressed before publication; deleting it from the tree is insufficient.

Audit completed on 2026-11-19 against remote `main` at
`638f3aac226637fd9def90468ffc8d80b038f8fd` and the current local publication
candidates. The repository remains private.

Scope and evidence:

- A fresh mirror included all six remote branches and 13 PR head refs, reaching
  62 commits. Local refs introduced no additional objects. The audit covered
  reachable historical file snapshots and commit messages, not only commit diffs.
- Reviewed 13 PRs, 27 reviews, 50 inline review comments, and PR file patches.
  There were no standalone issues, issue/commit comments, releases, release assets,
  or forks; wiki and discussions were disabled. No attachment links were identified.
- Reviewed seven available Actions log archives, check outputs for all 23 listed
  runs, and all eight retained build artifacts, including readable binary strings.
- Used checksum-verified Gitleaks v8.30.1 plus supplemental MongoDB URI and
  current-password matching. URI candidates were documentation/test values, not
  confirmed live credentials. No current database password matched the corpus.
- The generic scanner's API-metadata match was GitHub's `temp_clone_token`,
  returned by the authenticated repository API, not published repository content.
  Its value was never printed and was removed from the private audit snapshot.

Content cleanup and approval:

- Replaced 18 local workstation-path links across PRs
  [#3](https://github.com/idarowan/migration-cutover-readiness-check/pull/3),
  [#4](https://github.com/idarowan/migration-cutover-readiness-check/pull/4), and
  [#5](https://github.com/idarowan/migration-cutover-readiness-check/pull/5) with links
  pinned to each PR's head commit. Verified the saved bodies and unchanged titles.
- The owner explicitly approved publication of the existing internal ticket
  references on 2026-11-19. No Git history or branch names were rewritten.
- Added `/out/` to `.gitignore` after finding an untracked live-cluster Markdown
  summary eligible for accidental staging. Reports remain local and untracked.

Limits: GitHub returned HTTP 410 for 16 expired Actions log archives, so their
contents could not be reviewed. This is not evidence that those logs never held
secrets, nor does the audit cover inaccessible caches, historical downloads, or
external copies. Repeat relevant checks for subsequent changes before publication.
No visibility, release, tag, or credential changes were made. Item 3's publication
rights approval remains outstanding; completing this audit does not grant it.

## 7. Finish Release and Repository Setup

- [x] Validate the final local release candidate, including the rename, reports,
  URI handling, documentation, and dependency notices.
- [x] Commit and push that candidate, then verify hosted CI for the exact commit.
- [ ] Require the test, audit, and build checks on `main` when the account plan
  permits it. GitHub currently blocks private-repo rulesets on this plan:
  upgrade while private or enable the rules immediately after making it public.
- [x] Tag the verified commit with the version in `appVersion`.
- [x] Review the generated draft, binaries, checksums, license, and third-party
  notices before publishing the release.
- [ ] Change repository visibility only after approval and completion of the
  applicable checks above.

Release-preparation checkpoint, 2026-11-23: the race-enabled Go suite (including
the JavaScript suites), Go formatting, dependency verification, vet, actionlint,
and source vulnerability scan passed. Gitleaks v8.30.1 found no leaks in the
intended release files. Supplemental checks found no protected full URI,
nontrivial password, or password in URI credential context; short-word matches
in ordinary code were not credential disclosures.

Both the rulesets and classic branch-protection APIs returned HTTP 403, requiring
GitHub Pro or a public repository. Protection remains blocked, not completed.
The repository is still private. This checkpoint precedes the final commit and
hosted CI; subsequent run and draft-release records provide that evidence.
Publication rights from item 3 and approval to publish remain outstanding.

Release verification, 2026-11-23:

- Candidate commit `1e04cafdf78b191d2ad44692493fdeadee30708f` is pushed to
  `main`; all seven required CI jobs passed in
  [run 45159505077](https://github.com/idarowan/migration-cutover-readiness-check/actions/runs/45159505077).
- Annotated tag `v0.8.0` points to that exact commit. All eight tag-workflow jobs,
  including draft creation, passed in
  [run 45160272818](https://github.com/idarowan/migration-cutover-readiness-check/actions/runs/45160272818).
- The draft contains four platform binaries, `SHA256SUMS`, `LICENSE`, and
  `THIRD_PARTY_NOTICES.md`. All six manifest checksums matched downloaded assets;
  both notice files matched the tagged source byte for byte.
- Every binary reports Go 1.26.11, its intended OS/architecture, CGO disabled,
  trimmed paths, and the clean tagged source revision. The downloaded macOS ARM64
  binary passed `--help`. Other downloaded targets were inspected, not executed
  locally; hosted scans and the earlier platform-validation record are separate
  evidence.

The release remains a draft and the repository remains private. Required branch
protection is still blocked by the account plan. This completes private release
preparation, not publication approval or item 7's visibility/protection steps.