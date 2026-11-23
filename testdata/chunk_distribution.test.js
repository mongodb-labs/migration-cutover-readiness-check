const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const script = fs.readFileSync(path.join(__dirname, "..", "tasks", "chunk_distribution.js"), "utf8");
const namespace = "application.orders";

function assess(options = {}) {
  const output = [];
  const version = options.version || 8;
  const namespaces = options.namespaces || [namespace];
  const config = {
    shards: {
      find: () => ({ map: mapper => ({ toArray: () => (options.shards || ["shard-a", "shard-b"]).map(shard => mapper({ _id: shard })) }) })
    },
    collections: {
      find: () => ({ forEach: callback => namespaces.forEach(name => callback({ _id: name, key: { account: 1 }, uuid: name })) })
    },
    chunks: {
      aggregate(pipeline) {
        const match = pipeline[0].$match;
        const name = version >= 5 ? match.uuid : match.ns;
        assert(namespaces.includes(name), "chunk query must use the version-appropriate namespace key");
        if (options.chunkErrors && options.chunkErrors[name]) throw new Error(options.chunkErrors[name]);
        return { toArray: () => options.chunks || [{ _id: "shard-a", chunks: 5 }, { _id: "shard-b", chunks: 5 }] };
      }
    }
  };
  vm.runInNewContext(script, {
    DEST_URI: "destination",
    SOURCE_URI: options.sourceVersionError ? "source" : "",
    WARN_THRESHOLD: options.threshold ?? 0.25,
    VERBOSITY: options.verbosity,
    print: value => output.push(JSON.parse(value)),
    Mongo: function (side) {
      return {
        getDB(databaseName) {
          if (databaseName === "config") return config;
          return {
            runCommand(command) {
              if (command.hello || command.isMaster) return { ok: 1, msg: "isdbgrid" };
              if (command.buildInfo) {
                if (options.versionError || (side === "source" && options.sourceVersionError)) throw new Error("buildInfo denied");
                return options.buildInfo || { ok: 1, version: `${version}.0.0`, versionArray: [version, 0, 0] };
              }
              assert(command.collStats && version >= 6, "legacy checks must not request collStats");
              const name = `${databaseName}.${command.collStats}`;
              if (options.statsErrors && options.statsErrors[name]) throw new Error(options.statsErrors[name]);
              return (options.statsByNamespace && options.statsByNamespace[name]) || options.stats || { ok: 1, shards: { "shard-a": { size: 100 }, "shard-b": { size: 100 } } };
            }
          };
        }
      };
    }
  });
  assert.equal(output.length, 1);
  return output[0];
}

test("modern balance uses bytes even when chunk counts are uneven", () => {
  const result = assess({ chunks: [{ _id: "shard-a", chunks: 9 }, { _id: "shard-b", chunks: 1 }] });
  assert.equal(result.status, "OK");
  assert.equal(result.data.summary.balanceMetric, "dataSize");
});

test("modern data-size imbalance still warns", () => {
  const result = assess({ verbosity: "impacted", stats: { ok: 1, shards: { "shard-a": { size: 900 }, "shard-b": { size: 100 } } } });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.perNamespace[namespace].balanceBy, "dataSize");
});

