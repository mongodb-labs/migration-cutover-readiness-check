const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const source = fs.readFileSync(path.join(__dirname, "..", "tasks", "check_cluster_stability.js"), "utf8");
new vm.Script(source);
const summaryStart = source.indexOf("  function memberWarningSummary(");
const summaryEnd = source.indexOf("  emit(status, message, {", summaryStart);
assert(summaryStart >= 0 && summaryEnd > summaryStart, "stability summary section must be available");
const summaryScript = new vm.Script(source.slice(summaryStart, summaryEnd) + "\n({ status, message })");

const directURIStart = source.indexOf("  function makeDirectURI(");
const directURIEnd = source.indexOf("  function unavailableMember(", directURIStart);
assert(directURIStart >= 0 && directURIEnd > directURIStart, "direct URI builder must be available");
const directURIScript = new vm.Script(source.slice(directURIStart, directURIEnd) + "\nmakeDirectURI;");

function makeDirectURI(uri, memberName, replicaSetName, isShardConnection = false, overrides = {}) {
  return directURIScript.runInNewContext({
    URL,
    destinationMajorVersion: 8,
    destinationAuthSource: null,
    modifyShardPort: true,
    shardDirectPort: null,
    ...overrides
  })(uri, memberName, replicaSetName, isShardConnection);
}

test("direct connections accept a multi-host MongoDB seed list", () => {
  const uri = "mongodb://user%40domain:p%40ss%3Aword@first.example:27017,second.example:27018/application?authSource=admin&tls=false&replicaSet=original&readPreference=secondaryPreferred";
  const direct = new URL(makeDirectURI(uri, "member.example:27019", "discovered"));
  assert.equal(direct.protocol, "mongodb:");
  assert.equal(direct.host, "member.example:27019");
  assert.equal(direct.username, "user%40domain");
  assert.equal(direct.password, "p%40ss%3Aword");
  assert.equal(direct.pathname, "/application");
  assert.equal(direct.searchParams.get("authSource"), "admin");
  assert.equal(direct.searchParams.get("tls"), "false");
  assert.equal(direct.searchParams.get("readPreference"), "secondaryPreferred");
  assert.equal(direct.searchParams.get("replicaSet"), "discovered");
  assert.equal(direct.searchParams.get("directConnection"), "true");
});

for (const uri of [
  "mongodb://first.example,second.example/application",
  "mongodb://first.example:27017,second.example:27018?retryWrites=false",
  "mongodb://user:pass@[2001:db8::1]:27017,[2001:db8::2]:27018/application?tls=true",
  "mongodb://[2001:db8::1],second.example:27018/application"
]) {
  test(`direct connections preserve IPv6 member addresses from ${uri}`, () => {
    const direct = new URL(makeDirectURI(uri, "[2001:db8::3]:27019", "replica"));
    assert.equal(direct.host, "[2001:db8::3]:27019");
    assert.equal(direct.searchParams.get("directConnection"), "true");
    assert.equal(direct.searchParams.get("replicaSet"), "replica");
  });
}

test("SRV direct connections preserve TLS and resolved authentication defaults", () => {
  const uri = "mongodb+srv://user:p%40ss@cluster.example/application?SRVServiceName=custom&srvMaxHosts=2&replicaSet=seed&DIRECTCONNECTION=false&loadBalanced=true&appName=migration-cutover-readiness-check";
  const direct = new URL(makeDirectURI(uri, "member.example", "discovered", true, { destinationAuthSource: "admin" }));
  assert.equal(direct.protocol, "mongodb:");
  assert.equal(direct.host, "member.example:27017");
  assert.equal(direct.pathname, "/application");
  assert.equal(direct.password, "p%40ss");
  assert.equal(direct.searchParams.get("tls"), "true");
  assert.equal(direct.searchParams.get("authSource"), "admin");
  assert.equal(direct.searchParams.get("appName"), "migration-cutover-readiness-check");
  assert.equal(direct.searchParams.get("replicaSet"), "discovered");
  assert.equal(direct.searchParams.get("directConnection"), "true");
  for (const key of ["SRVServiceName", "srvMaxHosts", "DIRECTCONNECTION", "loadBalanced"]) {
    assert.equal(direct.searchParams.has(key), false);
  }
});

