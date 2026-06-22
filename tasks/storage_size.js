// tasks/storage_size.js
// Requires injected globals from the Go runner: SOURCE_URI, DEST_URI, WARN_THRESHOLD
// Prints exactly ONE line of JSON to stdout.

(function () {
    "use strict";
  
    // --- helpers ---------------------------------------------------------------
  
    function toBytes(x) {
      if (x == null) return 0;
      if (typeof x === "number" && isFinite(x)) return x;
      if (typeof x === "string") {
        const n = Number(x);
        return isFinite(n) ? n : 0;
      }
      if (typeof x === "object") {
        if (typeof x.toNumber === "function") {
          const n = x.toNumber();
          return isFinite(n) ? n : 0;
        }
        if (Object.prototype.hasOwnProperty.call(x, "low") &&
            Object.prototype.hasOwnProperty.call(x, "high")) {
          const n = x.low + x.high * 0x100000000; // 2^32
          return isFinite(n) ? n : 0;
        }
        if (Object.prototype.hasOwnProperty.call(x, "$numberLong")) {
          const n = Number(x.$numberLong);
          return isFinite(n) ? n : 0;
        }
        if (typeof x.valueOf === "function") {
          const v = x.valueOf();
          const n = Number(v);
          return isFinite(n) ? n : 0;
        }
      }
      return 0;
    }
  
    function humanBytes(n) {
      const units = ["B","KB","MB","GB","TB","PB","EB","ZB","YB"];
      if (!isFinite(n) || n <= 0) return "0B";
      const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1);
      const val = n / Math.pow(1024, i);
      return val.toFixed(2) + units[i];
    }
  
    function toGB(nBytes, decimals) {
      const gb = nBytes / (1024 * 1024 * 1024);
      const d = (typeof decimals === "number" ? decimals : 4);
      return Number.isFinite(gb) ? Number(gb.toFixed(d)) : 0;
    }
  
    function safeConnect(uri) {
      try { return new Mongo(uri); }
      catch (e) { return { __error: "Connection failed: " + e.message }; }
    }

    function isSystemDb(name) {
      return name === "admin" || name === "config" || name === "local";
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
  
    function clusterTotals(conn) {
      if (conn && conn.__error) return { ok: 0, error: conn.__error };
      try {
        const admin = conn.getDB("admin");
        const res = admin.runCommand({ listDatabases: 1, nameOnly: false });
        if (!res || res.ok !== 1) {
          return { ok: 0, error: (res && res.errmsg) ? res.errmsg : "listDatabases failed" };
        }
        let total = 0;
        let applicationTotal = 0;
        const databases = [];
        for (const db of (res.databases || [])) {
          const sz = toBytes(db.sizeOnDisk);
          const system = isSystemDb(db.name);
          total += sz;
          if (!system) applicationTotal += sz;
          databases.push({ name: db.name, sizeBytes: sz, system });
        }
        return { ok: 1, totalBytes: total, applicationTotalBytes: applicationTotal, databases };
      } catch (e) {
        return { ok: 0, error: e.message || String(e) };
      }
    }
  
    // --- main ------------------------------------------------------------------
  
    const sourceConn = safeConnect(SOURCE_URI);
    const destConn   = safeConnect(DEST_URI);
    const srcTopology = topologyInfo(sourceConn);
    const dstTopology = topologyInfo(destConn);
  
    const src = clusterTotals(sourceConn);
    const dst = clusterTotals(destConn);
  
    let status = "OK";
    let message = "";
    let ratio = null;
    const threshold = 1 + (typeof WARN_THRESHOLD === "number" ? WARN_THRESHOLD : 0.25);
  
    if (src.ok !== 1) {
      status = "ERROR";
      message = "Source listDatabases error: " + src.error;
    } else if (dst.ok !== 1) {
      status = "ERROR";
      message = "Destination listDatabases error: " + dst.error;
    } else {
      const s = Number(src.applicationTotalBytes) || 0;
      const d = Number(dst.applicationTotalBytes) || 0;
  
      if (s > 0) {
        ratio = d / s;
        if (ratio > threshold) {
          status = "WARN";
          message = `Destination application storage (${humanBytes(d)}) is ${(ratio*100).toFixed(1)}% of source application storage (${humanBytes(s)}), above threshold (${((threshold-1)*100).toFixed(0)}%).`;
        } else {
          message = `Destination application storage (${humanBytes(d)}) vs source application storage (${humanBytes(s)}): within threshold.`;
        }
      } else {
        if (d > 0) {
          status = "WARN";
          message = `Source application total is 0B but destination application total is ${humanBytes(d)}. Check migration scope and cleanup.`;
        } else {
          message = "Both source and destination report ~0B of application data.";
        }
      }
    }
  
    const out = {
      task: "storage_size_compare",
      status,
      message,
      data: {
        thresholdFraction: (typeof WARN_THRESHOLD === "number" ? WARN_THRESHOLD : 0.25),
        ratio,
        comparisonScope: "application databases only (admin/config/local excluded)",
        topology: {
          source: srcTopology,
          destination: dstTopology,
          note: "For sharded clusters, use mongos URIs. A shard replica set URI only measures that shard."
        },
        source: {
          totalBytes: src.totalBytes || 0,
          totalGB: toGB(src.totalBytes || 0, 4),
          applicationTotalBytes: src.applicationTotalBytes || 0,
          applicationTotalGB: toGB(src.applicationTotalBytes || 0, 4),
          databases: (src.databases || []).map(d => ({
            name: d.name,
            system: !!d.system,
            sizeBytes: d.sizeBytes,
            sizeGB: toGB(d.sizeBytes, 4)
          }))
        },
        destination: {
          totalBytes: dst.totalBytes || 0,
          totalGB: toGB(dst.totalBytes || 0, 4),
          applicationTotalBytes: dst.applicationTotalBytes || 0,
          applicationTotalGB: toGB(dst.applicationTotalBytes || 0, 4),
          databases: (dst.databases || []).map(d => ({
            name: d.name,
            system: !!d.system,
            sizeBytes: d.sizeBytes,
            sizeGB: toGB(d.sizeBytes, 4)
          }))
        }
      }
    };
  
    print(JSON.stringify(out));
  })();
  