test("summary explains data shares, equal-share deviation, and single-document collections", () => {
  const result = assess({ namespaces: ["crm.__counters"], stats: { ok: 1, shards: { "shard-a": { size: 37, count: 1 } } } });
  assert.equal(result.status, "OK");
  assert.equal(result.data.summary.impactedNamespaces, 0);
  assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 1);
  assert.equal(result.data.summary.namespacesAssessed, 1);
  assert.match(result.message, /No unexpected shard-balance issues/);
  assert.doesNotMatch(result.message, /evenly balanced/);
  assert.deepEqual(result.data.perNamespace, {});
  const finding = result.data.quickSummary[0];
  assert.equal(finding.ns, "crm.__counters");
  assert.equal(finding.assessment, "EXPECTED");
  assert.equal(finding.totalBytes, 37);
  assert.equal(finding.reportedDocuments, 1);
  assert.equal(finding.targetPerShard, "18.5 B");
  assert.equal(finding.maxDeviationPercent, 100);
  assert.equal(finding.thresholdPercent, 25);
  assert.deepEqual(finding.shards.map(shard => [shard.shard, shard.bytes, shard.sharePercent]), [["shard-a", 37, 100], ["shard-b", 0, 0]]);
  assert.match(finding.context, /cannot be split/);
  assert.match(finding.context, /no balancing action is required/);
  assert.match(finding.explain, /informational.*not a balance warning/);
  assert.match(result.data.balanceNarrative, /not proof of missing data/);
  assert.match(result.data.guidance, /Do not move chunks/);
});

test("expected single-document placement stays visible at every verbosity", () => {
  for (const verbosity of ["summary", "impacted", "full"]) {
    const result = assess({ verbosity, stats: { ok: 1, shards: { "shard-a": { size: 37, count: 1 }, "shard-b": { size: 0, count: 0 } } } });
    assert.equal(result.status, "OK");
    assert.equal(result.data.quickSummary[0].assessment, "EXPECTED");
    if (verbosity !== "summary") {
      assert.equal(result.data.perNamespace[namespace].assessment, "EXPECTED");
      assert.match(result.data.perNamespace[namespace].dataSize.explain, /Expected placement/);
    }
  }
});

test("jumbo chunks still warn even for one reported document", () => {
  const result = assess({ chunks: [{ _id: "shard-a", chunks: 2, jumbo: 1 }], stats: { ok: 1, shards: { "shard-a": { size: 37, count: 1 } } } });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.impactedNamespaces, 1);
  assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 0);
  assert.equal(result.data.quickSummary[0].hasJumbo, true);
  assert.match(result.data.quickSummary[0].context, /Jumbo chunks/);
});

test("unknown, invalid, or multiple document counts never receive the single-document exception", () => {
  for (const count of [undefined, null, "1", -1, 0, 1.5, NaN, Infinity, 2]) {
    const result = assess({ namespaces: ["crm.__counters"], stats: { ok: 1, shards: { "shard-a": { size: 37, count } } } });
    assert.equal(result.status, "WARN");
    assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 0);
  }
  for (const otherShard of [{ size: 0 }, { size: 0, count: 1 }, { size: 3, count: 0 }]) {
    const result = assess({ stats: { ok: 1, shards: { "shard-a": { size: 37, count: 1 }, "shard-b": otherShard } } });
    assert.equal(result.status, "WARN");
    assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 0);
  }
  const inconsistent = assess({ stats: { ok: 1, shards: { "shard-a": { size: 0, count: 1 }, "shard-b": { size: 37, count: 0 } } } });
  assert.equal(inconsistent.status, "WARN");
  assert.equal(inconsistent.data.summary.expectedSingleDocumentNamespaces, 0);
});

test("expected placement cannot hide an imbalanced collection or a query failure", () => {
  for (const withFailure of [false, true]) {
    const namespaces = ["application.single", namespace];
    if (withFailure) namespaces.push("application.failed");
    const result = assess({
      namespaces,
      statsByNamespace: {
        "application.single": { ok: 1, shards: { "shard-a": { size: 37, count: 1 } } },
        [namespace]: { ok: 1, shards: { "shard-a": { size: 900, count: 9 }, "shard-b": { size: 100, count: 1 } } }
      },
      chunkErrors: withFailure ? { "application.failed": "chunk lookup denied" } : {}
    });
    assert.equal(result.status, withFailure ? "ERROR" : "WARN");
    assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 1);
    assert.equal(result.data.summary.impactedNamespaces, 1);
    assert.equal(result.data.summary.failedNamespaces, withFailure ? 1 : 0);
    assert.deepEqual(result.data.quickSummary.map(finding => finding.assessment), withFailure ? ["ERROR", "IMBALANCED", "EXPECTED"] : ["IMBALANCED", "EXPECTED"]);
  }
});

