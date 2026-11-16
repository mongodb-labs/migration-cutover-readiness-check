// Destination-only shard balance check, with optional source side-by-side context.
// Verdict is based on DEST only. If SOURCE is a mongos and has the same namespace,
// we include its per-shard counts for context (does NOT affect status).
//
// Runner injects: DEST_URI (required), SOURCE_URI (optional), WARN_THRESHOLD (optional)
//
// Tuning knobs (same defaults you had):
if (typeof EXCLUDE_SYSTEM === "undefined") var EXCLUDE_SYSTEM = true; // hide config/admin/local.*
if (typeof VERBOSITY === "undefined") var VERBOSITY = "impacted";    // "summary" | "impacted" | "full"
if (typeof MAX_NS_SUMMARY === "undefined") var MAX_NS_SUMMARY = 12;
if (typeof MAX_SHARDS_PER_NS === "undefined") var MAX_SHARDS_PER_NS = 6;
if (typeof MIN_CHUNKS_FACTOR === "undefined") var MIN_CHUNKS_FACTOR = 1.0;
if (typeof WARN_THRESHOLD === "undefined") var WARN_THRESHOLD = 0.25;

(function () {
  "use strict";

  // ---------------- helpers ----------------

  function safeConnect(uri) { try { return new Mongo(uri); } catch (e) { return { __error: "Connection failed: " + e.message }; } }
  function isErr(x) { return !!(x && x.__error); }
  function stableStringify(obj) {
    if (obj === null || typeof obj !== "object") return JSON.stringify(obj);
    if (Array.isArray(obj)) return "[" + obj.map(stableStringify).join(",") + "]";
    const keys = Object.keys(obj).sort();
    return "{" + keys.map(k => JSON.stringify(k) + ":" + stableStringify(obj[k])).join(",") + "}";
  }
  function isSystemNs(ns) { return ns.startsWith("config.") || ns.startsWith("admin.") || ns.startsWith("local."); }
  function isMongos(conn) {
    try {
      const a = conn.getDB("admin");
      let hello = null;
      try { hello = a.runCommand({ hello: 1 }); } catch (e) {}
      if (!hello || hello.ok !== 1) { try { hello = a.runCommand({ isMaster: 1 }); } catch (e) {} }
      return !!(hello && (hello.msg === "isdbgrid" || hello.isdbgrid === true));
    } catch (_) { return false; }
  }

  function listShardIds(configDB) {
    try { return configDB.shards.find({}, { _id: 1 }).map(s => s._id).toArray(); }
    catch (e) { return { __error: e.message || String(e) }; }
  }

  function listShardedCollections(configDB) {
    try {
      const cur = configDB.collections.find({ dropped: { $ne: true }, key: { $exists: true } });
      const arr = [];
      cur.forEach(c => {
        const ns = c._id;
        if (EXCLUDE_SYSTEM && isSystemNs(ns)) return;
        arr.push({
          ns,
          key: c.key || {},
          uuidObj: c.uuid || null,
          uuidStr: c.uuid ? String(c.uuid) : null,
          unique: !!c.unique
        });
      });
      return arr;
    } catch (e) { return { __error: e.message || String(e) }; }
  }

  function countChunksByShard(configDB, meta, useUuid) {
    try {
      // 5.0+ keys config.chunks by `uuid`; pre-5.0 keys by `ns`.
      const match = (useUuid && meta.uuidObj) ? { uuid: meta.uuidObj } : { ns: meta.ns };
      const rows = configDB.chunks.aggregate([
        { $match: match },
        { $group: { _id: "$shard", chunks: { $sum: 1 }, jumbo: { $sum: { $cond: [{ $eq: ["$jumbo", true] }, 1, 0] } } } }
      ]).toArray();
      const per = {}; let total = 0, totalJumbo = 0;
      rows.forEach(r => { per[r._id] = { chunks: r.chunks, jumbo: r.jumbo || 0 }; total += r.chunks; totalJumbo += (r.jumbo || 0); });
      return { perShard: per, total, totalJumbo };
    } catch (e) { return { __error: e.message || String(e) }; }
  }

  function serverVersion(conn) {
    try {
      const bi = conn.getDB("admin").runCommand({ buildInfo: 1 });
      if (bi && bi.ok === 1 && Array.isArray(bi.versionArray) && Number.isInteger(bi.versionArray[0]) && bi.versionArray[0] > 0) {
        return { major: bi.versionArray[0], minor: bi.versionArray[1] || 0, full: bi.version || "unknown" };
      }
      return { __error: (bi && bi.errmsg) || "buildInfo did not return a valid server version" };
    } catch (e) { return { __error: e.message || String(e) }; }
  }

  // 6.0+ balances by per-shard data size, not chunk count. collStats run via
  // mongos returns a `shards` breakdown with bytes — authoritative for the verdict.
  function getDataSizeByShard(conn, ns) {
    try {
      const idx = ns.indexOf(".");
      if (idx < 0) return { __error: "invalid namespace" };
      const dbName = ns.substring(0, idx);
      const collName = ns.substring(idx + 1);
      const stats = conn.getDB(dbName).runCommand({ collStats: collName });
      if (!stats || stats.ok !== 1) return { __error: (stats && stats.errmsg) || "collStats failed" };
      if (!stats.shards || typeof stats.shards !== "object" || Array.isArray(stats.shards) || Object.keys(stats.shards).length === 0) {
        return { __error: "collStats did not return per-shard sizes" };
      }
      const per = {}; let total = 0;
      for (const shard of Object.keys(stats.shards)) {
        const shardStats = stats.shards[shard];
        if (!shardStats || typeof shardStats.size !== "number" || !Number.isFinite(shardStats.size) || shardStats.size < 0) {
          return { __error: "collStats did not return a valid size for shard " + shard };
        }
        per[shard] = { bytes: shardStats.size };
        total += shardStats.size;
      }
      return { perShard: per, total };
    } catch (e) { return { __error: e.message || String(e) }; }
  }

  function assessDataSizeBalance(shardIds, perShard, total, threshold) {
    const per = {};
    shardIds.forEach(id => { per[id] = { bytes: 0 }; });
    Object.keys(perShard).forEach(id => { per[id] = per[id] || { bytes: 0 }; per[id].bytes = perShard[id].bytes || 0; });
    const numShards = shardIds.length;
    if (total <= 0 || numShards === 0) {
      return { assessment: "EMPTY", numShards, ideal: 0, worstDeviation: 0, perShard: per };
    }
    const ideal = total / numShards;
    let worstDev = 0, worstShard = null;
    Object.keys(per).forEach(id => {
      const b = per[id].bytes; const dev = ideal > 0 ? Math.abs(b - ideal) / ideal : 0;
      per[id].deviationFraction = dev;
      if (dev > worstDev) { worstDev = dev; worstShard = id; }
    });
    return { assessment: worstDev > threshold ? "IMBALANCED" : "OK", numShards, ideal, worstDeviation: worstDev, worstShard, perShard: per };
  }

  function fmtBytes(n) {
    if (typeof n !== "number" || !isFinite(n)) return "0 B";
    const units = ["B","KB","MB","GB","TB","PB"];
    let i = 0, v = n;
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return (v >= 100 ? v.toFixed(0) : v.toFixed(1)) + " " + units[i];
  }

  function assessBalance(shardIds, perShard, total, threshold) {
    const per = {};
    shardIds.forEach(id => { per[id] = { chunks: 0, jumbo: 0 }; });
    Object.keys(perShard).forEach(id => { per[id] = per[id] || { chunks: 0, jumbo: 0 }; per[id].chunks = perShard[id].chunks || 0; per[id].jumbo = perShard[id].jumbo || 0; });

    const numShards = shardIds.length;
    const minChunksNeeded = Math.ceil(numShards * MIN_CHUNKS_FACTOR);
    if (total < minChunksNeeded) {
      return { assessment: "INSUFFICIENT_CHUNKS", numShards, ideal: (numShards ? total / numShards : 0), worstDeviation: 0, perShard: per,
               jumboTotal: Object.values(per).reduce((a, b) => a + (b.jumbo || 0), 0) };
    }

    const ideal = total / numShards;
    let worstDev = 0, worstShard = null;
    Object.keys(per).forEach(id => {
      const c = per[id].chunks; const dev = ideal > 0 ? Math.abs(c - ideal) / ideal : 0;
      per[id].deviationFraction = dev;
      if (dev > worstDev) { worstDev = dev; worstShard = id; }
    });
    const jumboTotal = Object.values(per).reduce((a, b) => a + (b.jumbo || 0), 0);
    const imbalanced = worstDev > WARN_THRESHOLD;
    return { assessment: imbalanced ? "IMBALANCED" : "OK", numShards, ideal, worstDeviation: worstDev, worstShard, perShard: per, jumboTotal };
  }

  function humanPct(frac) {
    if (typeof frac !== "number" || !isFinite(frac)) return "0%";
    return (frac * 100).toFixed(0) + "%";
  }
  function buildExplain(ns, ideal, worstDev, worstShard, perShard, threshold) {
    // Example: "even target ≈ 4 per shard; sh1_0 has 6 (+50%), sh1_1 has 2 (−50%) → IMBALANCED (threshold 25%)."
    const parts = [];
    parts.push(`even target ≈ ${Number.isFinite(ideal) ? (ideal % 1 === 0 ? ideal : ideal.toFixed(1)) : 0} chunks per shard`);
    const shardBits = Object.keys(perShard).sort().map(s => {
      const c = perShard[s].chunks || 0;
      const dev = perShard[s].deviationFraction || 0;
      const sign = (c >= ideal) ? "+" : "−";
      return `${s} has ${c} (${sign}${humanPct(dev)})`;
    });
    if (shardBits.length) parts.push(shardBits.join(", "));
    const verdict = (worstDev > threshold) ? "IMBALANCED" : "OK";
    parts.push(`→ ${verdict} (threshold ${humanPct(threshold)})`);
    return parts.join("; ");
  }

  function buildDataSizeExplain(ideal, perShard, threshold) {
    const parts = [];
    parts.push(`even target ≈ ${fmtBytes(ideal)} per shard`);
    const shardBits = Object.keys(perShard).sort().map(s => {
      const b = perShard[s].bytes || 0;
      const dev = perShard[s].deviationFraction || 0;
      const sign = (b >= ideal) ? "+" : "−";
      return `${s} has ${fmtBytes(b)} (${sign}${humanPct(dev)})`;
    });
    if (shardBits.length) parts.push(shardBits.join(", "));
    const worst = Object.values(perShard).reduce((m, p) => Math.max(m, p.deviationFraction || 0), 0);
    const verdict = (worst > threshold) ? "IMBALANCED" : "OK";
    parts.push(`→ ${verdict} (threshold ${humanPct(threshold)})`);
    return parts.join("; ");
  }

  // ---------------- connect & topology ----------------

  const dstConn = safeConnect(DEST_URI);
  if (isErr(dstConn)) { print(JSON.stringify({ task: "chunk_distribution_compare", status: "ERROR", message: dstConn.__error })); return; }
  const dstIsMongos = isMongos(dstConn);
  if (!dstIsMongos) {
    print(JSON.stringify({
      task: "chunk_distribution_compare",
      status: "SKIP",
      message: "Destination is not a sharded cluster (mongos); skipping chunk distribution check."
    }));
    return;
  }

  // Version-aware behavior:
  //   - 5.0+: config.chunks is keyed by `uuid` (the `ns` field is removed)
  //   - 6.0+: balancer balances by per-shard data size, not chunk count — so the
  //           authoritative verdict comes from collStats, with chunk count kept
  //           as supplementary context
  const dstVersion = serverVersion(dstConn);
  if (isErr(dstVersion)) { print(JSON.stringify({ task: "chunk_distribution_compare", status: "ERROR", message: "Destination version: " + dstVersion.__error })); return; }
  const dstUseUuidChunks = dstVersion.major >= 5;
  const dstUseDataSize = dstVersion.major >= 6;

  // Optional source context (for side-by-side only)
  let srcConn = null, srcIsMongos = false, srcVersion = null, srcUseUuidChunks = false, srcUseDataSize = false;
  if (typeof SOURCE_URI === "string" && SOURCE_URI) {
    const c = safeConnect(SOURCE_URI);
    if (!isErr(c)) {
      srcConn = c;
      srcIsMongos = isMongos(srcConn);
      const version = serverVersion(srcConn);
      if (!isErr(version)) {
        srcVersion = version;
        srcUseUuidChunks = srcVersion.major >= 5;
        srcUseDataSize = srcVersion.major >= 6;
      } else {
        srcIsMongos = false;
      }
    }
  }

  const cfgDst = dstConn.getDB("config");
  const shardIdsDst = listShardIds(cfgDst);
  if (isErr(shardIdsDst)) { print(JSON.stringify({ task: "chunk_distribution_compare", status: "ERROR", message: "Destination shards: " + shardIdsDst.__error })); return; }
  if (shardIdsDst.length === 0) { print(JSON.stringify({ task: "chunk_distribution_compare", status: "ERROR", message: "Destination shards: no shards returned; balance could not be assessed." })); return; }

  const colsDst = listShardedCollections(cfgDst);
  if (isErr(colsDst)) { print(JSON.stringify({ task: "chunk_distribution_compare", status: "ERROR", message: "Destination collections: " + colsDst.__error })); return; }

  // If we can, prepare a map of source collections (same namespace) for quick lookup.
  let cfgSrc = null, srcMetaByNs = {};
  if (srcIsMongos) {
    cfgSrc = srcConn.getDB("config");
    const colsSrc = listShardedCollections(cfgSrc);
    if (!isErr(colsSrc)) {
      colsSrc.forEach(m => { srcMetaByNs[m.ns] = m; });
    }
  }

  // ---------------- main loop ----------------

  const perNamespaceAll = {};
  const errors = [];
  let impacted = 0, insufficient = 0;

  function recordFailure(ns, command, message) {
    errors.push({ ns, command, message });
    perNamespaceAll[ns] = { assessment: "ERROR", __error: message };
  }

  colsDst.sort((a,b) => a.ns.localeCompare(b.ns)).forEach(meta => {
    // Destination chunk counts (informational on 6.0+; the primary verdict on <6.0)
    const cs = countChunksByShard(cfgDst, meta, dstUseUuidChunks);
    if (isErr(cs)) { recordFailure(meta.ns, "config.chunks", cs.__error); return; }
    const chunkRes = assessBalance(shardIdsDst, cs.perShard || {}, cs.total || 0, WARN_THRESHOLD);

    // Destination data-size distribution (primary verdict on 6.0+, where the balancer
    // moves data to equalize bytes per shard rather than chunk counts).
    let dataRes = null, dsTotal = 0;
    if (dstUseDataSize) {
      const ds = getDataSizeByShard(dstConn, meta.ns);
      if (isErr(ds)) { recordFailure(meta.ns, "collStats", ds.__error); return; }
      dsTotal = ds.total;
      dataRes = assessDataSizeBalance(shardIdsDst, ds.perShard || {}, ds.total || 0, WARN_THRESHOLD);
    }

    // Optional source side-by-side (does not affect status)
    let sourcePerShard = null, sourceTotals = null, sourceDataSize = null;
    if (cfgSrc && srcMetaByNs[meta.ns]) {
      const srcCounts = countChunksByShard(cfgSrc, srcMetaByNs[meta.ns], srcUseUuidChunks);
      if (!isErr(srcCounts)) {
        sourcePerShard = {};
        Object.keys(srcCounts.perShard || {}).sort().forEach(sh => {
          sourcePerShard[sh] = { chunks: srcCounts.perShard[sh].chunks || 0 };
        });
        sourceTotals = { totalChunks: srcCounts.total || 0, numShards: (listShardIds(cfgSrc) || []).length };
      }
      if (srcUseDataSize) {
        const srcDs = getDataSizeByShard(srcConn, meta.ns);
        if (!isErr(srcDs)) {
          sourceDataSize = { perShard: srcDs.perShard, totalBytes: srcDs.total };
        }
      }
    }

    const chunkExplain = buildExplain(meta.ns, chunkRes.ideal, chunkRes.worstDeviation, chunkRes.worstShard, chunkRes.perShard, WARN_THRESHOLD);
    const dataExplain = dataRes ? buildDataSizeExplain(dataRes.ideal, dataRes.perShard, WARN_THRESHOLD) : null;

    // 6.0+: data-size verdict is authoritative. Older servers use chunk counts.
    const usingDataSize = !!dataRes;
    const primary = usingDataSize ? dataRes : chunkRes;
    const primaryExplain = primary.assessment === "INSUFFICIENT_CHUNKS"
      ? `Too few chunks (${cs.total}) to assess balance across ${shardIdsDst.length} shards.`
      : usingDataSize ? dataExplain : chunkExplain;

    const rec = {
      assessment: primary.assessment,
      balanceBy: usingDataSize ? "dataSize" : "chunkCount",
      existsOnDestination: true,
      hasJumbo: (chunkRes.jumboTotal || 0) > 0,
      idealChunksPerShard: chunkRes.ideal,
      perShard: Object.keys(chunkRes.perShard).sort().reduce((o, k) => { o[k] = chunkRes.perShard[k]; return o; }, {}),
      shardKey: meta.key,
      shardKeySig: stableStringify(meta.key),
      totals: { numShards: chunkRes.numShards, totalChunks: cs.total, totalJumbo: cs.totalJumbo },
      uuid: meta.uuidStr,
      worstDeviationFraction: primary.worstDeviation,
      worstShard: primary.worstShard || null,
      explain: primaryExplain
    };

    if (usingDataSize) {
      rec.dataSize = {
        perShard: Object.keys(dataRes.perShard).sort().reduce((o, k) => { o[k] = dataRes.perShard[k]; return o; }, {}),
        totalBytes: dsTotal,
        idealBytesPerShard: dataRes.ideal,
        worstDeviationFraction: dataRes.worstDeviation,
        worstShard: dataRes.worstShard || null,
        explain: dataExplain
      };
      // Keep the chunk-count view as a secondary read-out for context.
      rec.chunkDistribution = {
        assessment: chunkRes.assessment,
        worstDeviationFraction: chunkRes.worstDeviation,
        worstShard: chunkRes.worstShard || null,
        explain: chunkExplain
      };
    }

    if (sourcePerShard) {
      rec.sourcePerShard = sourcePerShard;
      if (sourceTotals) rec.sourceTotals = sourceTotals;
    }
    if (sourceDataSize) rec.sourceDataSize = sourceDataSize;

    if (rec.assessment === "IMBALANCED" || rec.hasJumbo) impacted++;
    if (rec.assessment === "INSUFFICIENT_CHUNKS") insufficient++;

    perNamespaceAll[meta.ns] = rec;
  });

  // quick summary: only impacted namespaces
  const impactedEntries = Object.entries(perNamespaceAll)
    .filter(([, rec]) => rec.assessment === "IMBALANCED" || rec.hasJumbo)
    .map(([ns, rec]) => {
      const sev = (rec.hasJumbo ? 2 : 0) + rec.worstDeviationFraction;
      return [ns, rec, sev];
    })
    .sort((a,b) => b[2] - a[2])
    .slice(0, MAX_NS_SUMMARY)
    .map(([ns, rec]) => ({
      ns,
      totals: rec.totals,
      ideal: rec.idealChunksPerShard,
      worstDeviationFraction: rec.worstDeviationFraction,
      worstShard: rec.worstShard,
      hasJumbo: rec.hasJumbo
    }));

  // choose verbosity
  let perNamespaceOut = {};
  if (VERBOSITY === "full") {
    perNamespaceOut = perNamespaceAll;
  } else if (VERBOSITY === "impacted") {
    for (const [ns, rec] of Object.entries(perNamespaceAll)) {
      if (isErr(rec) || rec.assessment === "INSUFFICIENT_CHUNKS" || rec.assessment === "IMBALANCED" || rec.hasJumbo) perNamespaceOut[ns] = rec;
    }
  } else {
    perNamespaceOut = {};
  }

  // status + message
  let status, message;
  if (errors.length > 0) {
    status = "ERROR";
    message = `Failed to assess balance for ${errors.length} of ${colsDst.length} namespace(s). See data.errors for query failures.`;
  } else if (colsDst.length === 0) {
    status = "OK";
    message = "No sharded collections found on destination (system namespaces excluded). Nothing to assess.";
  } else if (impacted > 0 || insufficient > 0) {
    status = "WARN";
    message = impacted > 0 ? `Imbalance detected on ${impacted} namespace(s) (threshold ${(WARN_THRESHOLD*100).toFixed(0)}%).` : "";
    if (insufficient > 0) message += `${message ? " " : ""}Too few chunks to assess ${insufficient} namespace(s).`;
  } else {
    status = "OK";
    message = "All evaluated sharded collections are evenly balanced (within threshold).";
  }

  const out = {
    task: "chunk_distribution_compare",
    status,
    message,
    data: {
      versions: {
        destination: dstVersion.full,
        destinationBalancesBy: dstUseDataSize ? "dataSize" : "chunkCount",
        source: srcVersion ? srcVersion.full : null,
        sourceBalancesBy: srcVersion ? (srcUseDataSize ? "dataSize" : "chunkCount") : null
      },
      balanceNarrative: dstUseDataSize
        ? "On MongoDB 6.0+ the balancer equalizes data size per shard, not chunk count. For each collection we read collStats (per-shard bytes), compute an even target (total bytes ÷ shards), and warn if any shard exceeds the threshold deviation from that target. Chunk counts are kept as a secondary read-out and can legitimately be uneven while bytes are balanced. If available, the source's chunk and data-size spread are included for side-by-side context."
        : "On MongoDB pre-6.0 the balancer equalizes chunk count per shard. For each collection we read config.chunks, compute an even target (total chunks ÷ shards), and warn if any shard's count is too far above or below the target. If available, the source's spread is included for side-by-side context.",
      summary: {
        namespacesChecked: colsDst.length,
        namespacesAssessed: colsDst.length - errors.length - insufficient,
        failedNamespaces: errors.length,
        impactedNamespaces: impacted,
        insufficientForAssessment: insufficient,
        totalShards: shardIdsDst.length,
        thresholdFraction: WARN_THRESHOLD,
        minChunksFactor: MIN_CHUNKS_FACTOR,
        verbosity: VERBOSITY,
        maxNsInSummary: MAX_NS_SUMMARY,
        maxShardsPerNsInSummary: MAX_SHARDS_PER_NS,
        balanceMetric: dstUseDataSize ? "dataSize" : "chunkCount"
      },
      errors,
      quickSummary: impactedEntries,
      perNamespace: perNamespaceOut
    }
  };

  print(JSON.stringify(out));
})();
