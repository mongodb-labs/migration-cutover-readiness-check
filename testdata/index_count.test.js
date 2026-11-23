const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const script = fs.readFileSync(path.join(__dirname, "..", "tasks", "index_count.js"), "utf8");
const uniqueIndex = { name: "email_1", key: { email: 1 }, unique: true };
const plainIndex = { name: "email_1", key: { email: 1 } };
const ttlIndex = { name: "ts_1", key: { ts: 1 }, expireAfterSeconds: 86400 };
const relaxedTTL = { ...ttlIndex, expireAfterSeconds: 2147483647 };
const hiddenIndex = { name: "account_1", key: { account: 1 }, hidden: true };
const visibleIndex = { name: "account_1", key: { account: 1 } };
const dummyIndex = { name: "_mongosync_dummy_shard_key_index", key: { email: 1, _id: 1, c2c_key_reserved: 1 } };

function compare(options = {}) {
  const catalogs = {
    source: options.sourceDatabases || { application: { records: options.source || [] } },
    destination: options.destinationDatabases || { application: { records: options.destination || [] } }
  };
  const output = [];
  const context = {
    SOURCE_URI: "source",
    DEST_URI: "destination",
    print: value => output.push(JSON.parse(value)),
    Mongo: function (side) {
      return {
        getDB(databaseName) {
          return {
            runCommand(command) {
              if (!command.listDatabases) return options.sharded ? { ok: 1, msg: "isdbgrid" } : { ok: 1, setName: "rs0" };
              return { ok: 1, databases: ["admin", "config", "local", ...Object.keys(catalogs[side])].map(name => ({ name })) };
            },
            getCollectionInfos() {
              if (options.databaseError === side) throw new Error("listCollections denied");
              return Object.keys(catalogs[side][databaseName]).map(name => ({ name }));
            },
            getCollection(collectionName) {
              return {
                getIndexes() {
                  if (options.indexError === side) throw new Error("listIndexes denied");
                  return catalogs[side][databaseName][collectionName];
                }
              };
            }
          };
        }
      };
    }
  };
  if (options.mode !== undefined) context.INDEX_COMPARISON_MODE = options.mode;
  vm.runInNewContext(script, context);
  assert.equal(output.length, 1);
  return output[0];
}

test("strict mode preserves unique, TTL, and hidden mismatches", () => {
  const result = compare({ mode: "strict", source: [uniqueIndex, ttlIndex, hiddenIndex], destination: [plainIndex, relaxedTTL, visibleIndex] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.comparisonMode, "strict");
  assert.equal(result.data.summary.totalMissingIndexes, 3);
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 3);
  assert.deepEqual(result.data.expectedDifferences, []);
});

test("the default records only documented temporary pre-cutover transformations", () => {
  const result = compare({ source: [uniqueIndex, ttlIndex, hiddenIndex], destination: [plainIndex, relaxedTTL, visibleIndex] });
  assert.equal(result.status, "OK");
  assert.equal(result.data.comparisonMode, "mongosync-precommit");
  assert.equal(result.data.summary.totalMissingIndexes, 0);
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 0);
  assert.equal(result.data.summary.expectedMongosyncDifferences, 3);
  assert.deepEqual(result.data.expectedDifferences.map(entry => entry.differences[0].option), ["unique", "expireAfterSeconds", "hidden"]);
  assert(result.data.expectedDifferences.every(entry => entry.namespace === "application.records"));
  assert.match(result.message, /--strict after cutover/);
});

test("multiple temporary changes on the same index are recorded together", () => {
  const source = [{ ...ttlIndex, unique: true, hidden: true }];
  const destination = [{ ...relaxedTTL, unique: false, hidden: false }];
  const result = compare({ mode: "mongosync-precommit", source, destination });
  assert.equal(result.status, "OK");
  assert.equal(result.data.expectedDifferences[0].differences.length, 3);
});