test("one-document candidates cannot hide failed size measurements", () => {
  const result = assess({ stats: { ok: 1, shards: { "shard-a": { count: 1 } } } });
  assert.equal(result.status, "ERROR");
  assert.equal(result.data.summary.expectedSingleDocumentNamespaces, 0);
});

test("imbalance warns only above the configured equal-share deviation threshold", () => {
  for (const [threshold, size, expectedStatus] of [[0.25, 625, "OK"], [0.25, 626, "WARN"], [0.1, 550, "OK"], [0.1, 551, "WARN"]]) {
    const result = assess({ threshold, stats: { ok: 1, shards: { "shard-a": { size, count: 5 }, "shard-b": { size: 1000 - size, count: 5 } } } });
    assert.equal(result.status, expectedStatus);
  }
});

test("summary identifies internal metadata without suppressing its warning", () => {
  const result = assess({ verbosity: "summary", namespaces: ["__mdb_internal_mongosync.lastWriteStates.analytics"], stats: { ok: 1, shards: { "shard-a": { size: 900 }, "shard-b": { size: 100 } } } });
  assert.equal(result.status, "WARN");
  assert.match(result.data.quickSummary[0].context, /Internal service metadata/);
  assert.equal(result.data.quickSummary[0].reportedDocuments, undefined);
  assert.equal(result.data.quickSummary[0].maxDeviationPercent, 80);
});

test("summary retains every affected namespace rather than silently truncating the list", () => {
  const namespaces = Array.from({ length: 15 }, (_, index) => `application.collection${index}`);
  const result = assess({ verbosity: "summary", namespaces, stats: { ok: 1, shards: { "shard-a": { size: 900 }, "shard-b": { size: 100 } } } });
  assert.equal(result.data.quickSummary.length, namespaces.length);
});

test("summary uses chunk units for legacy imbalance and preserves failures", () => {
  const result = assess({ verbosity: "summary", version: 5, chunks: [{ _id: "shard-a", chunks: 9 }, { _id: "shard-b", chunks: 1 }] });
  assert.equal(result.data.quickSummary[0].targetPerShard, "5 chunks");
  assert.equal(result.data.quickSummary[0].shards[0].amount, "9 chunks");
  const failed = assess({ verbosity: "summary", chunkErrors: { [namespace]: "chunk lookup denied" } });
  assert.deepEqual(failed.data.quickSummary, [{ ns: namespace, assessment: "ERROR", explain: "chunk lookup denied" }]);
  const insufficient = assess({ verbosity: "summary", version: 5, chunks: [{ _id: "shard-a", chunks: 1 }] });
  assert.equal(insufficient.data.quickSummary[0].assessment, "INSUFFICIENT_CHUNKS");
});

for (const version of [4, 5]) {
  test(`MongoDB ${version} keeps the chunk-count verdict`, () => {
    const result = assess({ version });
    assert.equal(result.status, "OK");
    assert.equal(result.data.summary.balanceMetric, "chunkCount");
  });
}

for (const verbosity of ["summary", "impacted", "full"]) {
  for (const failure of ["chunks", "collStats-throw", "collStats-command"]) {
    test(`${failure} failure cannot pass with ${verbosity} verbosity`, () => {
      const reason = "not authorized to read destination measurements";
      const options = { verbosity };
      if (failure === "chunks") options.chunkErrors = { [namespace]: reason };
      if (failure === "collStats-throw") options.statsErrors = { [namespace]: reason };
      if (failure === "collStats-command") options.stats = { ok: 0, errmsg: reason };
      const result = assess(options);
      assert.equal(result.status, "ERROR");
      assert.equal(result.data.summary.failedNamespaces, 1);
      assert.equal(result.data.summary.namespacesAssessed, 0);
      assert.deepEqual(result.data.errors, [{ ns: namespace, command: failure === "chunks" ? "config.chunks" : "collStats", message: reason }]);
      if (verbosity !== "summary") {
        assert.equal(result.data.perNamespace[namespace].assessment, "ERROR");
        assert.equal(result.data.perNamespace[namespace].__error, reason);
      }
      assert.match(result.message, /failed|unable|incomplete/i);
    });
  }
}