for (const option of ["tls", "TLS", "ssl", "SSL"]) {
  test(`direct connections preserve explicit ${option}=false and external authentication`, () => {
    const uri = `mongodb+srv://cluster.example/?${option}=false&AuthSource=%24external&authMechanism=MONGODB-AWS&authMechanismProperties=AWS_SESSION_TOKEN%3Aexample%2Btoken&tlsCAFile=%2Ftmp%2Fca.pem`;
    const direct = new URL(makeDirectURI(uri, "member.example", "replica", true, { destinationAuthSource: "admin" }));
    assert.equal(direct.searchParams.get(option), "false");
    assert.equal(direct.searchParams.get("AuthSource"), "$external");
    assert.equal(direct.searchParams.get("authMechanism"), "MONGODB-AWS");
    assert.equal(direct.searchParams.get("authMechanismProperties"), "AWS_SESSION_TOKEN:example+token");
    assert.equal(direct.searchParams.get("tlsCAFile"), "/tmp/ca.pem");
    assert.equal(Array.from(direct.searchParams.keys()).filter(key => /^(tls|ssl)$/i.test(key)).length, 1);
    assert.equal(Array.from(direct.searchParams.keys()).filter(key => /^authsource$/i.test(key)).length, 1);
  });
}

test("standard shard connections do not force TLS or change the default authentication database", () => {
  const direct = new URL(makeDirectURI("mongodb://user:pass@first.example,second.example/application", "member.example", "replica", true));
  assert.equal(direct.pathname, "/application");
  assert.equal(direct.searchParams.has("tls"), false);
  assert.equal(direct.searchParams.has("authSource"), false);
  assert.equal(direct.searchParams.get("connectTimeoutMS"), "5000");
  assert.equal(direct.searchParams.get("serverSelectionTimeoutMS"), "5000");
});

for (const [label, overrides, shard, expectedPort] of [
  ["MongoDB 8", {}, false, "27117"],
  ["MongoDB 9", { destinationMajorVersion: 9 }, false, "27017"],
  ["rewrite disabled", { destinationMajorVersion: 9, modifyShardPort: false }, false, "27117"],
  ["explicit shard port", { destinationMajorVersion: 9, shardDirectPort: 27217 }, true, "27217"]
]) {
  test(`direct connections retain port and timeout rules: ${label}`, () => {
    const uri = "mongodb://first.example:27017,second.example:27018/?tls=true&connectTimeoutMS=1234&serverSelectionTimeoutMS=2345";
    const direct = new URL(makeDirectURI(uri, "member.example:27117", "replica", shard, overrides));
    assert.equal(direct.port, expectedPort);
    assert.equal(direct.searchParams.get("connectTimeoutMS"), "1234");
    assert.equal(direct.searchParams.get("serverSelectionTimeoutMS"), "2345");
  });
}

function inspectConnections(uri, { sharded = false, authentication = { ok: 1, authInfo: { authenticatedUsers: [{ user: "user", db: "admin" }] } } } = {}) {
  const connections = [];
  const commands = [];
  const results = [];
  vm.runInNewContext(source, {
    DEST_URI: uri,
    URL,
    sleep() {},
    print(value) { results.push(JSON.parse(value)); },
    Mongo: function (connectionURI) {
      connections.push(connectionURI);
      const seed = connectionURI === uri;
      return {
        close() {},
        getDB() {
          return {
            runCommand(command) {
              commands.push(Object.keys(command)[0]);
              if (command.hello) return seed && sharded ? { ok: 1, msg: "isdbgrid" } : { ok: 1, setName: "replica", isWritablePrimary: true, me: "member.example:27017" };
              if (command.buildInfo) return { ok: 1, versionArray: [8, 0, 0] };
              if (command.connectionStatus) return authentication;
              if (command.replSetGetStatus) return { ok: 1, members: [{ name: "member.example:27017", state: 1, stateStr: "PRIMARY" }] };
              if (command.listShards) return { ok: 1, shards: [{ _id: "shard0", host: "replica/member.example:27017,secondary.example:27018" }] };
              throw new Error("Diagnostic permission denied by test fixture");
            }
          };
        }
      };
    }
  });
  assert.equal(results.length, 1);
  return { connections, commands, result: results[0] };
}

for (const sharded of [false, true]) {
  test(`stability uses the seed connection's resolved SRV authSource: sharded=${sharded}`, () => {
    const uri = "mongodb+srv://user:pass@cluster.example/application";
    const { connections, commands, result } = inspectConnections(uri, { sharded });
    assert.equal(connections[0], uri);
    assert.equal(connections.length, 2);
    assert.equal(commands.filter(command => command === "connectionStatus").length, 1);
    assert.equal(new URL(connections[1]).searchParams.get("authSource"), "admin");
    assert.equal(result.status, "WARN");
    assert.equal(result.data.members[0].status, "UNAVAILABLE");
  });

  test(`stability preserves multi-host seed URIs through direct discovery: sharded=${sharded}`, () => {
    const uri = "mongodb://user:pass@first.example:27017,second.example:27018/application?tls=false";
    const { connections, commands, result } = inspectConnections(uri, { sharded });
    assert.equal(connections[0], uri);
    assert.equal(connections.length, 2);
    assert.equal(commands.includes("connectionStatus"), false);
    assert.equal(new URL(connections[1]).searchParams.get("tls"), "false");
    assert.equal(new URL(connections[1]).searchParams.has("authSource"), false);
    assert.equal(result.status, "WARN");
    assert.equal(result.data.members[0].status, "UNAVAILABLE");
  });
}

