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