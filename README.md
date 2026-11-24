# migration-cutover-readiness-check

A read-only command-line tool for reviewing MongoDB source and destination clusters
before application cutover. Version **0.9.0** runs seven checks and reports `OK`,
`WARN`, or `ERROR`, with JSON for automation and Markdown tables for human review.

This tool does not migrate data, commit mongosync, rebalance collections, or switch
application traffic. A passing report does not authorize cutover: separately confirm
migration completion, data verification, and the destination's ability to accept writes.

---

## What It Does

Before flipping traffic from a source MongoDB cluster to a destination cluster, there are a handful of things you want to be certain of: indexes match, the destination has free disk, the balancer is off, chunks are distributed sensibly, storage sizes are comparable, and so on. Doing each of those by hand is slow and easy to miss.

This tool runs all of those checks for you in one command. For each check it produces:

- a one-line verdict (`OK`, `WARN`, `ERROR`, or `SKIP`),
- a short human-readable message,
- a structured JSON payload with the underlying numbers.

You get back a JSON report, an optional Markdown summary with detailed tables, an automatic Markdown index-details report when differences are found, and a terminal verdict identifying checks that need review. Legacy summary CSV output remains available.

The tool is read-only. It never writes to either cluster.

---

## Install

Both installation options require `mongosh` at runtime. By default it is resolved
on your `PATH`; use `--mongosh-path` for an explicit installation. Go is needed
only to build from source, and Node.js is needed only for development tests.

### Build from Source

No published releases are currently available. Build from the repository with
Go 1.26.11 or later; use a currently patched, supported Go release.

```bash
git clone https://github.com/idarowan/migration-cutover-readiness-check.git
cd migration-cutover-readiness-check
CGO_ENABLED=0 go build -mod=readonly -trimpath -o migration-cutover-readiness-check .
./migration-cutover-readiness-check --help
```