test("a failed namespace cannot be hidden by a successful namespace", () => {
  const result = assess({
    namespaces: [namespace, "application.events"],
    chunkErrors: { [namespace]: "chunk lookup failed" },
    verbosity: "full"
  });
  assert.equal(result.status, "ERROR");
  assert.equal(result.data.summary.failedNamespaces, 1);
  assert.equal(result.data.summary.namespacesAssessed, 1);
  assert.equal(result.data.perNamespace["application.events"].assessment, "OK");
});

test("legacy chunk-query failures also fail the check", () => {
  const result = assess({ version: 4, chunkErrors: { [namespace]: "chunk lookup failed" } });
  assert.equal(result.status, "ERROR");
  assert.equal(result.data.errors[0].message, "chunk lookup failed");
});

for (const [name, shards] of [
  ["missing", undefined],
  ["empty", {}],
  ["array", []],
  ["missing size", { "shard-a": {} }],
  ["string size", { "shard-a": { size: "100" } }],
  ["non-finite size", { "shard-a": { size: NaN } }],
  ["negative size", { "shard-a": { size: -1 } }]
]) {
  test(`collStats with ${name} shard data cannot pass`, () => {
    const result = assess({ stats: { ok: 1, shards } });
    assert.equal(result.status, "ERROR");
    assert.equal(result.data.summary.failedNamespaces, 1);
    assert.match(result.data.errors[0].message, /collStats.*size/);
  });
}

test("zero bytes remain a valid measurement for an empty collection", () => {
  const result = assess({ stats: { ok: 1, shards: { "shard-a": { size: 0 }, "shard-b": { size: 0 } } }, verbosity: "full" });
  assert.equal(result.status, "OK");
  assert.equal(result.data.perNamespace[namespace].assessment, "EMPTY");
  assert.equal(result.data.summary.namespacesAssessed, 1);
});

test("unknown destination versions cannot silently select legacy chunk counting", () => {
  for (const options of [{ versionError: true }, { buildInfo: { ok: 0, errmsg: "buildInfo denied" } }, { buildInfo: { ok: 1 } }]) {
    const result = assess(options);
    assert.equal(result.status, "ERROR");
    assert.match(result.message, /Destination version:.*buildInfo/);
  }
});

test("unavailable optional source version does not fail destination balance", () => {
  const result = assess({ sourceVersionError: true });
  assert.equal(result.status, "OK");
  assert.equal(result.data.versions.source, null);
});

test("no destination shards is an error rather than an empty balanced cluster", () => {
  const result = assess({ shards: [] });
  assert.equal(result.status, "ERROR");
  assert.match(result.message, /no shards returned/);
});

test("no sharded collections remains a successful no-op", () => {
  const result = assess({ namespaces: [] });
  assert.equal(result.status, "OK");
  assert.equal(result.data.summary.namespacesAssessed, 0);
});

test("insufficient legacy chunks warn and retain the incomplete assessment", () => {
  const result = assess({ verbosity: "impacted", version: 5, chunks: [{ _id: "shard-a", chunks: 1 }] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.insufficientForAssessment, 1);
  assert.equal(result.data.summary.namespacesAssessed, 0);
  assert.equal(result.data.perNamespace[namespace].assessment, "INSUFFICIENT_CHUNKS");
  assert.match(result.data.perNamespace[namespace].explain, /Too few chunks/);
  assert.match(result.message, /Too few chunks/);
});