// tasks/check_free_disk_space.js
// Reports free disk space on the destination (mongos or standalone) via
// admin.stats() (fsUsedSize/fsTotalSize). Warns when any node's free
// fraction is below WARN_THRESHOLD.
//
// Runner injects: DEST_URI (required), WARN_THRESHOLD (optional). SOURCE_URI is unused.

(function () {
  "use strict";

  const taskName = "check_free_disk_space";

  function emit(payload) { print(JSON.stringify(payload)); }
  function emitError(message) { emit({ task: taskName, status: "ERROR", message: message }); }
  function emitSkip(message)  { emit({ task: taskName, status: "SKIP",  message: message }); }

  // ----- WARN_THRESHOLD -----
  let warnThreshold = 0.25;
  if (typeof WARN_THRESHOLD !== "undefined") {
    const parsed = parseFloat(WARN_THRESHOLD);
    if (!isNaN(parsed) && parsed > 0 && parsed < 1) warnThreshold = parsed;
  }
  const thresholdDisplay = (warnThreshold * 100).toFixed(0);

  // ----- DEST_URI required -----
  if (typeof DEST_URI === "undefined" || !DEST_URI) {
    emitError("DEST_URI is required but was not provided.");
    return;
  }

  // ----- connect -----
  let conn;
  try {
    conn = new Mongo(DEST_URI);
    conn.getDB("admin").runCommand({ ping: 1 });
  } catch (err) {
    emitError("Failed to connect to destination: " + (err && err.message ? err.message : String(err)));
    return;
  }

  // The freeStorage option on admin.stats() was added in MongoDB 4.4. Older
  // servers ignore it, but we omit it to stay strictly within their contract.
  function serverVersion(c) {
    try {
      const bi = c.getDB("admin").runCommand({ buildInfo: 1 });
      if (bi && bi.ok === 1 && bi.versionArray) {
        return { major: bi.versionArray[0] || 0, minor: bi.versionArray[1] || 0, full: bi.version || "unknown" };
      }
    } catch (_) {}
    return { major: 0, minor: 0, full: "unknown" };
  }
  const ver = serverVersion(conn);
  const supportsFreeStorageOpt = (ver.major > 4) || (ver.major === 4 && ver.minor >= 4);

  // ----- read stats -----
  let stats;
  try {
    const adminDB = conn.getDB("admin");
    stats = supportsFreeStorageOpt ? adminDB.stats({ freeStorage: 1 }) : adminDB.stats();
  } catch (err) {
    emitError("Failed to read admin.stats(): " + (err && err.message ? err.message : String(err)));
    return;
  }

  // ----- per-node accounting -----
  const nodes = {};
  let lowSpaceDetected = false;
  let nodesWithData = 0;
  let nodesTotal = 0;

  function recordNode(name, used, total) {
    nodesTotal++;
    if (typeof used !== "number" || typeof total !== "number" || total <= 0) {
      nodes[name] = { error: "fsUsedSize/fsTotalSize not available" };
      return;
    }
    nodesWithData++;
    const freeBytes = total - used;
    const freePercent = (freeBytes / total) * 100;
    nodes[name] = {
      fsUsedSize: used,
      fsTotalSize: total,
      freeBytes: freeBytes,
      freeGB: (freeBytes / (1024 * 1024 * 1024)).toFixed(2),
      usedGB: (used / (1024 * 1024 * 1024)).toFixed(2),
      totalGB: (total / (1024 * 1024 * 1024)).toFixed(2),
      freePercent: `${freePercent.toFixed(2)}%`
    };
    if ((freePercent / 100) < warnThreshold) lowSpaceDetected = true;
  }

  if (stats.raw) {
    for (const shardName in stats.raw) {
      const s = stats.raw[shardName] || {};
      recordNode(shardName, s.fsUsedSize, s.fsTotalSize);
    }
  } else {
    recordNode("primary", stats.fsUsedSize, stats.fsTotalSize);
  }

  // ----- SKIP when the check genuinely doesn't apply ------
  // In-memory storage engine, very old servers, or some managed environments
  // never report fsUsedSize/fsTotalSize. SKIP rather than masquerading as WARN.
  if (nodesTotal > 0 && nodesWithData === 0) {
    emitSkip(`fsUsedSize/fsTotalSize unavailable on destination (server ${ver.full}); free-disk check does not apply (e.g. in-memory storage engine).`);
    return;
  }

  // ----- verdict -----
  let status = "OK";
  let message = `Free disk space above threshold (${thresholdDisplay}%) on all ${nodesWithData} node(s).`;
  if (lowSpaceDetected) {
    status = "WARN";
    message = `Free disk space below threshold (${thresholdDisplay}%) on one or more nodes.`;
  } else if (nodesWithData < nodesTotal) {
    status = "WARN";
    message = `Stats missing on ${nodesTotal - nodesWithData} of ${nodesTotal} node(s); reporting on the rest.`;
  }

  emit({
    task: taskName,
    status: status,
    message: message,
    data: {
      serverVersion: ver.full,
      thresholdFraction: warnThreshold,
      usedFreeStorageOption: supportsFreeStorageOpt,
      nodes: nodes
    }
  });
})();
