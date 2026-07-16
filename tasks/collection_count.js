// Compare destination against source collection catalogs.
// Injected by Go runner: SOURCE_URI, DEST_URI
// Optional (set at top if you want different behavior):
//   var VERBOSITY = "impacted"; // "summary" | "impacted" | "full"
//   var MAX_NS_SUMMARY = 1000;

(function () {
  "use strict";

  // Defaults if not provided
  if (typeof VERBOSITY === "undefined") var VERBOSITY = "summary";
  if (typeof MAX_NS_SUMMARY === "undefined") var MAX_NS_SUMMARY = 1000; // big enough to cover ALL impacted namespaces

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

  function listUserCollectionInfos(db) {
    return db.getCollectionInfos({})
      .filter(i => !i.name.startsWith("system."))
      .map(i => ({
        name: i.name,
        type: i.type || "collection",
        capped: !!(i.options && i.options.capped)
      }));
  }

  // Returns a catalog (namespace -> {dbName, name, type, capped}) plus non-fatal db errors.
  function collectCollectionCatalog(conn) {
    const catalog = {};
    const errors = [];
    const dbNames = listDbNames(conn);
    dbNames.forEach(dbName => {
      const db = conn.getDB(dbName);
      let infos = [];
      try {
        infos = listUserCollectionInfos(db);
      } catch (e) {
        errors.push({ scope: "database", database: dbName, error: e.message || String(e) });
        return;
      }
      infos.forEach(info => {
        const ns = dbName + "." + info.name;
        catalog[ns] = { dbName, name: info.name, type: info.type, capped: info.capped };
      });
    });
    return { catalog, errors };
  }

  function isImpacted(rec) {
    return !rec.existsOnSource || !rec.existsOnDestination || rec.typeMismatch || rec.cappedMismatch;
  }

  if (typeof SOURCE_URI === "undefined" || !SOURCE_URI) {
    print(JSON.stringify({ task: "collection_count_compare", status: "ERROR", message: "SOURCE_URI is required." }));
    return;
  }
  if (typeof DEST_URI === "undefined" || !DEST_URI) {
    print(JSON.stringify({ task: "collection_count_compare", status: "ERROR", message: "DEST_URI is required." }));
    return;
  }

  const sourceConn = safeConnect(SOURCE_URI);
  const destConn   = safeConnect(DEST_URI);

  if (sourceConn && sourceConn.__error) {
    print(JSON.stringify({ task: "collection_count_compare", status: "ERROR", message: sourceConn.__error }));
    return;
  }
  if (destConn && destConn.__error) {
    print(JSON.stringify({ task: "collection_count_compare", status: "ERROR", message: destConn.__error }));
    return;
  }

  try {
    const srcTopology = topologyInfo(sourceConn);
    const dstTopology = topologyInfo(destConn);
    const srcResult = collectCollectionCatalog(sourceConn);
    const dstResult = collectCollectionCatalog(destConn);
    const src = srcResult.catalog;
    const dst = dstResult.catalog;

    // UNION of namespaces (to catch dest-only and source-only)
    const nsSet = new Set([...Object.keys(src), ...Object.keys(dst)]);
    const namespaces = Array.from(nsSet).sort();

    let impacted = 0, missingOnDestination = 0, extraOnDestination = 0, typeMismatches = 0, cappedMismatches = 0;

    const perNsAll = {};
    namespaces.forEach(ns => {
      const s = src[ns];
      const d = dst[ns];
      const existsOnSource = !!s;
      const existsOnDestination = !!d;

      const typeMismatch = existsOnSource && existsOnDestination && s.type !== d.type;
      const cappedMismatch = existsOnSource && existsOnDestination && s.capped !== d.capped;

      if (existsOnSource && !existsOnDestination) missingOnDestination++;
      if (!existsOnSource && existsOnDestination) extraOnDestination++;
      if (typeMismatch) typeMismatches++;
      if (cappedMismatch) cappedMismatches++;

      const rec = {
        existsOnSource,
        existsOnDestination,
        sourceType: existsOnSource ? s.type : undefined,
        destinationType: existsOnDestination ? d.type : undefined,
        typeMismatch,
        sourceCapped: existsOnSource ? s.capped : undefined,
        destinationCapped: existsOnDestination ? d.capped : undefined,
        cappedMismatch
      };

      if (isImpacted(rec)) impacted++;
      perNsAll[ns] = rec;
    });

    // Short, human-friendly list of impacted namespaces (most severe first: missing
    // > extra > type/capped-only mismatches).
    const impactedEntries = Object.entries(perNsAll)
      .filter(([, rec]) => isImpacted(rec))
      .sort((a, b) => {
        const sev = rec => (!rec.existsOnDestination ? 3 : !rec.existsOnSource ? 2 : (rec.typeMismatch || rec.cappedMismatch) ? 1 : 0);
        return sev(b[1]) - sev(a[1]);
      });

    const quickSummary = impactedEntries.slice(0, MAX_NS_SUMMARY).map(([ns, rec]) => ({
      ns,
      existsOnSource: rec.existsOnSource,
      existsOnDestination: rec.existsOnDestination,
      sourceType: rec.sourceType,
      destinationType: rec.destinationType,
      typeMismatch: rec.typeMismatch,
      cappedMismatch: rec.cappedMismatch
    }));

    // Apply verbosity filter for perNamespace
    let perNsOut = {};
    if (VERBOSITY === "full") {
      perNsOut = perNsAll;
    } else if (VERBOSITY === "impacted") {
      for (const [ns, rec] of Object.entries(perNsAll)) {
        if (isImpacted(rec)) perNsOut[ns] = rec;
      }
    } else { // "summary"
      perNsOut = {};
    }

    const hasCatalogErrors = srcResult.errors.length > 0 || dstResult.errors.length > 0;
    const status = impacted > 0 || hasCatalogErrors ? "WARN" : "OK";
    let message = "Collection catalogs match (no missing, extra, or mismatched collections).";
    if (impacted > 0 && hasCatalogErrors) {
      message = `Collection differences found on ${impacted} namespace(s), with catalog read issues. Missing on destination: ${missingOnDestination}; extra on destination: ${extraOnDestination}; type mismatches: ${typeMismatches}; capped mismatches: ${cappedMismatches}. See data.quickSummary and data.errors.`;
    } else if (impacted > 0) {
      message = `Collection differences found on ${impacted} namespace(s). Missing on destination: ${missingOnDestination}; extra on destination: ${extraOnDestination}; type mismatches: ${typeMismatches}; capped mismatches: ${cappedMismatches}. See data.quickSummary.`;
    } else if (hasCatalogErrors) {
      message = "Catalog read issues found while checking collections. See data.errors.";
    }

    const out = {
      task: "collection_count_compare",
      status,
      message,
      data: {
        summary: {
          namespacesChecked: namespaces.length,
          impactedNamespaces: impacted,
          missingOnDestination,
          extraOnDestination,
          typeMismatches,
          cappedMismatches,
          verbosity: VERBOSITY,
          maxNsInSummary: MAX_NS_SUMMARY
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
      task: "collection_count_compare",
      status: "ERROR",
      message: e.message || String(e)
    }));
  }
})();
