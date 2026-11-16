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
    WARN_THRESHOLD: 0.25,
    VERBOSITY: options.verbosity || "impacted",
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
              return options.stats || { ok: 1, shards: { "shard-a": { size: 100 }, "shard-b": { size: 100 } } };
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
  const result = assess({ stats: { ok: 1, shards: { "shard-a": { size: 900 }, "shard-b": { size: 100 } } } });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.perNamespace[namespace].balanceBy, "dataSize");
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
  const result = assess({ version: 5, chunks: [{ _id: "shard-a", chunks: 1 }] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.insufficientForAssessment, 1);
  assert.equal(result.data.summary.namespacesAssessed, 0);
  assert.equal(result.data.perNamespace[namespace].assessment, "INSUFFICIENT_CHUNKS");
  assert.match(result.data.perNamespace[namespace].explain, /Too few chunks/);
  assert.match(result.message, /Too few chunks/);
});