test("explicit SRV authentication bypasses connectionStatus", () => {
  const { connections, commands } = inspectConnections("mongodb+srv://user:pass@cluster.example/application?AuthSource=custom");
  assert.equal(commands.includes("connectionStatus"), false);
  assert.equal(new URL(connections[1]).searchParams.get("AuthSource"), "custom");
});

for (const authentication of [
  { ok: 0 },
  { ok: 1 },
  { ok: 1, authInfo: { authenticatedUsers: [{ user: "user" }] } },
  { ok: 1, authInfo: { authenticatedUsers: [{ db: "first" }, { db: "second" }] } }
]) {
  test(`unavailable or ambiguous SRV authentication fails closed: ${JSON.stringify(authentication)}`, () => {
    const { connections, result } = inspectConnections("mongodb+srv://user:pass@cluster.example/application", { authentication });
    assert.equal(connections.length, 1);
    assert.equal(result.status, "ERROR");
    assert.match(result.message, /authentication database/);
  });
}

test("unauthenticated SRV connections retain native database defaults", () => {
  const { connections } = inspectConnections("mongodb+srv://cluster.example/application", { authentication: { ok: 1, authInfo: { authenticatedUsers: [] } } });
  assert.equal(new URL(connections[1]).searchParams.has("authSource"), false);
});

const comparisonTasks = new Set(["chunk_distribution.js", "index_count.js", "storage_size.js"]);
const taskDirectory = path.join(__dirname, "..", "tasks");
const connectionFormats = [
  ["single host", "mongodb://user:p%40ss@source.example/application?authSource=admin&tls=false", "mongodb://user:p%40ss@destination.example/application?authSource=admin&tls=false"],
  ["multi-host", "mongodb://user:p%40ss@source-a.example:27017,source-b.example:27018/application?authSource=admin&tls=true", "mongodb://user:p%40ss@dest-a.example:27017,dest-b.example:27018/application?authSource=admin&tls=true"],
  ["IPv6 seed list", "mongodb://user:p%40ss@[2001:db8::1]:27017,[2001:db8::2]:27018/application?tls=false", "mongodb://user:p%40ss@[2001:db8::3]:27017,[2001:db8::4]:27018/application?tls=false"],
  ["SRV", "mongodb+srv://user:p%40ss@source.example/application?authSource=admin&retryWrites=false", "mongodb+srv://user:p%40ss@destination.example/application?authSource=admin&retryWrites=false"]
];

for (const filename of fs.readdirSync(taskDirectory).filter(name => name.endsWith(".js"))) {
  for (const [label, sourceURI, destinationURI] of connectionFormats) {
    test(`${filename} passes ${label} URIs unchanged to Mongo`, () => {
      const connections = [];
      const stop = new Error("URI handoff fixture stops before collecting data");
      const database = {
        runCommand(command) {
          if (command.hello || command.isMaster) return { ok: 1, msg: "isdbgrid" };
          if (command.buildInfo) return { ok: 1, versionArray: [8, 0, 0], version: "8.0.0" };
          throw stop;
        },
        getCollection() { throw stop; },
        stats() { throw stop; },
        settings: { findOne() { throw stop; } },
        shards: { find() { throw stop; } }
      };
      vm.runInNewContext(fs.readFileSync(path.join(taskDirectory, filename), "utf8"), {
        SOURCE_URI: sourceURI,
        DEST_URI: destinationURI,
        URL,
        print() {},
        Mongo: function (uri) {
          connections.push(uri);
          return { getDB() { return database; }, close() {} };
        }
      });
      const expected = comparisonTasks.has(filename) ? [sourceURI, destinationURI] : [destinationURI];
      assert.deepEqual([...new Set(connections)].sort(), expected.sort());
    });
  }
}

function summarize(members, overrides = {}) {
  return summaryScript.runInNewContext({
    nodeResults: members,
    members,
    isSharded: false,
    lowMemoryCount: 0,
    highCPUUserCount: 0,
    highCPUIOWaitCount: 0,
    highDiskQueueCount: 0,
    highWTCacheFillCount: 0,
    highWTCacheDirtyLeafFillCount: 0,
    unavailableCount: 0,
    unavailableMetricGroups: 0,
    ...overrides
  });
}

function member(overrides = {}) {
  return {
    host: "secondary-a.example:27017",
    state: "SECONDARY",
    status: "OK",
    warnings: [],
    diskAverageQueueLengths: [],
    ...overrides
  };
}