test("dummy shard-key indexes remain visible as expected before commit", () => {
  const result = compare({ sharded: true, source: [uniqueIndex], destination: [plainIndex, dummyIndex] });
  assert.equal(result.status, "OK");
  assert.equal(result.data.summary.totalSourceIndexes, 1);
  assert.equal(result.data.summary.totalDestinationIndexes, 2);
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 0);
  assert.equal(result.data.summary.impactedNamespaces, 0);
  assert.equal(result.data.summary.expectedMongosyncDifferences, 2);
  assert.equal(result.data.summary.expectedTemporaryIndexesOnDestination, 1);
  const expected = result.data.expectedDifferences.find(entry => entry.kind === "temporaryIndex");
  assert.equal(expected.destinationIndex, dummyIndex.name);
  assert.equal(expected.sourceIndex, null);
  assert.deepEqual(expected.differences, [{ option: "presence", source: false, destination: true }]);
  assert.match(expected.reason, /drops it during commit/);
  assert.match(result.message, /1 temporary mongosync shard-key index/);
  const summary = result.data.quickSummary[0];
  assert.equal(summary.assessment, "EXPECTED");
  assert.equal(summary.expectedDifferenceCount, 2);
  assert.deepEqual(summary.expectedIndexNames, [dummyIndex.name, plainIndex.name]);
  assert.equal(summary.extraCount, 0);
  assert.match(summary.expectedReasons.join(" "), /Do not drop it manually/);
});

test("dummy indexes supporting an _id shard key are recognized", () => {
  const primaryIndex = { name: "_id_", key: { _id: 1 } };
  const destination = [primaryIndex, { ...dummyIndex, key: { _id: 1, c2c_key_reserved: 1 } }];
  const result = compare({ sharded: true, source: [primaryIndex], destination });
  assert.equal(result.status, "OK");
  assert.equal(result.data.summary.expectedTemporaryIndexesOnDestination, 1);
});

