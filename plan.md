# Public Release Readiness Plan

Updated: 2026-11-16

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

## 1. Fix Multi-Host URI Handling

- [ ] Replace generic URL parsing in `tasks/check_cluster_stability.js` with
  MongoDB-aware handling of seed-list connection strings.
- [ ] Test multi-host, SRV, and IPv6 inputs while preserving authentication,
  TLS options, and direct-member connection behavior.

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
https://github.com/idarowan/mf-pre-application-cutover/actions/runs/43887840463

Linux tests, macOS Intel tests, security/workflow checks, and all four release
builds/scans passed. The draft-release job correctly skipped the non-tag push.
The repository remains private; no release tag or release was created.

## 3. Confirm Publication Rights and Dependency Notices

- [ ] Confirm the copyright holder and authority to publish the project.
- [ ] Review dependency licenses and include required third-party notices with
  distributed binaries. The project license does not replace dependency terms.

## 4. Clean Repository Metadata

- [ ] Untrack the root and `tasks/` Finder metadata files while retaining their
  ignore rule.
- [ ] Remove the misleading `.gitignore` rules for `go.sum` and `main_test.go`.

## 5. Run Live-Cluster and Platform Validation

- [ ] Exercise the runner against replica-set and sharded MongoDB deployments,
  including permission failures and unavailable measurements.
- [ ] Test supported runtime platforms/architectures; cross-compilation and
  mocked responses do not establish live-cluster compatibility.

## 6. Finish the Public-Content Audit

- [ ] Repeat the final secret review across the intended Git history and refs.
- [ ] Review GitHub PRs, issues, attachments, and Actions logs for credentials,
  customer data, and other information that must remain private.
- [ ] If a real secret is found, revoke/rotate it and address retained copies
  before publication; removing it from the current tree is insufficient.

## 7. Finish Release and Repository Setup

- [ ] Require the test, audit, and build checks on `main` when the account plan
  permits it. GitHub currently blocks private-repo rulesets on this plan:
  upgrade while private or enable the rules immediately after making it public.
- [ ] Tag the verified commit with the version in `appVersion`.
- [ ] Review the generated draft, binaries, checksums, license, and third-party
  notices before publishing the release.
- [ ] Change repository visibility only after approval and completion of the
  applicable checks above.