If the repository is already checked out, run the build from its root directory.
See [For Contributors](#for-contributors) for tests and cross-platform builds.

### Release Binaries

When a release is published, its binaries and checksums will be available on the
[Releases page](https://github.com/idarowan/migration-cutover-readiness-check/releases).
The release workflow targets these filenames:

| Platform | File |
| --- | --- |
| macOS, Apple Silicon (M-series) | `migration-cutover-readiness-check-darwin-arm64` |
| macOS, Intel | `migration-cutover-readiness-check-darwin-amd64` |
| Linux, x86_64 | `migration-cutover-readiness-check-linux-amd64` |
| Linux, ARM64 | `migration-cutover-readiness-check-linux-arm64` |

> Windows is not currently supported.

After downloading a published binary, verify it against the release's `SHA256SUMS`,
then mark it executable and rename it for the commands below. For macOS Apple Silicon:

```bash
chmod +x migration-cutover-readiness-check-darwin-arm64
mv migration-cutover-readiness-check-darwin-arm64 migration-cutover-readiness-check
./migration-cutover-readiness-check --help
```

---

## Prerequisites

You'll need the following on the machine where you run the tool:

- **`mongosh`** installed. The tool shells out to `mongosh` for every check; it is resolved on your `PATH` unless `--mongosh-path` is provided.
- **Network access** to both clusters and, for stability diagnostics, the discovered
  replica-set members or shard primaries. SRV connections also require working DNS
  SRV/TXT resolution. Supply any required TLS certificates through URI options.
- **MongoDB credentials** with access to the metadata and diagnostics each check
  reads. The table below describes the operations; it is not a blanket role grant.

| Check | Required Access or Capability |
| --- | --- |
| Storage comparison | `listDatabases` with size information on both clusters |
| Index comparison | `listDatabases`, collection listing, and index listing on both clusters |
| Shard balance | Reads of `config.shards`, `config.collections`, and `config.chunks`; `buildInfo` and destination `collStats` on MongoDB 6.0+ |
| Balancer state | Read access to `config.settings` on the destination |
| Free disk | Destination `dbStats` through `admin.stats()` and server-version detection |
| Cluster stability | `getDiagnosticData`; `replSetGetStatus` for replica sets or `listShards` for sharded clusters; `connectionStatus` for SRV auth-source resolution when needed |
| Orphan documents | Destination sharding metadata and support/access for the `$shardedDataDistribution` aggregation stage |

Topology and version discovery also use commands such as `hello`, `isMaster`, and
`buildInfo`. Permissions and diagnostic availability vary by deployment and service
tier. An inaccessible or skipped check is not evidence that the underlying condition
is healthy.

For sharded clusters, use a `mongos` connection string. A shard's replica-set URI only sees that shard.

---

## Quick Start

Create `source-uri` and `destination-uri` securely, each containing one connection
string. Do not include real credentials in shell commands or commit these files.
Then run from the directory containing the executable and URI files:

```bash
chmod 600 ./source-uri ./destination-uri
mkdir -p out

./migration-cutover-readiness-check \
  --source-uri-file ./source-uri \
  --dest-uri-file ./destination-uri \
  --out ./out/migration-cutover-readiness-check_report.json \
  --summary-out summary.md
```

Review `out/summary.md` first and use the JSON report for structured details.
When index differences exist, `out/index_details.md` is also written. Activity is
appended to `out/migration-cutover-readiness-check.log`. All files share the JSON
report's directory; without `--out`, they use the current working directory.
These are local reports; do not commit database metadata or logs.

Each URI file must contain only its MongoDB connection string and must have
owner-only permissions (`0600` or stricter). Raw connection strings are deliberately
not accepted as command-line arguments because process arguments can be visible to
other users through `ps` or `/proc/<pid>/cmdline`.

All tasks accept standard single-host or multi-host `mongodb://` URIs and DNS
seed-list `mongodb+srv://` URIs. Source and destination may use different formats.
Each task passes the original URI unchanged to mongosh's `Mongo` constructor for
native connection-string validation, seed discovery, and authentication. Examples
of URI-file contents (replace the example credentials and hosts):

```text
mongodb://user:password@db1.example:27017,db2.example:27018/application?replicaSet=rs0&authSource=admin&tls=true
mongodb+srv://user:password@cluster.example/application?authSource=admin
mongodb://user:password@[2001:db8::1]:27017,[2001:db8::2]:27018/application?replicaSet=rs0&authSource=admin
```

Percent-encode reserved characters in credentials. Standard multi-host URIs can
list replica-set members or mongos routers; an SRV URI uses a single DNS hostname
without an explicit port. TLS is enabled by default for SRV; explicit `tls`/`ssl`
options are preserved. Standard URIs retain their native TLS defaults.

The logging notice, live task progress, and final verdict go to stderr. Stdout is
empty: JSON is always written to a file, including when `--out` is omitted.
Warnings return exit code `3`; errors return `1`. See [Exit Codes](#exit-codes)
before wiring the command into automation.

---

## Usage

### Flags

The executable and release artifacts use the `migration-cutover-readiness-check`
name. Automation must use the environment variables listed below and read
`migrationCutoverReadinessCheckVersion` from JSON reports. The URI-file flags and
per-task result identifiers are unchanged.

| Flag | Required | Default | Purpose |
| --- | --- | --- | --- |
| `--source-uri-file` | If a source URI is needed and `MIGRATION_CUTOVER_READINESS_CHECK_SOURCE_URI` is unset | empty | Read the source URI from an owner-only file. Required by source-vs-destination checks. |
| `--dest-uri-file` | If `MIGRATION_CUTOVER_READINESS_CHECK_DEST_URI` is unset | empty | Read the destination URI from an owner-only file. |
| `--warn-threshold` | No | `0.25` | Shared fraction for storage-size, shard-balance, free-disk, and orphan checks. Must be in `(0,1)`; stability thresholds are separate. |
| `--strict` | No | `false` | Disable the default pre-cutover index allowances and require exact index attributes. Use after cutover to verify restored attributes. |
| `--no-progress` | No | `false` | Disable live task progress; the final verdict and logging notice still go to stderr. |
| `--exec-timeout` | No | per-script (see below) | Per-script execution timeout, e.g. `30s`, `2m`, `10m`. `0` disables the timeout. |
| `--out` | No | `migration-cutover-readiness-check_report.json` | JSON report path; its parent directory is used for every output file. |
| `--mongosh-path` | No | `mongosh` on `PATH` | Explicit path or executable name for `mongosh`. Useful when multiple versions are installed. |
| `--summary-out` | No | empty | Markdown summary filename, e.g. `summary.md`, inside the selected output directory. Any supplied directory is ignored. |
| `--csv-out` | No | empty | Legacy summary CSV filename inside the selected output directory. Any supplied directory is ignored. Prefer Markdown for human review. |

### Output Paths

Version 0.9.0 changes the output contract: omitting `--out` writes
`migration-cutover-readiness-check_report.json` in the current working directory,
not JSON to stdout. This is the directory where you run the command, not necessarily
the directory containing the executable. Update automation that previously piped
the command's stdout into a JSON reader.

`--out` remains a file path, not a directory argument. Its parent directory also
receives the activity log, automatic index report, and requested summary/CSV files.
Only the filenames from `--summary-out` and `--csv-out` are used: for example,
`--out ./out/report.json --summary-out ./elsewhere/summary.md` writes the summary
to `./out/summary.md`. Without `--out`, requested summaries also use the current
working directory. These flags remain optional; summaries are not generated unless
requested.

Output filenames must be distinct, ignoring case, including the reserved automatic
index and log filenames. Collisions exit `2` before opening any output files.
Create the selected directory before running. Existing reports in other locations
are not moved or deleted.

### Exit Codes

Warnings and failed checks return nonzero exit codes. Positional arguments and
non-finite warning thresholds are rejected.

| Code | Meaning |
| --- | --- |
| `0` | At least one applicable check ran and all applicable checks passed. `--help` also exits `0`. |
| `1` | A check or subprocess failed, a task returned an invalid status, or a runner/output operation failed. |
| `2` | Invalid flags, arguments, URI inputs, thresholds, timeout settings, or colliding output filenames. |
| `3` | One or more checks warned, or no applicable checks completed. |

Errors take precedence over warnings. Skipped checks do not count as passed
checks. JSON and requested Markdown/CSV reports are written before returning a check-based
exit code; runner or output failures can prevent report completion. An exit code
of `0` is not authorization to redirect application traffic.

Capture the runner's exit code before inspecting its JSON file with tools such as
`jq`; piping the command's stdout no longer provides the report.

### Supplying Connection Strings Securely

Protected URI files are recommended for production and automation:

```bash
chmod 600 ./source-uri ./destination-uri
./migration-cutover-readiness-check --source-uri-file ./source-uri --dest-uri-file ./destination-uri
```

As an alternative, supply these variables through your process environment or
secret manager and omit the corresponding URI-file flags:

- `MIGRATION_CUTOVER_READINESS_CHECK_SOURCE_URI`
- `MIGRATION_CUTOVER_READINESS_CHECK_DEST_URI`

Do not place their values inline on the tool's shell command, because doing so may
save them in shell history. A URI file and its corresponding environment variable
are mutually exclusive; the runner rejects ambiguous input. Provide both endpoints
for the complete suite: omitting the source does not select a destination-only mode.

The runner does not forward these environment variables to `mongosh`. It writes the
JSON-encoded bootstrap and task source to `mongosh` over an anonymous stdin pipe.
It does not put URI credentials in process arguments or create intermediate
credential-bearing task files. Keep the original URI files protected.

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

The seven scripts in `tasks/` are embedded into the executable at build time.
Every run executes the embedded suite; no runtime script directory or per-task
selection flag is supported. Rebuild after changing a task script. Checks that
do not apply to the detected topology return `SKIP` and are excluded from reports.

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
./migration-cutover-readiness-check \
  --source-uri-file ./source-uri \
  --dest-uri-file ./destination-uri \
  --out ./precommit_report.json \
  --summary-out ./precommit_summary.md
```

The default accepts only these documented, directional changes on otherwise
matching indexes: source `unique: true` or `hidden: true` temporarily becoming
false/absent on the destination, and a source TTL temporarily becoming
`expireAfterSeconds: 2147483647` on the destination. It still warns about missing
or unexpected extra indexes, different keys or key order, unexpected TTL values, and other
option differences. Index matching is one-to-one, including when multiple indexes
use the same keys.

On sharded destinations, the default also recognizes `_mongosync_dummy_shard_key_index`
when its plain index definition matches a source index key extended with `_id: 1`
and `c2c_key_reserved: 1`, and the source has no index with that reserved name.
These temporary indexes remain visible as `EXPECTED`, with their names, raw index
counts, and an explanation that mongosync drops them during commit. Do not drop
them manually. Other names, definitions, and destination-only collections still warn.

Add `--strict` to disable these allowances and require the original unique, TTL,
and hidden attributes and removal of temporary indexes. This flag does not change other checks or their thresholds;
mongosync metadata remains excluded in both modes.

Recognized changes are recorded in `data.expectedDifferences` rather than counted
as missing/extra indexes. `data.comparisonMode` identifies the selected mode and
`data.summary.expectedMongosyncDifferences` counts the matched indexes with temporary
options plus recognized temporary indexes. `data.summary.expectedTemporaryIndexesOnDestination`
counts only the latter. Raw source and destination index totals are not reduced.
`data.quickSummary` and impacted/full namespace details include expected differences,
even when there are no unexpected mismatches. Each row has an `assessment` of `OK`,
`EXPECTED`, or `WARN`; only unexpected mismatches or catalog errors make the task warn.

The index-details Markdown report is also written for expected-only differences, even
when the index task is `OK`. Its table retains the assessment, raw source/destination
counts, expected index names, temporary option changes, and commit guidance. Missing/extra
columns count unexpected differences, while expected names and explanations stay visible.
See [Mongosync's temporary index changes](https://www.mongodb.com/docs/mongosync/current/reference/mongosync-behavior/#temporary-changes-to-collection-characteristics).

Destination-only `__mdb_internal_atlas` availability collections remain separately
reported differences. They are Atlas metadata, not temporary mongosync indexes,
and are not expected to be removed during commit.

The compatibility rules currently reflect documented mongosync behavior. Other
migration tools must preserve index definitions or use these same transformations;
unexpected differences still warn. The report retains the internal comparison-mode
value `mongosync-precommit` for these rules and `strict` when `--strict` is supplied.

The runner does not detect migration state. An `OK` before cutover is not permission
to send application traffic to the destination. After the migration has finalized
(for mongosync, `COMMITTED` and `canWrite: true`), rerun with `--strict` to verify
restored index options and removal of temporary indexes.

### `chunk_distribution.js` — Shard balance
Checks how data is distributed across shards on the destination, **version-aware**:
- On MongoDB **6.0+** destinations, the balancer equalizes data **size** per shard (not chunk count), so the verdict uses `collStats` per-shard bytes. Chunk counts are still shown as a secondary read-out.
- On pre-6.0 destinations, the verdict uses chunk-count distribution.
- On **5.0+** clusters, `config.chunks` is matched by `uuid`; on pre-5.0, by `ns`.
- Includes side-by-side source counts (and source data size when source is 6.0+) for context. The verdict is always destination-only.
- Returns `SKIP` if the destination isn't a `mongos`.
- Failed destination queries, an unavailable server version, an empty shard list, or missing/invalid per-shard sizes return `ERROR`. On MongoDB 6.0+, failed size measurements never fall back to a passing chunk-count verdict.
- On older servers, too few chunks to assess balance returns `WARN`. Successfully finding no sharded collections remains `OK`.

The default JSON uses `data.quickSummary`: one row per collection that needs review or has expected single-document placement,
with the namespace, result, measured sizes and percentages per destination shard,
equal-share target, deviation percentage, and explanatory context. All affected
collections are included; the list is not truncated. Nested source/chunk diagnostics
are available only with the script's `impacted` or `full` verbosity setting.

Deviation is measured against the equal-share target, not as a percentage of missing
documents. For example, a 37-byte document on one of two shards has a theoretical
target of 18.5 bytes per shard and 100% deviation. It cannot be split in half, so the
report marks it `EXPECTED` and explains that no balancing action is required.
On MongoDB 6.0+, this exception requires valid, size-consistent document counts on
every returned shard, exactly one reported document in total, data on only one shard,
and no jumbo chunks. Its raw sizes, shares, target, and deviation remain visible in
JSON and Markdown. It does not add to `impactedNamespaces`; it is counted separately
in `data.summary.expectedSingleDocumentNamespaces`. With no other issues, the task is
`OK`, but does not claim that these single-document collections are evenly balanced.

The check still returns `WARN` when:
- A collection outside that exception exceeds `--warn-threshold` deviation from an equal share (default 25%). Exactly 25% does not warn with the default threshold.
- A collection has jumbo chunks, even if only one document is reported.
- A pre-6.0 collection has too few chunks to assess its distribution.

For example, 70 MB and 30 MB on two shards gives a target of 50 MB per shard and
40% deviation, so it warns at the default threshold. Missing, invalid, or contradictory
counts do not qualify for the single-document exception. There is no blanket
exemption based on collection name or small byte size. Internal service metadata
is identified separately but follows the same assessment rules.
Reported document counts come from per-shard `collStats` and can include orphans.
Do not enable balancing or move chunks during mongosync; review application placement
after commit and `canWrite: true`. The tool's percentage rule is not a determination
of MongoDB balancer compliance.

Per-namespace query failures are retained in `data.errors` as `{ns, command, message}`
entries in every verbosity mode. The optional `impacted` view also retains failed,
insufficient, and expected assessments under `data.perNamespace`. `data.summary.namespacesChecked`
counts attempted namespaces; `namespacesAssessed`, `failedNamespaces`, and
`insufficientForAssessment` distinguish completed assessments, query/measurement
failures, and insufficient legacy samples. Any failed namespace makes the task
`ERROR`, even when other namespaces are balanced.

### `check_balancer.js` — Balancer state
Reads `config.settings` for `{ _id: "balancer" }` on the destination. Returns `WARN`
if the balancer is on and `SKIP` if the destination is not a `mongos`. The check
does not change balancer state. During mongosync, follow the migration tool's
balancer requirements rather than changing cluster settings just to clear a warning.

### `orphans_check.js` - Orphan documents
Reports destination orphan-document counts, sizes, and per-shard percentages using
`$shardedDataDistribution`, alongside chunk counts from the config database. Its
stable task identifier is `check_orphans_on_destination`.

Returns `WARN` when a shard's orphan count divided by its physical document count
(owned plus orphaned documents) exceeds `--warn-threshold`. The runner's default
is 25%; this is a reporting threshold, not an acceptable data-loss allowance.
Per-shard orphan percentages can remain at 100% while cleanup is pending. The
check does not delete documents or trigger cleanup.

Returns `SKIP` when the destination is not a mongos or the distribution stage is
unsupported. Successfully finding no sharded collections returns `OK`.

### `check_free_disk_space.js` — Free disk
Reports per-node free disk space on the destination via `admin.stats()` (`fsUsedSize` / `fsTotalSize`). Warns when any node's free fraction falls below `WARN_THRESHOLD`. Returns `SKIP` when no node reports those fields (in-memory engine, very old server, some managed environments). Detects the destination server version and only sends the `freeStorage: 1` option on MongoDB 4.4+.

### `check_cluster_stability.js` — Cluster stability
Samples `getDiagnosticData` twice, one second apart, on every data-bearing member of a replica set. For sharded destinations, it discovers and samples each listed replica-set primary, including the config replica set when listed. The report includes system memory, CPU user and iowait, disk average queue lengths, WiredTiger cache fill ratios, and tcmalloc pageheap fragmentation. Arbiters are excluded.

The check warns when available memory is below 10%, CPU user exceeds 75%, CPU iowait exceeds 5%, average disk queue length exceeds 10, WiredTiger cache fill exceeds 85%, or dirty leaf cache fill exceeds 5%. Missing CPU, disk-queue, or WiredTiger metrics are reported as unavailable and produce an overall `WARN`; missing required memory metrics make that member unavailable. `getDiagnosticData` and `replSetGetStatus` permissions are required. For sharded clusters, the user also needs `listShards` access and direct network connectivity to the shard nodes.

Warning summaries name each affected host and replica-set role alongside its
measured values. Disk-queue warnings include the device name; sharded checks also
include the shard and replica-set identifiers. Unavailable metrics or members are
identified by host with the relevant reason. These details appear in the terminal
verdict, JSON message, and Markdown summary; the full measurements remain in `data.members`.

For Atlas MongoDB 9 destinations, an advertised member port of `27117` is rewritten to `27017` by default. Set the optional `modifyPort` global to `false` to disable this rewrite. `SHARD_DIRECT_PORT`, when set, overrides the port for direct shard connections.

Direct-member connections replace the seed list with the discovered member, including
bracketed IPv6 addresses. Credentials, database path, explicit authentication/TLS
settings, and other applicable options are retained. The discovered replica-set name
and `directConnection=true` replace seed-topology options; SRV-only and load-balanced
options are removed for the physical member connection.

For SRV inputs without an explicit `authSource`, the check uses `connectionStatus`
on the authenticated seed to retain the effective authentication database, including
DNS TXT defaults. If that information cannot be determined, the check returns
`ERROR` instead of guessing. Unauthenticated connections retain native database
defaults. Standard shard URIs do not implicitly gain TLS or `authSource=admin`.

`modifyPort`, `SHARD_DIRECT_PORT`, and task verbosity settings are script-level
settings, not CLI flags. Customizing them in this executable requires editing the
relevant task source and rebuilding.

---

## Output

All locations below use the parent directory of `--out`, or the current working
directory when `--out` is omitted.

| Output | Location | When Written |
| --- | --- | --- |
| Aggregate JSON | `--out`, defaulting to `migration-cutover-readiness-check_report.json` | After task execution, including reported check failures |
| Detailed Markdown summary | Filename from `--summary-out` | When requested |
| Standalone index Markdown | `index_details.md` | When unexpected or expected index differences have reportable rows |
| Legacy summary CSV | Filename from `--csv-out` | When requested |
| Activity log | `migration-cutover-readiness-check.log` | Appended during a run |

Create the selected output directory before running. File-open/write failures
return exit code `1`; invalid arguments can stop execution before reports are written.
Reports and logs can contain database, collection, index, and host names even after
URI credentials are redacted. Keep them private.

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

Progress goes to stderr and does not change the JSON, Markdown, or CSV reports. Redirected
output, `TERM=dumb`, and terminals narrower than 70 columns use plain start/end
lines with a running update every 30 seconds. Add `--no-progress` to disable all
task progress. Skipped checks count toward execution progress but remain excluded
from the final report and verdict totals.

### Terminal Verdict

After the run, the tool prints its verdict to stderr. These illustrative examples
assume all seven checks apply; the actual count excludes skipped checks:

```text
 All 7 applicable checks passed. Confirm migration completion before cutover.
   JSON: ./out/migration-cutover-readiness-check_report.json
   Markdown: ./out/summary.md
```

or a punch list of what to look at:

```text
 Attention: 2 of 7 checks need review (1 WARN, 1 ERROR):
   - check_balancer — WARN: Balancer is ON on the destination cluster ...
   - chunk_distribution_compare — ERROR: Destination collections: permission denied

See details:
   JSON report : ./out/migration-cutover-readiness-check_report.json
   Summary MD  : ./out/summary.md
```

### Aggregate JSON

Written to the JSON report file selected by `--out`, or the default report file
in the current working directory. One object with a `results[]` array, one entry
per non-skipped task:

```json
{
  "migrationCutoverReadinessCheckVersion": "0.9.0",
  "results": [
    {
      "task": "storage_size_compare",
      "status": "OK",
      "message": "Destination storage (1.28TB) vs source (1.23TB): within threshold.",
      "data": {},
      "scriptFile": "tasks/storage_size.js"
    }
  ]
}
```

Field meanings:

- `migrationCutoverReadinessCheckVersion` - runner version for interpreting the report schema.
- `task` — stable check identifier.
- `status` — `OK`, `WARN`, or `ERROR`. (`SKIP` tasks are filtered out of the final report.)
- `message` — one-line human summary.
- `data` — structured task-specific payload (the numbers).
- `raw` — sanitized subprocess output, retained only for subprocess/parse failures; successfully parsed results are not duplicated.
- `scriptFile` — task file that produced the result.

An `EXPECTED` per-namespace assessment is contextual detail, not a fourth task
status. Recognized temporary index changes and qualifying single-document placement
remain visible without making an otherwise healthy task warn.

### Markdown Summary

Written when `--summary-out` is provided. The overview lists every non-skipped check,
its status, and findings. Separate tables show all reported balance issues and index
differences, including expected mongosync indexes and the exact temporary option changes.

```bash
mkdir -p out
./migration-cutover-readiness-check \
  --source-uri-file ./source-uri \
  --dest-uri-file ./destination-uri \
  --out ./out/migration-cutover-readiness-check_report.json \
  --summary-out summary.md
```

Example balance detail:

| Namespace | Result | Destination Distribution | Equal-Share Target Per Shard | Difference | Context |
| --- | --- | --- | --- | --- | --- |
| crm.__counters | EXPECTED | shard-a: 37 B (100%); shard-b: 0 B (0%) | 18.5 B | 100% deviation (informational) | One document cannot be split across shards. No balancing action is required. |

Tables escape embedded pipes, markup, and line breaks. Output remains credential-redacted.
`--csv-out` still writes the legacy `task,status,message` CSV for existing integrations;
it can be used alongside `--summary-out`. Existing CSV files are not renamed or deleted.

### Index Details Markdown

When the index check detects missing, unexpected extra, or expected migration differences,
the tool writes `index_details.md` automatically beside the JSON report (no flag needed).
It uses the same index table as the Markdown summary, with its own heading and index-check
status. For example:

| Namespace | Result | Source / Destination Index Counts | Missing on Destination | Unexpected Extras | Expected During Migration |
| --- | --- | --- | --- | --- | --- |
| orders.events | WARN | 5 / 3 | 2: userId_1, ttl_ts_1 | 0 | |
| users.profile | EXPECTED | 4 / 5 | 0 | 0 | 1 expected difference: _mongosync_dummy_shard_key_index. Removed during commit; do not drop manually. |

Detailed namespace data retains all index names. Compact task output retains its sample
names and explicitly marks omitted names as `(+N more)`. Expected differences do not
inflate the missing/extra counts. Atlas availability metadata is labeled separately;
it is not temporary mongosync data removed during commit.

If the current run has no reportable index differences, this file is not written
or deleted. An existing copy may therefore belong to an older run; use the current
JSON/summary and the terminal's `Index MD` link to identify newly generated output.

The automatic index CSV is no longer generated. Existing `index_details.csv` files are
left untouched; use the Markdown report for the current run. This does not change
the optional legacy summary CSV produced by `--csv-out`.

If Markdown or CSV output cannot be written or closed (or a CSV cannot be flushed), the runner exits `1` and
reports the output failure instead of printing a completed verdict. The JSON
report may already exist, but the failed output may be incomplete and should not be
used; correct the output problem and rerun.

### Logs

The tool appends activity logs to `migration-cutover-readiness-check.log` beside
the JSON report, using the current working directory when `--out` is omitted.

The log, JSON report, Markdown summary, legacy summary CSV, and automatic index-details Markdown are created with
owner-only permissions (`0600`). Existing output files are also tightened to `0600`
when reused.

- MongoDB credentials in URIs (including credentials embedded in task error messages) are masked as `***:***@`.
- Sensitive URI query parameters such as `tlsCertificateKeyFilePassword`, `proxyPassword`, `awsSessionToken`, and nested `AWS_SESSION_TOKEN` values in `authMechanismProperties` are replaced with `***` before output is persisted.
- `SKIP` tasks are not logged as task results.
- For `ERROR` results caused by no/bad output from `mongosh`, the tail of stderr (sanitized) is appended to the message to aid debugging.

---

## Troubleshooting

**`mongosh executable not found`** — Install mongosh, make sure it is on your `PATH`, or provide its location with `--mongosh-path /absolute/path/to/mongosh`.

**Connection or server-selection errors** - Check the URI file or configured
environment variable, authentication database, DNS, TLS options, and network/access-list
rules. Confirm both endpoints are reachable. A successful mongos connection does
not establish direct connectivity to the shard members used by stability checks.
Do not move credentials into command-line arguments while debugging.

**`Script timed out after 5m0s`** — A check ran longer than its timeout. For known-slow checks the default is already 20–60 minutes; bump globally with `--exec-timeout 90m` or disable entirely with `--exec-timeout 0`.

**`mongosh produced no output` or `Script did not return JSON`** - Inspect the
sanitized message and `raw` diagnostic field when present. Connection timeouts,
permission failures, or shell errors may prevent a script from printing its task
JSON. These are check failures, not successful empty results.

**A check shows `SKIP`** — The check doesn't apply to your topology. For example, sharded-only checks SKIP on replica sets; the free-disk check SKIPs on in-memory storage engines.

**Expected differences still appear in the report** - This is intentional. Review
their explanations; do not remove mongosync's temporary indexes manually. Use
`--strict` after migration commit to check restored index definitions.

**An output path fails** - Create its parent directory and confirm it is writable.
An existing JSON file does not prove that the Markdown or CSV outputs completed.

**Output filenames must be distinct** - Give the JSON, Markdown summary, and CSV
different filenames. The names `index_details.md` and
`migration-cutover-readiness-check.log` are reserved for automatic outputs.
Directory components on summary/CSV arguments do not distinguish their filenames.

---

## For Contributors

Everything below this line is for people working **on** the tool, not just using it.

### Project Layout

```text
migration-cutover-readiness-check/
├─ main.go                         # Go runner
├─ main_test.go                    # runner, security, and output regressions
├─ tasks/                          # embedded mongosh mini-scripts (each one is a check)
│  ├─ check_balancer.js            # destination balancer state
│  ├─ check_free_disk_space.js     # destination free disk space
│  ├─ check_cluster_stability.js   # destination member stability metrics
│  ├─ chunk_distribution.js        # destination shard chunk/data balance
│  ├─ index_count.js               # source vs destination index definitions
│  ├─ orphans_check.js             # destination orphan-document metrics
│  └─ storage_size.js              # source vs destination storage usage
├─ testdata/                       # Node.js task regression tests, not embedded
├─ go.mod
├─ go.sum
├─ .github/workflows/ci.yml         # tests, audits, builds, draft releases
├─ LICENSE
├─ THIRD_PARTY_NOTICES.md
├─ out/                           # local generated reports (gitignored)
└─ migration-cutover-readiness-check # compiled binary, if built locally (gitignored)
```

### Build from Source

Requires Go 1.26.11 or later (enforced by `go.mod`). With the default
`GOTOOLCHAIN=auto`, an older Go installation can download the required toolchain.
With `GOTOOLCHAIN=local`, install a sufficiently recent compiler yourself; an older
compiler is rejected rather than producing a binary with its vulnerable standard
library. Keep the compiler updated as new security patches are released.

From the repo root:

```bash
CGO_ENABLED=0 go build -mod=readonly -trimpath -o migration-cutover-readiness-check .
```

`-trimpath` removes local build paths, `-mod=readonly` prevents implicit dependency
changes, and `CGO_ENABLED=0` avoids requiring a platform C toolchain or shared C
libraries. Git build metadata is retained for provenance. These flags do not
replace tests or vulnerability scans.

To produce all four release binaries with the verified Go 1.26.11 toolchain:

```bash
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -mod=readonly -trimpath -o dist/migration-cutover-readiness-check-darwin-arm64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -mod=readonly -trimpath -o dist/migration-cutover-readiness-check-darwin-amd64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -trimpath -o dist/migration-cutover-readiness-check-linux-amd64
GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -mod=readonly -trimpath -o dist/migration-cutover-readiness-check-linux-arm64
cp LICENSE THIRD_PARTY_NOTICES.md dist/
```

Release outputs in `dist/` are gitignored. Verify the compiler embedded in each
artifact with `go version -m dist/migration-cutover-readiness-check-darwin-arm64` (substitute the target).
Before publishing, run both source and binary vulnerability scans:

```bash
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -mode=binary dist/migration-cutover-readiness-check-darwin-arm64
```

Repeat the binary scan for every artifact. A source scan alone can use a different
Go toolchain and miss vulnerabilities in an older built executable. Update the
pinned compiler and scanner as patched releases become available. Cross-building
does not replace runtime testing on each supported platform.

### Tests

```bash
go test -race -count=1 ./...
go vet ./...
```

Use Node.js 24 to match CI. The JavaScript suites cover index comparison,
shard balance, cluster stability, and single-host/multi-host/SRV/IPv6 URI handling
across all seven tasks. The Go suite invokes these suites but skips them when
`node` is unavailable. To run them directly:

```bash
node --test testdata/*.test.js
```

These tests do not connect to MongoDB. Test fixtures live outside `tasks/` so they
are not embedded as production checks.

`TestThirdPartyNotices` checks the reviewed compiler version, production module
versions for all four release targets, and retained upstream license/patent text.
Compiler or dependency changes require a fresh notice review, including embedded
data and source headers; the automated check is not a legal clearance decision.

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
  with the project license and third-party notices for seven days.

Actions are pinned to immutable commits. Jobs have read-only repository access
except the tag-only draft-release job, which can create a release. Pull-request
code does not receive release credentials. Keep the action pins, Go requirement,
Node.js version, and pinned actionlint/govulncheck versions current.

After the reviewed changes have passed CI on `main`, tag the intended commit with
the version in `appVersion` in `main.go`. For example, for version `0.9.0`:

```bash
git tag v0.9.0
git push origin v0.9.0
```

The tag runs the same checks and builds. Only if they pass does CI create a
**draft** GitHub release containing the four binaries, `SHA256SUMS`, and generated
release notes, plus the project `LICENSE` and `THIRD_PARTY_NOTICES.md` files.
Checksums cover both notice files as well as the binaries. Review the notes and
artifacts, then publish the draft manually after publication approval.
Ordinary pushes, pull requests, and manual workflow runs never create a release.
An existing release is not overwritten; resolve it explicitly before rerunning a
failed release-creation job.

To verify a downloaded artifact on macOS, download `SHA256SUMS` beside it and run
`shasum -a 256 migration-cutover-readiness-check-darwin-arm64`, comparing the result with the matching
entry in `SHA256SUMS`. Use the corresponding filename for other targets.

Before publication, repository administrators should require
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
`WARN_THRESHOLD`, and `INDEX_COMPARISON_MODE`, followed by the embedded task source,
to `mongosh` over stdin. No external task directory or URI-bearing path is used at
runtime. The configured source/destination URI environment variables are removed
from the child's environment.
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

[Third-party notices](THIRD_PARTY_NOTICES.md) retain the licenses and attributions
for linked Go modules, Unicode data, and the Go runtime/standard library. Include
both `LICENSE` and `THIRD_PARTY_NOTICES.md` whenever redistributing binaries,
including locally built copies. External tools such as mongosh are not bundled.