test("strict mode warns when a dummy index remains after commit", () => {
  const result = compare({ sharded: true, mode: "strict", source: [plainIndex], destination: [plainIndex, dummyIndex] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 1);
  assert.equal(result.data.summary.expectedTemporaryIndexesOnDestination, 0);
  assert.deepEqual(result.data.expectedDifferences, []);
  assert.equal(result.data.quickSummary[0].assessment, "WARN");
});

test("recognition of dummy indexes does not mask missing or unexpected application indexes", () => {
  let result = compare({ sharded: true, source: [plainIndex], destination: [dummyIndex] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalMissingIndexes, 1);
  assert.equal(result.data.summary.expectedTemporaryIndexesOnDestination, 1);
  result = compare({ sharded: true, source: [plainIndex], destination: [plainIndex, dummyIndex, visibleIndex] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 1);
  assert.equal(result.data.summary.expectedTemporaryIndexesOnDestination, 1);
  assert.equal(result.data.quickSummary[0].assessment, "WARN");
});

test("unrecognized dummy names, definitions, topologies, or namespaces remain warnings", () => {
  const cases = [
    { destination: [plainIndex, { ...dummyIndex, name: dummyIndex.name + "_custom" }] },
    { destination: [plainIndex, { ...dummyIndex, key: { email: -1, _id: 1, c2c_key_reserved: 1 } }] },
    { destination: [plainIndex, { ...dummyIndex, key: { email: 1, _id: 1 } }] },
    { destination: [plainIndex, { ...dummyIndex, unique: true }] },
    { destination: [plainIndex, { ...dummyIndex, sparse: true }] },
    { sharded: false },
    { source: [] },
    { source: [{ ...plainIndex, name: dummyIndex.name }], destination: [dummyIndex] }
  ];
  for (const options of cases) {
    const result = compare({ sharded: true, source: [plainIndex], destination: [plainIndex, dummyIndex], ...options });
    assert.equal(result.status, "WARN");
    assert.deepEqual(result.data.expectedDifferences, []);
  }
});

test("finalized indexes match in both modes", () => {
  for (const mode of ["strict", "mongosync-precommit"]) {
    const indexes = [uniqueIndex, ttlIndex, hiddenIndex];
    const result = compare({ mode, source: indexes, destination: indexes });
    assert.equal(result.status, "OK");
    assert.deepEqual(result.data.expectedDifferences, []);
  }
});

test("metadata exclusions apply on both sides in both modes and remain auditable", () => {
  const databases = {
    application: { records: [plainIndex] },
    __mdb_internal_mongosync: { globalState: [{ name: "_id_", key: { _id: 1 } }] },
    __mdb_internal_mongosync_verifier: { state: [plainIndex] },
    __mdb_internal_mongosync_verifier_source: { state: [plainIndex] }
  };
  for (const mode of ["strict", "mongosync-precommit"]) {
    for (const side of ["sourceDatabases", "destinationDatabases"]) {
      const result = compare({ mode, source: [plainIndex], destination: [plainIndex], [side]: databases });
      assert.equal(result.status, "OK");
      assert.equal(result.data.summary.namespacesChecked, 1);
      assert.equal(result.data.summary.totalSourceIndexes, 1);
      assert.equal(result.data.summary.totalDestinationIndexes, 1);
      assert.equal(result.data.excludedDatabases[side.replace("Databases", "")].length, 3);
    }
  }
});

test("similarly named application databases are not silently excluded", () => {
  const result = compare({ destinationDatabases: { application: { records: [] }, __mdb_internal_mongosync_app: { records: [plainIndex] } } });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 1);
});

const unexpectedCases = [
  ["missing index", [uniqueIndex], []],
  ["extra index", [], [plainIndex]],
  ["unexpected uniqueness", [plainIndex], [uniqueIndex]],
  ["unexpected hidden status", [visibleIndex], [hiddenIndex]],
  ["incorrect TTL", [ttlIndex], [{ ...ttlIndex, expireAfterSeconds: 100 }]],
  ["missing TTL option", [ttlIndex], [{ name: "ts_1", key: { ts: 1 } }]],
  ["TTL added to a non-TTL index", [plainIndex], [{ ...plainIndex, expireAfterSeconds: 2147483647 }]],
  ["different key direction", [uniqueIndex], [{ ...plainIndex, key: { email: -1 } }]],
  ["different compound key order", [{ name: "compound", key: { user: 1, ts: -1 } }], [{ name: "compound", key: { ts: -1, user: 1 } }]],
  ["sparse mismatch", [uniqueIndex], [{ ...plainIndex, sparse: true }]],
  ["partial filter mismatch", [uniqueIndex], [{ ...plainIndex, partialFilterExpression: { active: true } }]],
  ["collation mismatch", [uniqueIndex], [{ ...plainIndex, collation: { locale: "en" } }]],
  ["text weights mismatch", [{ name: "text", key: { _fts: "text", _ftsx: 1 }, weights: { title: 1 } }], [{ name: "text", key: { _fts: "text", _ftsx: 1 }, weights: { title: 2 } }]],
  ["wildcard projection mismatch", [{ name: "wildcard", key: { "$**": 1 }, wildcardProjection: { secret: 0 } }], [{ name: "wildcard", key: { "$**": 1 } }]]
];
for (const [name, source, destination] of unexpectedCases) {
  test(`pre-commit still warns about ${name}`, () => {
    const result = compare({ mode: "mongosync-precommit", source, destination });
    assert.equal(result.status, "WARN");
    assert.deepEqual(result.data.expectedDifferences, []);
  });
}

test("matching is one-to-one and prioritizes exact matches", () => {
  const source = [uniqueIndex, { ...plainIndex, name: "nonunique" }];
  let result = compare({ mode: "mongosync-precommit", source, destination: [plainIndex] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalMissingIndexes, 1);
  result = compare({ mode: "mongosync-precommit", source, destination: [plainIndex, { ...plainIndex, name: "other" }] });
  assert.equal(result.status, "OK");
  assert.equal(result.data.expectedDifferences.length, 1);
  result = compare({ source: [plainIndex], destination: [plainIndex, { ...plainIndex, name: "other" }] });
  assert.equal(result.status, "WARN");
  assert.equal(result.data.summary.totalExtraIndexesOnDestination, 1);
});

test("catalog errors remain warnings in pre-commit mode", () => {
  for (const failure of ["databaseError", "indexError"]) {
    const result = compare({ mode: "mongosync-precommit", source: [uniqueIndex], destination: [plainIndex], [failure]: "destination" });
    assert.equal(result.status, "WARN");
    assert.equal(result.data.errors.destination.length, 1);
  }
});

test("invalid comparison modes fail explicitly", () => {
  const result = compare({ mode: "ignore-everything" });
  assert.equal(result.status, "ERROR");
  assert.match(result.message, /Invalid index comparison mode/);
});