const percentCases = [
  ["iowait", "highCPUIOWaitCount", "high system CPU iowait", "systemCPUIOWaitPercent", 14.93],
  ["memory", "lowMemoryCount", "low system memory available", "systemMemoryAvailablePercent", 7.25],
  ["CPU user", "highCPUUserCount", "high system CPU user", "systemCPUUserPercent", 88.5],
  ["WiredTiger cache", "highWTCacheFillCount", "high WiredTiger cache fill ratio", "ssWTCacheFillRatioPercent", 90.75],
  ["WiredTiger dirty cache", "highWTCacheDirtyLeafFillCount", "high WiredTiger dirty leaf cache fill ratio", "ssWTCacheDirtyLeafFillRatioPercent", 7.5]
];

for (const [label, counter, warning, metric, value] of percentCases) {
  test(`${label} warning includes the affected host, role, and measured percentage`, () => {
    const affected = member({ status: "WARN", warnings: [warning], [metric]: value });
    const healthy = member({ host: "primary.example:27017", state: "PRIMARY" });
    const members = [affected, healthy];
    const original = JSON.stringify(members);
    const result = summarize(members, { [counter]: 1 });
    assert.equal(result.status, "WARN");
    assert.match(result.message, /on 1 data-bearing member\(s\)/);
    assert(result.message.includes(`${affected.host} (SECONDARY): ${warning} (${value}%)`));
    assert(!result.message.includes(healthy.host));
    assert.equal(JSON.stringify(members), original);
  });
}

test("all affected members are listed without losing their roles", () => {
  const members = [
    member({ status: "WARN", warnings: ["high system CPU iowait"], systemCPUIOWaitPercent: 14.93 }),
    member({ host: "primary.example:27017", state: "PRIMARY", status: "WARN", warnings: ["high system CPU iowait"], systemCPUIOWaitPercent: 6.2 })
  ];
  const result = summarize(members, { highCPUIOWaitCount: 2 });
  assert.match(result.message, /on 2 data-bearing member\(s\)/);
  assert(result.message.includes("secondary-a.example:27017 (SECONDARY)"));
  assert(result.message.includes("primary.example:27017 (PRIMARY)"));
  assert(result.message.includes("14.93%"));
  assert(result.message.includes("6.2%"));
});

test("disk warnings include the host, device, and queue length", () => {
  const affected = member({
    status: "WARN",
    warnings: ["high average disk queue length on nvme0n1"],
    diskAverageQueueLengths: [
      { device: "nvme0n1", averageQueueLength: 23.7 },
      { device: "nvme1n1", averageQueueLength: 0.25 }
    ]
  });
  const result = summarize([affected], { highDiskQueueCount: 1 });
  assert(result.message.includes("secondary-a.example:27017 (SECONDARY): high average disk queue length on nvme0n1 (23.7)"));
  assert(!result.message.includes("nvme1n1"));
});

test("unavailable shard members include topology context and a single-line reason", () => {
  const affected = member({
    host: "shard-primary.example:27017",
    state: "PRIMARY",
    status: "UNAVAILABLE",
    shard: "shard02",
    replicaSet: "rs02",
    error: "Direct member inspection failed:\n  permission denied"
  });
  const result = summarize([affected], { isSharded: true, unavailableCount: 1 });
  assert.match(result.message, /Shard primary analysis was incomplete/);
  assert(result.message.includes("shard-primary.example:27017 (PRIMARY, shard=shard02, replicaSet=rs02)"));
  assert(result.message.includes("Direct member inspection failed: permission denied"));
  assert(!result.message.includes("\n"));
});

test("missing optional metrics identify the node and unavailable metric", () => {
  const affected = member({ status: "WARN", warnings: ["system CPU counters unavailable"], systemCPUIOWaitPercent: null });
  const result = summarize([affected], { unavailableMetricGroups: 1 });
  assert(result.message.includes("secondary-a.example:27017 (SECONDARY): system CPU counters unavailable"));
  assert(!result.message.includes("null%"));
  assert(!result.message.includes("undefined%"));
});

test("rounded values do not cause an already-detected warning to lose its host", () => {
  const affected = member({ status: "WARN", warnings: ["high system CPU iowait"], systemCPUIOWaitPercent: 5 });
  const result = summarize([affected], { highCPUIOWaitCount: 1 });
  assert(result.message.includes("secondary-a.example:27017 (SECONDARY): high system CPU iowait (5%)"));
});

test("healthy cluster summary remains unchanged", () => {
  const result = summarize([member()]);
  assert.equal(result.status, "OK");
  assert.equal(result.message, "All memory, CPU, disk queue, and WiredTiger cache thresholds are within limits on all 1 data-bearing member(s).");
});