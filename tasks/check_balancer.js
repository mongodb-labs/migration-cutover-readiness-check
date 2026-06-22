// tasks/check_balancer.js
// Goal: Check ONLY destination balancer.
//  - If ON: WARN with clear instruction to disable before cutover.
//  - If OFF: OK (pass). No extra noise beyond the standard message.
//  - If dest is not mongos: SKIP.

(function () {
  "use strict";

  const TASK = "check_balancer";

  function out(obj) { print(JSON.stringify(obj)); }
  function error(msg) { out({ task: TASK, status: "ERROR", message: msg }); }
  function skip(msg, extra) {
    const o = { task: TASK, status: "SKIP", message: msg };
    if (extra) o.data = extra;
    out(o);
  }

  if (typeof DEST_URI === "undefined" || !DEST_URI) {
    return error("DEST_URI is required.");
  }

  // Connect to destination
  let conn;
  try {
    conn = new Mongo(DEST_URI); // works under --nodb
  } catch (e) {
    return error("Failed to connect to DEST_URI: " + (e.message || String(e)));
  }

  // Detect mongos
  function isMongos(c) {
    try {
      const admin = c.getDB("admin");
      let hello = null;
      try { hello = admin.runCommand({ hello: 1 }); } catch (_) {}
      if (!hello || hello.ok !== 1) { try { hello = admin.runCommand({ isMaster: 1 }); } catch (_) {} }
      return !!(hello && (hello.msg === "isdbgrid" || hello.isdbgrid === true));
    } catch (_) {
      return false;
    }
  }

  if (!isMongos(conn)) {
    return skip("Destination is not a mongos; balancer check skipped.", { topology: "not_mongos" });
  }

  // Determine balancer state from config.settings
  // In config.settings, {_id:"balancer", stopped:true} => DISABLED.
  // Missing doc or stopped:false => ENABLED (default).
  let enabled = null;
  try {
    const cfg = conn.getDB("config");
    const bal = cfg.settings.findOne({ _id: "balancer" }) || {};
    enabled = !(bal.stopped === true);
  } catch (e) {
    return error("Unable to read balancer state from config.settings: " + (e.message || String(e)));
  }

  if (enabled) {
    return out({
      task: TASK,
      status: "WARN",
      message: "Balancer is ON on the destination cluster. Please turn off the balancer before cutover as it may interfere with migration.",
      data: { balancerEnabled: true, topology: "mongos", detectedVia: "config.settings" }
    });
  } else {
    return out({
      task: TASK,
      status: "OK",
      message: "Balancer is OFF on destination cluster (expected for cutover).",
      data: { balancerEnabled: false, topology: "mongos", detectedVia: "config.settings" }
    });
  }
})();
                