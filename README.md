# Pre-Cutover Readiness Runner

A command-line tool that checks whether a MongoDB destination cluster is ready to receive a cutover from a source cluster. It runs a suite of read-only checks against both clusters, compares them, and prints a clear `pass` / `warn` / `error` verdict so you can fix issues before you cutover your application traffic from source to destination cluster.

---

## What It Does

Before flipping traffic from a source MongoDB cluster to a destination cluster, there are a handful of things you want to be certain of: indexes match, the destination has free disk, the balancer is off, chunks are distributed sensibly, storage sizes are comparable, and so on. Doing each of those by hand is slow and easy to miss.

This tool runs all of those checks for you in one command. For each check it produces:

- a one-line verdict (`OK`, `WARN`, `ERROR`, or `SKIP`),
- a short human-readable message,
- a structured JSON payload with the underlying numbers.

You get back a JSON report, an optional summary CSV, an optional index-detail CSV, and a terminal verdict telling you whether you're clear to cut over.

The tool is read-only. It never writes to either cluster.

---

## Install

> **Both options below require `mongosh` to be installed** — the tool shells out to it for every check. By default it is resolved on your `PATH`; use `--mongosh-path` for an explicit installation. See [Prerequisites](#prerequisites) for the full list of runtime requirements.

### Option 1 — Download a pre-built binary (recommended)

Grab the binary for your platform from the [Releases page](../../releases):

| Platform | File |
| --- | --- |
| macOS, Apple Silicon (M-series) | `precutover-darwin-arm64` |
| macOS, Intel | `precutover-darwin-amd64` |
| Linux, x86_64 | `precutover-linux-amd64` |
| Linux, ARM64 | `precutover-linux-arm64` |

> Windows is not currently supported.

After downloading, mark it executable and (optionally) rename:

```bash
chmod +x precutover-darwin-arm64
mv precutover-darwin-arm64 precutover
./precutover --help
```

### Option 2 — Build from source

Builds require Go 1.26.11 or later; use a currently patched, supported Go release.
See the [For Contributors](#for-contributors) section below.

---

## Prerequisites

You'll need the following on the machine where you run the tool:

- **`mongosh`** installed. The tool shells out to `mongosh` for every check; it is resolved on your `PATH` unless `--mongosh-path` is provided.
- **Network access** from this machine to both clusters.
- **A MongoDB user** with enough privileges for the checks. Depending on which scripts run, this can include:
  - `listDatabases`
  - `listCollections`
  - `listIndexes`
  - reads from `config.*` metadata on sharded clusters
  - `serverStatus`, `hostInfo`

For sharded clusters, use a `mongos` connection string. A shard's replica-set URI only sees that shard.

---

## Quick Start

```bash
chmod 600 ./source-uri ./destination-uri

./precutover \
  --source-uri-file ./source-uri \
  --dest-uri-file   ./destination-uri
```

Each URI file must contain only its MongoDB connection string and must have
owner-only permissions (`0600` or stricter). Raw connection strings are deliberately
not accepted as command-line arguments because process arguments can be visible to
other users through `ps` or `/proc/<pid>/cmdline`.

The tool writes activity logs to `precutover.log`. The logging notice, live task
progress, and final verdict go to stderr. Stdout contains only the JSON report
when `--out` is omitted, and is empty when `--out` is supplied:

```
 All 5 applicable checks passed. Confirm migration completion before cutover.
   JSON: (printed to stdout)
```

or, if anything needs attention:

```
 Attention: 2 of 5 checks need review (1 WARN, 1 ERROR):
   - check_balancer — WARN: Balancer is ON on the destination cluster. Please turn off the balancer before cutover ...
   - index_count_compare — ERROR: Failed to parse script JSON output: ...

See details:
   JSON report : (printed to stdout)
   Summary CSV : (not requested)
```

For a full run that also writes a JSON report and a customer-friendly summary CSV:

```bash
./precutover \
  --source-uri-file ./source-uri \
  --dest-uri-file   ./destination-uri \
  --out        ./precutover_report.json \
  --csv-out    ./summary.csv
```

---

## Usage

### Flags

| Flag | Required | Default | Purpose |
| --- | --- | --- | --- |
| `--source-uri-file` | If a source URI is needed and `PRECUTOVER_SOURCE_URI` is unset | empty | Read the source URI from an owner-only file. Required by source-vs-destination checks. |
| `--dest-uri-file` | If `PRECUTOVER_DEST_URI` is unset | empty | Read the destination URI from an owner-only file. |
| `--warn-threshold` | No | `0.25` | Tolerance for ratio/imbalance checks. Must be in `(0,1)`. |
| `--strict` | No | `false` | Disable the default pre-cutover index allowances and require exact index attributes. Use after cutover to verify restored attributes. |
| `--no-progress` | No | `false` | Disable live task progress; the final verdict and logging notice still go to stderr. |
| `--exec-timeout` | No | per-script (see below) | Per-script execution timeout, e.g. `30s`, `2m`, `10m`. `0` disables the timeout. |
| `--out` | No | stdout | File path for the aggregate JSON report. |
| `--mongosh-path` | No | `mongosh` on `PATH` | Explicit path or executable name for `mongosh`. Useful when multiple versions are installed. |
| `--csv-out` | No | empty | File path for the summary CSV. |

### Exit Codes

Version 0.8.0 changes the CLI contract for automation: warnings and failed checks
no longer exit successfully, and human-readable output no longer shares stdout
with JSON. Positional arguments and non-finite warning thresholds are rejected.

| Code | Meaning |
| --- | --- |
| `0` | At least one applicable check ran and all applicable checks passed. `--help` also exits `0`. |
| `1` | A check or subprocess failed, a task returned an invalid status, or a runner/output operation failed. |
| `2` | Invalid flags, arguments, URI inputs, thresholds, or timeout settings. |
| `3` | One or more checks warned, or no applicable checks completed. |

Errors take precedence over warnings. Skipped checks do not count as passed
checks. JSON and requested CSV reports are written before returning a check-based
exit code; runner or output failures can prevent report completion. An exit code
of `0` is not authorization to redirect application traffic.

To preserve the runner's exit code while inspecting JSON, redirect to a file and
inspect it afterward, or use `set -o pipefail` when piping into tools such as `jq`.

### Supplying Connection Strings Securely

Protected URI files are recommended for production and automation:

```bash
chmod 600 ./source-uri ./destination-uri
./precutover --source-uri-file ./source-uri --dest-uri-file ./destination-uri
```

As an alternative, set `PRECUTOVER_SOURCE_URI` and `PRECUTOVER_DEST_URI` in the
process environment and omit the URI-file flags. Do not place the values inline on
the same shell command as `precutover`, because doing so may save them in shell
history. A URI file and its corresponding environment variable are mutually
exclusive; the runner rejects ambiguous input.

The runner does not forward these environment variables to `mongosh`. It writes the
JSON-encoded bootstrap and task source to `mongosh` over an anonymous stdin pipe.
MongoDB credentials therefore do not appear in process arguments, child-process
environment variables, or temporary files.

### Execution Timeouts

Each task script runs with a timeout. The tool picks the timeout for each script in this priority order:

1. If you pass `--exec-timeout` on the command line, that value is used for **every** script (a value of `0` disables the timeout entirely).
2. Otherwise, scripts known to scan large catalogs use tuned defaults:

   | Script | Default timeout | Why |
   | --- | ---: | --- |
   | `index_count.js` | `60m` | `getIndexes` per collection across every database; can take a long time on clusters with thousands of collections. |
   | `chunk_distribution.js` | `20m` | Aggregates `config.chunks` and runs `collStats` per sharded namespace. |

3. Any other script falls back to `5m`.

If a script exceeds its timeout, the underlying `mongosh` process is killed, that task gets an `ERROR` result, and the rest of the suite keeps running.

To override for a single run: `--exec-timeout 90m` (90 minutes for every script) or `--exec-timeout 0` (no limit).

---

## What Gets Checked

Each `.js` file in `./tasks` is one check. The tool discovers them automatically.

### `storage_size.js` — Storage size comparison
Compares total and per-database storage between source and destination using `listDatabases`. Warns if destination storage is more than `(1 + WARN_THRESHOLD)` times source — a signal that the migration may have written extra data or that cleanup is needed. Excludes the `admin`, `config`, and `local` system databases.

### `index_count.js` — Index parity
Compares **index definitions** (not just names) between source and destination across every user database. Considers key order and important options like `unique`, `sparse`, TTL, partial filters, collation, wildcard projection, text-index options, and weights. Warns if any namespace has indexes on source that are missing on destination, or extras on destination that don't exist on source.

Both comparison modes exclude the mongosync metadata database `__mdb_internal_mongosync`
and databases beginning with `__mdb_internal_mongosync_verifier`. The excluded names
are recorded under `data.excludedDatabases.source` and `.destination`; no databases
or indexes are deleted.

Pre-cutover handling is enabled by default. No migration-mode flag is needed:

```bash
./precutover \
  --source-uri-file ./source-uri \
  --dest-uri-file ./destination-uri \
  --out ./precommit_report.json \
  --csv-out ./precommit_summary.csv
```

The default accepts only these documented, directional changes on otherwise
matching indexes: source `unique: true` or `hidden: true` temporarily becoming
false/absent on the destination, and a source TTL temporarily becoming
`expireAfterSeconds: 2147483647` on the destination. It still warns about missing
or extra indexes, different keys or key order, unexpected TTL values, and other
option differences. Index matching is one-to-one, including when multiple indexes
use the same keys.

Add `--strict` to disable these allowances and require the original unique, TTL,
and hidden attributes. This flag does not change other checks or their thresholds;
mongosync metadata remains excluded in both modes.

Recognized changes are recorded in `data.expectedDifferences` rather than counted
as missing/extra indexes. `data.comparisonMode` identifies the selected mode and
`data.summary.expectedMongosyncDifferences` counts the affected matched indexes.
See [Mongosync's temporary index changes](https://www.mongodb.com/docs/mongosync/current/reference/mongosync-behavior/#temporary-changes-to-collection-characteristics).

The compatibility rules currently reflect documented mongosync behavior. Other
migration tools must preserve index definitions or use these same transformations;
unexpected differences still warn. The report retains the internal comparison-mode
value `mongosync-precommit` for these rules and `strict` when `--strict` is supplied.

The runner does not detect migration state. An `OK` before cutover is not permission
to send application traffic to the destination. After the migration has finalized
(for mongosync, `COMMITTED` and `canWrite: true`), rerun with `--strict` to verify
restored index options.

### `chunk_distribution.js` — Shard balance
Checks how data is distributed across shards on the destination, **version-aware**:
- On MongoDB **6.0+** destinations, the balancer equalizes data **size** per shard (not chunk count), so the verdict uses `collStats` per-shard bytes. Chunk counts are still shown as a secondary read-out.
- On pre-6.0 destinations, the verdict uses chunk-count distribution.
- On **5.0+** clusters, `config.chunks` is matched by `uuid`; on pre-5.0, by `ns`.
- Includes side-by-side source counts (and source data size when source is 6.0+) for context. The verdict is always destination-only.
- Returns `SKIP` if the destination isn't a `mongos`.
- Failed destination queries, an unavailable server version, an empty shard list, or missing/invalid per-shard sizes return `ERROR`. On MongoDB 6.0+, failed size measurements never fall back to a passing chunk-count verdict.
- On older servers, too few chunks to assess balance returns `WARN`. Successfully finding no sharded collections remains `OK`.

Per-namespace query failures are retained in `data.errors` as `{ns, command, message}`
entries in every verbosity mode. The default `impacted` view also retains failed
and insufficient assessments under `data.perNamespace`. `data.summary.namespacesChecked`
counts attempted namespaces; `namespacesAssessed`, `failedNamespaces`, and
`insufficientForAssessment` distinguish completed assessments, query/measurement
failures, and insufficient legacy samples. Any failed namespace makes the task
`ERROR`, even when other namespaces are balanced.

### `check_balancer.js` — Balancer state
Reads `config.settings` for `{ _id: "balancer" }` on the destination. Returns `WARN` if the balancer is on — you almost always want it disabled during a cutover so migrations don't interfere. Returns `SKIP` if the destination isn't a `mongos`.

### `check_free_disk_space.js` — Free disk
Reports per-node free disk space on the destination via `admin.stats()` (`fsUsedSize` / `fsTotalSize`). Warns when any node's free fraction falls below `WARN_THRESHOLD`. Returns `SKIP` when no node reports those fields (in-memory engine, very old server, some managed environments). Detects the destination server version and only sends the `freeStorage: 1` option on MongoDB 4.4+.

### `check_cluster_stability.js` — Cluster stability
Samples `getDiagnosticData` twice, one second apart, on every data-bearing member of a replica set. For sharded destinations, it discovers and samples each listed replica-set primary, including the config replica set when listed. The report includes system memory, CPU user and iowait, disk average queue lengths, WiredTiger cache fill ratios, and tcmalloc pageheap fragmentation. Arbiters are excluded.

The check warns when available memory is below 10%, CPU user exceeds 75%, CPU iowait exceeds 5%, average disk queue length exceeds 10, WiredTiger cache fill exceeds 85%, or dirty leaf cache fill exceeds 5%. Missing CPU, disk-queue, or WiredTiger metrics are reported as unavailable and produce an overall `WARN`; missing required memory metrics make that member unavailable. `getDiagnosticData` and `replSetGetStatus` permissions are required. For sharded clusters, the user also needs `listShards` access and direct network connectivity to the shard nodes.

Warning summaries name each affected host and replica-set role alongside its
measured values. Disk-queue warnings include the device name; sharded checks also
include the shard and replica-set identifiers. Unavailable metrics or members are
identified by host with the relevant reason. These details appear in the terminal
verdict, JSON message, and summary CSV; the full measurements remain in `data.members`.

For Atlas MongoDB 9 destinations, an advertised member port of `27117` is rewritten to `27017` by default. Set the optional `modifyPort` global to `false` to disable this rewrite. `SHARD_DIRECT_PORT`, when set, overrides the port for direct shard connections.

---

## Output

### Live Progress

On an interactive terminal, the runner shows a task-count progress bar, the current
check, an animated activity indicator, and elapsed time for that check. The bar
tracks completed checks, not documents scanned or a predicted finish time. A long
index scan keeps refreshing even when no other check has finished.

Every completed check prints its status, including skipped checks:

```text
[1/7] SKIP  check_balancer (1s)
[2/7] OK    check_cluster_stability (5s)
```

Progress goes to stderr and does not change the JSON or CSV reports. Redirected
output, `TERM=dumb`, and terminals narrower than 70 columns use plain start/end
lines with a running update every 30 seconds. Add `--no-progress` to disable all
task progress. Skipped checks count toward execution progress but remain excluded
from the final report and verdict totals.

### Terminal Verdict

After the run, the tool prints its verdict to stderr:

```
 All 5 applicable checks passed. Confirm migration completion before cutover.
   JSON: precutover_report.json
   CSV : summary.csv
```

or a punch list of what to look at:

```
 Attention: 2 of 5 checks need review (1 WARN, 1 ERROR):
   - check_balancer — WARN: Balancer is ON on the destination cluster ...
   - chunk_distribution_compare — WARN: Imbalance detected on 4 namespace(s) ...

See details:
   JSON report : precutover_report.json
   Summary CSV : summary.csv
```

### Aggregate JSON

Written to `--out` (or stdout, without logging/progress/verdict text). One object
with a `results[]` array, one entry per non-skipped task:

```json
{
  "preCutoverVersion": "0.8.0",
  "results": [
    {
      "task": "storage_size_compare",
      "status": "OK",
      "message": "Destination storage (1.28TB) vs source (1.23TB): within threshold.",
      "data": {},
      "raw": "{...original task JSON...}",
      "scriptFile": "tasks/storage_size.js"
    }
  ]
}
```

Field meanings:

- `task` — stable check identifier.
- `status` — `OK`, `WARN`, or `ERROR`. (`SKIP` tasks are filtered out of the final report.)
- `message` — one-line human summary.
- `data` — structured task-specific payload (the numbers).
- `raw` — original JSON object emitted by the task.
- `scriptFile` — task file that produced the result.

### Summary CSV

Written when `--csv-out` is provided:

```csv
task,status,message
storage_size_compare,OK,Destination storage (1.28TB) vs source (1.23TB): within threshold.
index_count_compare,WARN,Index differences found on 2 namespace(s). Source indexes: 42; destination indexes: 39; missing on destination: 3; extra on destination: 0. See data.quickSummary.
```

### Index Details CSV

When the index check detects missing or extra destination indexes, the tool also writes `index_details.csv` automatically (no flag needed):

```csv
namespace,sourceIndexCount,destinationIndexCount,missingOnDestinationCount,missingOnDestinationSample,moreMissingOnDestination,extraOnDestinationCount,extraOnDestinationSample,moreExtraOnDestination
orders.events,5,3,2,userId_1_type_1_ts_-1 | ttl_ts_1_expireAfterSeconds_604800,0,0,,0
users.profile,4,5,1,email_1_unique,0,2,legacy_email_1 | old_status_1,0
```

If either CSV cannot be written, flushed, or closed, the runner exits `1` and
reports the output failure instead of printing a completed verdict. The JSON
report may already exist, but the failed CSV may be incomplete and should not be
used; correct the output problem and rerun.

### Logs

The tool appends activity logs to `precutover.log` in the current directory.

The log, JSON report, summary CSV, and automatic index-details CSV are created with
owner-only permissions (`0600`). Existing output files are also tightened to `0600`
when reused.

- MongoDB credentials in URIs (including credentials embedded in task error messages) are masked as `***:***@`.
- Sensitive URI query parameters such as `tlsCertificateKeyFilePassword`, `proxyPassword`, `awsSessionToken`, and nested `AWS_SESSION_TOKEN` values in `authMechanismProperties` are replaced with `***` before output is persisted.
- `SKIP` tasks are not logged as task results.
- For `ERROR` results caused by no/bad output from `mongosh`, the tail of stderr (sanitized) is appended to the message to aid debugging.

---

## Troubleshooting

**`mongosh executable not found`** — Install mongosh, make sure it is on your `PATH`, or provide its location with `--mongosh-path /absolute/path/to/mongosh`.

**`Failed to connect to destination: ...`** — The URI is wrong, the user can't authenticate, or the network blocks the connection. The URI in the error message is masked, so check the one you passed on the command line.

**`Script timed out after 5m0s`** — A check ran longer than its timeout. For known-slow checks the default is already 20–60 minutes; bump globally with `--exec-timeout 90m` or disable entirely with `--exec-timeout 0`.

**`mongosh produced no output`** — The task script crashed before printing JSON. The mongosh stderr tail is now appended to the message — read it for the real cause (often a connection or permission error).

**A check shows `SKIP`** — The check doesn't apply to your topology. For example, sharded-only checks SKIP on replica sets; the free-disk check SKIPs on in-memory storage engines.

---

## For Contributors

Everything below this line is for people working **on** the tool, not just using it.

### Project Layout

```bash
precutover/
├─ main.go                         # Go runner
├─ tasks/                          # embedded mongosh mini-scripts (each one is a check)
│  ├─ check_balancer.js            # destination balancer state
│  ├─ check_free_disk_space.js     # destination free disk space
│  ├─ check_cluster_stability.js   # destination member stability metrics
│  ├─ chunk_distribution.js        # destination shard chunk/data balance
│  ├─ index_count.js               # source vs destination index definitions
│  └─ storage_size.js              # source vs destination storage usage
├─ go.mod
└─ precutover                      # compiled binary, if built locally (gitignored)
```

### Build from Source

Requires Go 1.26.11 or later (enforced by `go.mod`). With the default
`GOTOOLCHAIN=auto`, an older Go installation can download the required toolchain.
With `GOTOOLCHAIN=local`, install a sufficiently recent compiler yourself; an older
compiler is rejected rather than producing a binary with its vulnerable standard
library. Keep the compiler updated as new security patches are released.

From the repo root:

```bash
CGO_ENABLED=0 go build -mod=readonly -trimpath -o precutover
```

`-trimpath` removes local build paths, `-mod=readonly` prevents implicit dependency
changes, and `CGO_ENABLED=0` avoids requiring a platform C toolchain or shared C
libraries. Git build metadata is retained for provenance. These flags do not
replace tests or vulnerability scans.

To produce all four release binaries with the verified Go 1.26.11 toolchain:

```bash
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -mod=readonly -trimpath -o dist/precutover-darwin-arm64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -mod=readonly -trimpath -o dist/precutover-darwin-amd64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -trimpath -o dist/precutover-linux-amd64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -mod=readonly -trimpath -o dist/precutover-linux-arm64
```

Release outputs in `dist/` are gitignored. Verify the compiler embedded in each
artifact with `go version -m dist/precutover-darwin-arm64` (substitute the target).
Before publishing, run both source and binary vulnerability scans:

```bash
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -mode=binary dist/precutover-darwin-arm64
```

Repeat the binary scan for every artifact. A source scan alone can use a different
Go toolchain and miss vulnerabilities in an older built executable. Update the
pinned compiler and scanner as patched releases become available. Cross-building
does not replace runtime testing on each supported platform.

### Tests

```bash
go test ./...
```

Install Node.js 18+ to include the JavaScript index-comparison, shard-balance, and
stability-summary regression tests. The Go suite skips those tests when `node` is unavailable. To run them directly:

```bash
node --test testdata/*.test.js
```

These tests do not connect to MongoDB. Test fixtures live outside `tasks/` so they
are not embedded as production checks.

### CI and Releases

The [CI workflow](.github/workflows/ci.yml) runs for pull requests, pushes to
`main`, version tags matching `v*`, and manual dispatches:

- Linux and macOS Intel jobs install the Go version from `go.mod` and Node.js 24, verify
  module checksums and Go formatting, run the JavaScript tests explicitly, and run
  `go test -race -count=1 ./...` and `go vet ./...`. Node.js is mandatory in CI.
- The macOS test job uses `macos-15-intel` to avoid the ARM runner-capacity issue
  encountered during initial CI activation. Both release architectures are still
  built and scanned; ARM runtime coverage remains part of platform validation.
- A separate job validates the workflow with actionlint and scans the source with
  govulncheck. `GOTOOLCHAIN=local` keeps scans and builds on the selected compiler.
- After those jobs pass, CI builds all four documented release targets, inspects
  their compiler metadata, scans every binary, and uploads each passing artifact
  with the project license for seven days.

Actions are pinned to immutable commits. Jobs have read-only repository access
except the tag-only draft-release job, which can create a release. Pull-request
code does not receive release credentials. Keep the action pins, Go requirement,
Node.js version, and pinned actionlint/govulncheck versions current.

After the reviewed changes have passed CI on `main`, tag the intended commit with
the version in `appVersion` in `main.go`. For example, for version `0.8.0`:

```bash
git tag v0.8.0
git push origin v0.8.0
```

The tag runs the same checks and builds. Only if they pass does CI create a
**draft** GitHub release containing the four binaries, `SHA256SUMS`, and generated
release notes, plus the project `LICENSE` file. Review the notes and artifacts,
then publish the draft manually.
Ordinary pushes, pull requests, and manual workflow runs never create a release.
An existing release is not overwritten; resolve it explicitly before rerunning a
failed release-creation job.

To verify a downloaded artifact on macOS, download `SHA256SUMS` beside it and run
`shasum -a 256 precutover-darwin-arm64`, comparing the result with the matching
entry in `SHA256SUMS`. Use the corresponding filename for other targets.

After the first successful workflow run, repository administrators should require
both `Test` matrix checks, `Security and Workflow Checks`, and all four `Build`
matrix checks in the `main` branch ruleset. Workflow files alone do not enable
branch protection. These checks use mocked MongoDB responses; cross-building and
unit tests do not replace live-cluster validation or runtime testing on every
supported architecture.

### How Tasks Are Executed

The task scripts are embedded into the compiled binary with `embed.FS`. For each
embedded task, the runner starts:

```bash
mongosh --nodb --quiet --norc
```

The runner writes a JSON-encoded bootstrap defining `SOURCE_URI`, `DEST_URI`,
`WARN_THRESHOLD`, and `INDEX_COMPARISON_MODE`, followed by the embedded task source, to `mongosh` over stdin. No
external task directory or URI-bearing path is used at runtime, and no URI-bearing
environment variable is passed to the child.
Each task should print exactly one JSON object on stdout. The runner extracts the
first parseable JSON object from stdout and is tolerant of warm-up noise above it.

### Writing a New Task

Create `tasks/your_task.js`:

```js
// Injected by the runner: SOURCE_URI, DEST_URI, WARN_THRESHOLD
(function () {
  "use strict";

  function safeConnect(uri) {
    try {
      return new Mongo(uri);
    } catch (e) {
      return { __error: e.message || String(e) };
    }
  }

  const destConn = safeConnect(DEST_URI);
  if (destConn.__error) {
    print(JSON.stringify({
      task: "your_task",
      status: "ERROR",
      message: "Destination: " + destConn.__error
    }));
    return;
  }

  try {
    const data = {};
    const status = "OK";
    const message = "Short summary";
    print(JSON.stringify({ task: "your_task", status, message, data }));
  } catch (e) {
    print(JSON.stringify({
      task: "your_task",
      status: "ERROR",
      message: e.message || String(e)
    }));
  }
})();
```

Drop it into `./tasks` and rebuild the binary. Task scripts are embedded at build time,
so changing a script without rebuilding does not change the binary's behavior.

If your script is expected to be unusually slow on large clusters (e.g. catalog scans across thousands of namespaces), add a tuned default to `perScriptTimeout` in `main.go`. Users without `--exec-timeout` set will then get the right default automatically.

### Versioning Convention

During the pre-1.0 series, incompatible CLI or output changes increment the minor
version and are documented explicitly. For stable releases:

- Minor version (`1.1.0`) — runner behavior changes in `main.go`.
- Major version (`2.0.0`) — breaking CLI or output changes.

## License

This project is licensed under the [Apache License, Version 2.0](LICENSE)
(SPDX identifier: `Apache-2.0`). Third-party dependencies retain their respective
licenses and attribution requirements.
