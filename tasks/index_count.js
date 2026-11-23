// Compare destination against source index catalogs.
// Injected by Go runner: SOURCE_URI, DEST_URI, INDEX_COMPARISON_MODE
// Optional (set at top if you want different behavior):
//   var VERBOSITY = "impacted"; // "summary" | "impacted" | "full"
//   var MAX_NS_SUMMARY = 10;
//   var MAX_INDEXES_PER_NS = 3;
//   var INCLUDE_NAMES = false;

(function () {
  "use strict";

  const comparisonMode = typeof INDEX_COMPARISON_MODE === "undefined" ? "mongosync-precommit" : INDEX_COMPARISON_MODE;
  if (comparisonMode !== "strict" && comparisonMode !== "mongosync-precommit") {
    print(JSON.stringify({ task: "index_count_compare", status: "ERROR", message: "Invalid index comparison mode: " + comparisonMode }));
    return;
  }

  // Defaults if not provided
  if (typeof VERBOSITY === "undefined") var VERBOSITY = "summary"; // leave as "summary" if you want lean JSON
  if (typeof MAX_NS_SUMMARY === "undefined") var MAX_NS_SUMMARY = 1000; // big enough to cover ALL impacted namespaces
  if (typeof MAX_INDEXES_PER_NS === "undefined") var MAX_INDEXES_PER_NS = 5;  // how many missing names to show per namespace (CSV sample)
  if (typeof INCLUDE_NAMES === "undefined") var INCLUDE_NAMES = false;  // names arrays in perNamespace (not used by CSV)

  function stableStringify(obj) {
    if (obj === null || typeof obj !== "object") return JSON.stringify(obj);
    if (Array.isArray(obj)) return "[" + obj.map(stableStringify).join(",") + "]";
    const keys = Object.keys(obj).sort();
    const kv = keys.map(k => JSON.stringify(k) + ":" + stableStringify(obj[k]));
    return "{" + kv.join(",") + "}";
  }

  function safeConnect(uri) {
    try { return new Mongo(uri); }
    catch (e) { return { __error: "Connection failed: " + e.message }; }
  }

  function topologyInfo(conn) {
    if (conn && conn.__error) return { type: "unknown", error: conn.__error };
    try {
      const admin = conn.getDB("admin");
      let h = null;
      try { h = admin.runCommand({ hello: 1 }); } catch (_) {}
      if (!h || h.ok !== 1) {
        try { h = admin.runCommand({ isMaster: 1 }); } catch (_) {}
      }
      if (!h || h.ok !== 1) return { type: "unknown", error: "hello failed" };
      if (h.msg === "isdbgrid" || h.isdbgrid === true) return { type: "mongos" };
      if (h.setName) return { type: "replica_set", setName: h.setName };
      return { type: "standalone" };
    } catch (e) {
      return { type: "unknown", error: e.message || String(e) };
    }
  }

  function listDbNames(conn) {
    const admin = conn.getDB("admin");
    const res = admin.runCommand({ listDatabases: 1, nameOnly: true });
    if (!res || res.ok !== 1) {
      throw new Error("listDatabases failed: " + (res && res.errmsg ? res.errmsg : "unknown error"));
    }
    return (res.databases || [])
      .map(d => d.name)
      .filter(n => n !== "admin" && n !== "config" && n !== "local");
  }

  function listUserCollections(db) {
    const infos = db.getCollectionInfos({});
    return infos.map(i => i.name).filter(n => !n.startsWith("system."));
  }

  function indexSignature(idx) {
    const keyPairs = [];
    for (const k of Object.keys(idx.key)) keyPairs.push([k, idx.key[k]]);
    const opts = {};
    const optNames = [
      "unique", "sparse", "hidden", "expireAfterSeconds",
      "partialFilterExpression", "collation",
      "wildcardProjection", "weights",
      "default_language", "language_override",
      "textIndexVersion"
    ];
    for (const n of optNames) if (Object.prototype.hasOwnProperty.call(idx, n)) opts[n] = idx[n];
    return stableStringify({ key: keyPairs, opts });
  }

  function mongosyncDifferences(sourceIndex, destinationIndex) {
    const normalized = { ...destinationIndex };
    const differences = [];
    for (const option of ["unique", "hidden"]) {
      if (sourceIndex[option] === true && (destinationIndex[option] === undefined || destinationIndex[option] === false)) {
        normalized[option] = true;
        differences.push({ option, source: true, destination: false });
      }
    }
    if (typeof sourceIndex.expireAfterSeconds === "number" && Number.isFinite(sourceIndex.expireAfterSeconds) &&
        sourceIndex.expireAfterSeconds >= 0 && sourceIndex.expireAfterSeconds !== 2147483647 &&
        destinationIndex.expireAfterSeconds === 2147483647) {
      normalized.expireAfterSeconds = sourceIndex.expireAfterSeconds;
      differences.push({ option: "expireAfterSeconds", source: sourceIndex.expireAfterSeconds, destination: 2147483647 });
    }
    return differences.length > 0 && indexSignature(sourceIndex) === indexSignature(normalized) ? differences : null;
  }

  function isMongosyncTemporaryIndex(index, sourceIndexes) {
    if (index.name !== "_mongosync_dummy_shard_key_index" ||
        sourceIndexes.some(sourceIndex => sourceIndex.name === index.name)) return false;
    return sourceIndexes.some(sourceIndex => indexSignature(index) === indexSignature({
      key: { ...sourceIndex.key, _id: 1, c2c_key_reserved: 1 }
    }));
  }

  function compareIndexes(sourceIndexes, destinationIndexes, destinationIsSharded) {
    const expected = [];
    const remaining = destinationIndexes.filter(index => {
      if (comparisonMode !== "mongosync-precommit" || !destinationIsSharded ||
          !isMongosyncTemporaryIndex(index, sourceIndexes)) return true;
      expected.push({
        kind: "temporaryIndex",
        sourceIndex: null,
        destinationIndex: index.name,
        differences: [{ option: "presence", source: false, destination: true }],
        reason: "Expected temporary mongosync shard-key index; mongosync drops it during commit. Do not drop it manually."
      });
      return false;
    });
    const expectedExtraCount = expected.length;
    const unmatchedSource = sourceIndexes.filter(sourceIndex => {
      const signature = indexSignature(sourceIndex);
      const position = remaining.findIndex(destinationIndex => indexSignature(destinationIndex) === signature);
      if (position === -1) return true;
      remaining.splice(position, 1);
      return false;
    });
    const missing = [];
    for (const sourceIndex of unmatchedSource) {
      const position = comparisonMode === "mongosync-precommit"
        ? remaining.findIndex(destinationIndex => mongosyncDifferences(sourceIndex, destinationIndex) !== null)
        : -1;
      if (position === -1) {
        missing.push(sourceIndex.name || "<noname>");
        continue;
      }
      const destinationIndex = remaining.splice(position, 1)[0];
      expected.push({
        kind: "temporaryOptions",
        sourceIndex: sourceIndex.name || "<noname>",
        destinationIndex: destinationIndex.name || "<noname>",
        differences: mongosyncDifferences(sourceIndex, destinationIndex),
        reason: "Expected temporary mongosync index attributes; mongosync restores them during commit."
      });
    }
    return { missing, extra: remaining.map(index => index.name || "<noname>"), expected, expectedExtraCount };
  }

  // Returns a catalog plus non-fatal collection/db errors.
  function collectIndexCatalog(conn) {
    const catalog = {};
    const errors = [];
    const excludedDatabases = [];
    const dbNames = listDbNames(conn);
    dbNames.forEach(dbName => {
      if (dbName === "__mdb_internal_mongosync" || dbName.startsWith("__mdb_internal_mongosync_verifier")) {
        excludedDatabases.push(dbName);
        return;
      }
      const db = conn.getDB(dbName);
      let colls = [];
      try {
        colls = listUserCollections(db);
      } catch (e) {
        errors.push({ scope: "database", database: dbName, error: e.message || String(e) });
        return;
      }
      colls.forEach(cn => {
        const ns = dbName + "." + cn;
        let specs = [];
        try {
          specs = db.getCollection(cn).getIndexes();
        } catch (e) {
          catalog[ns] = { count: 0, indexes: [], names: [], hadError: true, error: e.message || String(e) };
          errors.push({ scope: "collection", namespace: ns, error: e.message || String(e) });
          return;
        }
        catalog[ns] = { count: specs.length, indexes: specs, names: specs.map(index => index.name || "<noname>") };
      });
    });
    return { catalog, errors, excludedDatabases };
  }

  function isImpacted(rec) {
    return rec.unexpectedCountsDiffer || rec.hadError || ((rec.missingOnDestination || []).length > 0) || ((rec.extraOnDestination || []).length > 0);
  }

  const sourceConn = safeConnect(SOURCE_URI);
  const destConn   = safeConnect(DEST_URI);

  if (sourceConn && sourceConn.__error) {
    print(JSON.stringify({ task: "index_count_compare", status: "ERROR", message: sourceConn.__error }));
    return;
  }
  if (destConn && destConn.__error) {
    print(JSON.stringify({ task: "index_count_compare", status: "ERROR", message: destConn.__error }));
    return;
  }

  try {
    const srcTopology = topologyInfo(sourceConn);
    const dstTopology = topologyInfo(destConn);
    const srcResult = collectIndexCatalog(sourceConn);
    const dstResult = collectIndexCatalog(destConn);
    const src = srcResult.catalog;
    const dst = dstResult.catalog;

    // UNION of namespaces (to catch dest-only and source-only)
    const nsSet = new Set([...Object.keys(src), ...Object.keys(dst)]);
    const namespaces = Array.from(nsSet).sort();

    let impacted = 0, onlyOnSource = 0, onlyOnDestination = 0, totalSourceIndexes = 0, totalDestinationIndexes = 0, totalMissing = 0, totalExtra = 0, namespacesWithErrors = 0;
    let expectedTemporaryIndexes = 0;

    const perNsAll = {};
    const expectedDifferences = [];
    namespaces.forEach(ns => {
      const s = src[ns] || { count: 0, indexes: [], names: [] };
      const d = dst[ns] || { count: 0, indexes: [], names: [] };

      const existsOnSource = Object.prototype.hasOwnProperty.call(src, ns);
      const existsOnDest   = Object.prototype.hasOwnProperty.call(dst, ns);
      totalSourceIndexes += s.count;
      totalDestinationIndexes += d.count;

      const comparison = compareIndexes(s.indexes, d.indexes, dstTopology.type === "mongos");
      const missingOnDest = comparison.missing;
      const extraOnDest = comparison.extra;
      for (const expected of comparison.expected) expectedDifferences.push({ namespace: ns, ...expected });
      expectedTemporaryIndexes += comparison.expectedExtraCount;

      const countsDiffer = s.count !== d.count;
      const unexpectedCountsDiffer = s.count !== d.count - comparison.expectedExtraCount;
      const hadError = !!(s.hadError || d.hadError);

      if (unexpectedCountsDiffer || missingOnDest.length > 0 || extraOnDest.length > 0 || hadError) impacted++;
      if (existsOnSource && !existsOnDest) onlyOnSource++;
      if (!existsOnSource && existsOnDest) onlyOnDestination++;
      totalMissing += missingOnDest.length;
      totalExtra += extraOnDest.length;
      if (hadError) namespacesWithErrors++;

      const base = {
        existsOnSource,
        existsOnDestination: existsOnDest,
        sourceCount: s.count,
        destinationCount: d.count,
        countsDiffer,
        unexpectedCountsDiffer,
        missingOnDestination: missingOnDest,
        extraOnDestination: extraOnDest,
        expectedDifferenceCount: comparison.expected.length,
        expectedIndexNames: comparison.expected.map(expected => expected.destinationIndex),
        expectedReasons: Array.from(new Set(comparison.expected.map(expected => expected.reason))),
        hadError,
        errorDetail: (s.error || d.error) || undefined
      };
      base.assessment = isImpacted(base) ? "WARN" : comparison.expected.length > 0 ? "EXPECTED" : "OK";

      if (INCLUDE_NAMES || isImpacted(base) || base.expectedDifferenceCount > 0) {
        base.sourceIndexNames = s.names;
        base.destinationIndexNames = d.names;
      }

      perNsAll[ns] = base;
    });

    // Build a small quickSummary for both missing destination indexes and destination-only indexes.
    const impactedEntries = Object.entries(perNsAll)
      .filter(([, rec]) => isImpacted(rec) || rec.expectedDifferenceCount > 0)
      .sort((a, b) => {
        const aDiff = (a[1].missingOnDestination || []).length + (a[1].extraOnDestination || []).length;
        const bDiff = (b[1].missingOnDestination || []).length + (b[1].extraOnDestination || []).length;
        return bDiff - aDiff;
      });

    const quickSummary = impactedEntries.slice(0, MAX_NS_SUMMARY).map(([ns, rec]) => {
      const miss = rec.missingOnDestination || [];
      const extra = rec.extraOnDestination || [];
      const missingSample = miss.slice(0, MAX_INDEXES_PER_NS);
      const extraSample = extra.slice(0, MAX_INDEXES_PER_NS);
      return {
        ns,
        sourceCount: rec.sourceCount,
        destinationCount: rec.destinationCount,
        missingCount: miss.length,
        missingSample,
        moreMissing: Math.max(0, miss.length - missingSample.length),
        extraCount: extra.length,
        extraSample,
        moreExtra: Math.max(0, extra.length - extraSample.length),
        assessment: rec.assessment,
        expectedDifferenceCount: rec.expectedDifferenceCount,
        expectedIndexNames: rec.expectedIndexNames,
        expectedReasons: rec.expectedReasons
      };
    });

    // Apply verbosity filter for perNamespace
    let perNsOut = {};
    if (VERBOSITY === "full") {
      perNsOut = perNsAll;
    } else if (VERBOSITY === "impacted") {
      for (const [ns, rec] of Object.entries(perNsAll)) {
        if (isImpacted(rec) || rec.expectedDifferenceCount > 0) perNsOut[ns] = rec;
      }
    } else { // "summary"
      perNsOut = {};
    }

    const hasCatalogErrors = namespacesWithErrors > 0 || srcResult.errors.length > 0 || dstResult.errors.length > 0;
    const status = impacted > 0 || hasCatalogErrors ? "WARN" : "OK";
    let message = "Index counts and definitions align (no missing indexes on destination).";
    if (impacted > 0 && hasCatalogErrors) {
      message = `Index differences found on ${impacted} namespace(s), with catalog read issues on ${namespacesWithErrors} namespace(s). Source indexes: ${totalSourceIndexes}; destination indexes: ${totalDestinationIndexes}; missing on destination: ${totalMissing}; extra on destination: ${totalExtra}. See data.quickSummary and data.errors.`;
    } else if (impacted > 0) {
      message = `Index differences found on ${impacted} namespace(s). Source indexes: ${totalSourceIndexes}; destination indexes: ${totalDestinationIndexes}; missing on destination: ${totalMissing}; extra on destination: ${totalExtra}. See data.quickSummary.`;
    } else if (hasCatalogErrors) {
      message = `Catalog read issues found while checking indexes. Source indexes read: ${totalSourceIndexes}; destination indexes read: ${totalDestinationIndexes}. See data.errors.`;
    }
    if (comparisonMode === "mongosync-precommit") {
      if (status === "OK") message = "Application index definitions match pre-cutover expectations.";
      message += ` ${expectedDifferences.length} expected temporary index difference(s) recorded in data.expectedDifferences.`;
      if (expectedTemporaryIndexes > 0) message += ` ${expectedTemporaryIndexes} temporary mongosync shard-key index(es) are expected to be dropped by mongosync during commit; do not drop them manually.`;
      message += " Recheck with --strict after cutover.";
    }

    const out = {
      task: "index_count_compare",
      status,
      message,
      data: {
        comparisonMode,
        expectedDifferences,
        excludedDatabases: {
          source: srcResult.excludedDatabases,
          destination: dstResult.excludedDatabases
        },
        summary: {
          namespacesChecked: namespaces.length,
          impactedNamespaces: impacted,
          onlyOnDestination,
          onlyOnSource,
          totalSourceIndexes,
          totalDestinationIndexes,
          totalMissingIndexes: totalMissing,
          totalExtraIndexesOnDestination: totalExtra,
          expectedMongosyncDifferences: expectedDifferences.length,
          expectedTemporaryIndexesOnDestination: expectedTemporaryIndexes,
          namespacesWithErrors,
          verbosity: VERBOSITY,
          maxNsInSummary: MAX_NS_SUMMARY,
          maxIndexesPerNsInSummary: MAX_INDEXES_PER_NS
        },
        topology: {
          source: srcTopology,
          destination: dstTopology,
          note: "For sharded clusters, use mongos URIs. A shard replica set URI only compares that shard."
        },
        errors: {
          source: srcResult.errors,
          destination: dstResult.errors
        },
        quickSummary,      // <= short, human-friendly list
        perNamespace: perNsOut // <= detailed records (impacted or full/summary based on VERBOSITY)
      }
    };

    print(JSON.stringify(out));

  } catch (e) {
    print(JSON.stringify({
      task: "index_count_compare",
      status: "ERROR",
      message: e.message || String(e)
    }));
  }
})();
