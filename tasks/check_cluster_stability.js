// Reports stability diagnostics for all data-bearing replica-set members
// or only each shard primary of a sharded destination.
// Runner injects: DEST_URI (required).

(function () {
  "use strict";

  const TASK = "check_cluster_stability";
  const MIN_FREE_MEMORY_PERCENT = 10;
  const MAX_SYSTEM_CPU_USER_PERCENT = 75;
  const MAX_SYSTEM_CPU_IOWAIT_PERCENT = 5;
  const MAX_DISK_AVERAGE_QUEUE_LENGTH = 10;
  const MAX_WT_CACHE_FILL_RATIO_PERCENT = 85;
  const MAX_WT_CACHE_DIRTY_LEAF_FILL_RATIO_PERCENT = 5;
  const CPU_SAMPLE_INTERVAL_MS = 1000;
  const KIB = 1024;
  const shardDirectPort = typeof SHARD_DIRECT_PORT === "undefined" ? null : Number(SHARD_DIRECT_PORT);
  const modifyShardPort = typeof modifyPort === "undefined" ? true : modifyPort;
  let destinationMajorVersion = null;
  let destinationAuthSource = null;

  function emit(status, message, data) {
    const result = { task: TASK, status: status, message: message };
    if (data !== undefined) result.data = data;
    print(JSON.stringify(result));
  }

  function numberValue(value) {
    if (value === undefined || value === null) return null;
    const parsed = Number(value);
    return Number.isFinite(parsed) ? parsed : null;
  }

  function cacheFillRatioPercent(bytes, maximumBytes) {
    if (bytes === null || bytes < 0 || maximumBytes === null || maximumBytes <= 0) return null;
    return (bytes / maximumBytes) * 100;
  }

  function cpuPercentages(before, after) {
    const fields = ["user_ms", "nice_ms", "system_ms", "idle_ms", "iowait_ms", "irq_ms", "softirq_ms", "steal_ms"];
    const deltas = {};
    let totalDelta = 0;
    for (const field of fields) {
      const previous = numberValue(before[field]);
      const current = numberValue(after[field]);
      if (previous === null || current === null || current < previous) return { user: null, iowait: null };
      deltas[field] = current - previous;
      totalDelta += deltas[field];
    }
    if (totalDelta <= 0) return { user: null, iowait: null };
    return {
      user: (deltas.user_ms / totalDelta) * 100,
      iowait: (deltas.iowait_ms / totalDelta) * 100
    };
  }

  function diskAverageQueueLengths(beforeDisks, afterDisks, elapsedMs) {
    const before = beforeDisks && typeof beforeDisks === "object" ? beforeDisks : {};
    const after = afterDisks && typeof afterDisks === "object" ? afterDisks : {};
    const devices = Array.from(new Set(Object.keys(before).concat(Object.keys(after))));
    return devices.map((device) => {
      const previous = numberValue(before[device] && before[device].io_queued_ms);
      const current = numberValue(after[device] && after[device].io_queued_ms);
      const averageQueueLength = previous === null || current === null || current < previous || elapsedMs <= 0
        ? null
        : (current - previous) / elapsedMs;
      return {
        device: device,
        averageQueueLength: averageQueueLength === null ? null : Number(averageQueueLength.toFixed(2))
      };
    });
  }

  function errorText(error) {
    return error && error.message ? error.message : String(error);
  }

  function normalizeDiagnosticData(data) {
    const common = data.common || {};
    const shard = data.shard || {};
    const systemMetricsPath = data.systemMetrics ? "systemMetrics"
      : common.systemMetrics ? "common.systemMetrics" : "shard.systemMetrics";
    return {
      serverStatus: data.serverStatus || shard.serverStatus || common.serverStatus || {},
      systemMetrics: data.systemMetrics || common.systemMetrics || shard.systemMetrics || {},
      systemMetricsPath: systemMetricsPath
    };
  }

  function makeDirectURI(uri, memberName, replicaSetName, isShardConnection = false) {
    const components = /^(mongodb(?:\+srv)?:\/\/)([^/?#]*)(.*)$/.exec(uri);
    if (!components) throw new Error("Expected a mongodb:// or mongodb+srv:// connection string.");
    const userInfo = components[2].slice(0, components[2].lastIndexOf("@") + 1);
    const originalURI = new URL(components[1] + userInfo + memberName + components[3]);
    const memberURI = new URL(`mongodb://${memberName}`);
    const wasSRV = originalURI.protocol === "mongodb+srv:";
    originalURI.protocol = "mongodb:";
    originalURI.hostname = memberURI.hostname;
    const advertisedPort = memberURI.port || "27017";
    const rewriteVersionPort = destinationMajorVersion === 9 && modifyShardPort && advertisedPort === "27117";
    const useDirectDefaults = isShardConnection || rewriteVersionPort;
    originalURI.port = isShardConnection && shardDirectPort !== null
      ? String(shardDirectPort)
      : rewriteVersionPort
        ? "27017"
        : advertisedPort;

    for (const key of Array.from(originalURI.searchParams.keys())) {
      const normalized = key.toLowerCase();
      if (normalized === "srvservicename" || normalized === "srvmaxhosts" || normalized === "replicaset" || normalized === "directconnection" || normalized === "loadbalanced") {
        originalURI.searchParams.delete(key);
      }
    }
    originalURI.searchParams.set("replicaSet", replicaSetName);
    originalURI.searchParams.set("directConnection", "true");

    const hasTLSOption = Array.from(originalURI.searchParams.keys()).some((key) => {
      const normalized = key.toLowerCase();
      return normalized === "tls" || normalized === "ssl";
    });
    if (wasSRV && !hasTLSOption) originalURI.searchParams.set("tls", "true");

    const hasAuthSource = Array.from(originalURI.searchParams.keys()).some((key) => key.toLowerCase() === "authsource");
    if (!hasAuthSource && wasSRV && destinationAuthSource !== null) {
      originalURI.searchParams.set("authSource", destinationAuthSource);
    }
    if (useDirectDefaults) {
      for (const option of ["connectTimeoutMS", "serverSelectionTimeoutMS"]) {
        const present = Array.from(originalURI.searchParams.keys()).some((key) => key.toLowerCase() === option.toLowerCase());
        if (!present) originalURI.searchParams.set(option, "5000");
      }
    }
    return originalURI.toString();
  }

  function unavailableMember(member, reason, details) {
    return {
      host: member.name,
      ...(member.shard !== undefined ? { shard: member.shard, replicaSet: member.replicaSet } : {}),
      state: member.stateStr || "UNKNOWN",
      status: "UNAVAILABLE",
      error: reason,
      systemMemoryTotalMB: null,
      systemMemoryFreeMB: null,
      systemMemoryAvailableMB: null,
      systemMemoryAvailablePercent: null,
      systemMemoryUtilizationPercent: null,
      pageheapFreeMB: null,
      systemCPUUserPercent: null,
      systemCPUIOWaitPercent: null,
      diskAverageQueueLengths: [],
      ssWTCacheFillRatioPercent: null,
      ssWTCacheDirtyLeafFillRatioPercent: null,
      ssMemoryFragmentationRatio: null,
      ...(details || {})
    };
  }

  if (typeof DEST_URI === "undefined" || !DEST_URI) {
    emit("ERROR", "DEST_URI is required.");
    return;
  }
  if (shardDirectPort !== null && (!Number.isInteger(shardDirectPort) || shardDirectPort < 1 || shardDirectPort > 65535)) {
    emit("ERROR", "SHARD_DIRECT_PORT must be an integer between 1 and 65535.");
    return;
  }
  if (typeof modifyShardPort !== "boolean") {
    emit("ERROR", "modifyPort must be a boolean when specified.");
    return;
  }

  let seedConnection;
  let hello;
  try {
    seedConnection = new Mongo(DEST_URI);
    const admin = seedConnection.getDB("admin");
    hello = admin.runCommand({ hello: 1 });
    if (!hello || hello.ok !== 1) hello = admin.runCommand({ isMaster: 1 });
    if (DEST_URI.startsWith("mongodb+srv://") &&
        !Array.from(new URL(DEST_URI).searchParams.keys()).some((key) => key.toLowerCase() === "authsource")) {
      const authentication = admin.runCommand({ connectionStatus: 1 });
      const users = authentication && authentication.authInfo && authentication.authInfo.authenticatedUsers;
      if (!authentication || authentication.ok !== 1 || !Array.isArray(users) || users.length > 1 ||
          (users.length === 1 && (typeof users[0].db !== "string" || !users[0].db))) {
        throw new Error("Unable to determine the SRV connection's authentication database for direct member checks.");
      }
      if (users.length === 1) destinationAuthSource = users[0].db;
    }
  } catch (error) {
    emit("ERROR", "Failed to connect to the destination or inspect its topology: " + errorText(error));
    return;
  }

  const isSharded = !!(hello && (hello.msg === "isdbgrid" || hello.isdbgrid === true));
  let members;
  let arbitersExcluded = 0;
  if (isSharded || (hello && hello.setName)) {
    let buildInfo;
    try {
      buildInfo = seedConnection.getDB("admin").runCommand({ buildInfo: 1 });
    } catch (error) {
      emit("ERROR", "Unable to detect destination version with buildInfo: " + errorText(error), { topology: isSharded ? "sharded" : "replica_set" });
      return;
    }
    if (buildInfo && buildInfo.ok === 1) {
      destinationMajorVersion = numberValue(Array.isArray(buildInfo.versionArray) ? buildInfo.versionArray[0] : undefined);
      if (destinationMajorVersion === null) {
        const versionMatch = /^(\d+)\./.exec(String(buildInfo.version || ""));
        if (versionMatch) destinationMajorVersion = Number(versionMatch[1]);
      }
    }
    if (!Number.isInteger(destinationMajorVersion) || destinationMajorVersion <= 0) {
      emit("ERROR", "buildInfo did not return a valid destination version.", { topology: isSharded ? "sharded" : "replica_set" });
      return;
    }
  }
  if (isSharded) {
    let shardList;
    try {
      shardList = seedConnection.getDB("admin").runCommand({ listShards: 1 });
    } catch (error) {
      emit("ERROR", "Unable to enumerate shards with listShards: " + errorText(error), { topology: "sharded" });
      return;
    }
    if (!shardList || shardList.ok !== 1 || !Array.isArray(shardList.shards) || shardList.shards.length === 0) {
      emit("ERROR", "listShards did not return any shards.", { topology: "sharded" });
      return;
    }
    members = shardList.shards.map((shard) => {
      const host = String(shard.host || "");
      const separator = host.indexOf("/");
      const replicaSet = separator > 0 ? host.slice(0, separator) : null;
      const seeds = replicaSet ? host.slice(separator + 1).split(",").filter(Boolean) : [];
      return { name: seeds[0] || host || String(shard._id), shard: shard._id, replicaSet: replicaSet, seeds: seeds };
    });
  } else {
    if (!hello || !hello.setName) {
      emit("WARN", "Destination is not a replica set; memory stability analysis was not performed.", {
        topology: "not_replica_set",
        analysisPerformed: false
      });
      return;
    }

    let replicaStatus;
    try {
      replicaStatus = seedConnection.getDB("admin").runCommand({ replSetGetStatus: 1 });
    } catch (error) {
      emit("ERROR", "Unable to enumerate replica-set members with replSetGetStatus: " + errorText(error), {
        topology: "replica_set",
        replicaSet: hello.setName
      });
      return;
    }
    if (!replicaStatus || replicaStatus.ok !== 1 || !Array.isArray(replicaStatus.members)) {
      emit("ERROR", "Unable to enumerate replica-set members with replSetGetStatus.", {
        topology: "replica_set",
        replicaSet: hello.setName,
        commandResult: replicaStatus || null
      });
      return;
    }

    const isArbiter = (member) => member && (member.state === 7 || String(member.stateStr || "").toUpperCase() === "ARBITER");
    arbitersExcluded = replicaStatus.members.filter(isArbiter).length;
    members = replicaStatus.members.filter((member) =>
      member && member.name && !isArbiter(member) && member.state !== 10 &&
      String(member.stateStr || "").toUpperCase() !== "REMOVED"
    );
    if (members.length === 0) {
      emit("ERROR", "No data-bearing replica-set members were found.", {
        topology: "replica_set",
        replicaSet: hello.setName,
        membersReported: replicaStatus.members.length
      });
      return;
    }
  }

  const nodeResults = [];
  let lowMemoryCount = 0;
  let highCPUUserCount = 0;
  let highCPUIOWaitCount = 0;
  let highDiskQueueCount = 0;
  let highWTCacheFillCount = 0;
  let highWTCacheDirtyLeafFillCount = 0;
  let unavailableCount = 0;
  let unavailableMetricGroups = 0;

  for (const member of members) {
    let memberConnection;
    try {
      if (isSharded) {
        let primary = null;
        let discoveryError = "No shard member reported a primary.";
        const discoveryAttempts = [];
        const candidates = Array.from(new Set(member.seeds));
        for (const seed of candidates) {
          let discoveryConnection;
          try {
            discoveryConnection = new Mongo(makeDirectURI(DEST_URI, seed, member.replicaSet, true));
            const shardHello = discoveryConnection.getDB("admin").runCommand({ hello: 1 });
            if (shardHello && shardHello.ok === 1 && shardHello.setName === member.replicaSet && shardHello.msg !== "isdbgrid") {
              discoveryAttempts.push({
                endpoint: seed,
                me: shardHello.me || null,
                setName: shardHello.setName,
                isWritablePrimary: shardHello.isWritablePrimary === true,
                reportedPrimary: shardHello.primary || null
              });
              if (shardHello.isWritablePrimary === true) {
                primary = shardHello.me || shardHello.primary || seed;
                memberConnection = discoveryConnection;
                break;
              }
              discoveryError = `Endpoint for ${seed} is not primary; reported primary is ${shardHello.primary || "unknown"}.`;
              if (shardHello.primary && !candidates.includes(shardHello.primary)) candidates.push(shardHello.primary);
            } else if (shardHello && shardHello.ok === 1) {
              discoveryError = `Endpoint for ${seed} reached ${shardHello.me || "an unknown server"} in replica set ${shardHello.setName || "unknown"}; expected ${member.replicaSet}.`;
              discoveryAttempts.push({
                endpoint: seed,
                me: shardHello.me || null,
                setName: shardHello.setName || null,
                isWritablePrimary: shardHello.isWritablePrimary === true,
                error: discoveryError
              });
            }
          } catch (error) {
            discoveryError = errorText(error);
            discoveryAttempts.push({ endpoint: seed, error: discoveryError });
          } finally {
            if (discoveryConnection && discoveryConnection !== memberConnection && typeof discoveryConnection.close === "function") discoveryConnection.close();
          }
        }
        if (!primary) {
          nodeResults.push(unavailableMember(member, "Unable to discover shard primary: " + discoveryError, {
            discoveryAttempts: discoveryAttempts
          }));
          unavailableCount++;
          continue;
        }
        member.name = primary;
        member.stateStr = "PRIMARY";
      }
      if (!memberConnection) {
        const uri = makeDirectURI(DEST_URI, member.name, hello.setName);
        memberConnection = new Mongo(uri);
      }
      const admin = memberConnection.getDB("admin");
      const memberHello = admin.runCommand({ hello: 1 });
      if (!memberHello || memberHello.ok !== 1 || memberHello.msg === "isdbgrid" || memberHello.isdbgrid === true) {
        nodeResults.push(unavailableMember(member, "Direct connection did not reach a replica-set mongod member."));
        unavailableCount++;
        continue;
      }

      if (isSharded && (memberHello.setName !== member.replicaSet || memberHello.isWritablePrimary !== true)) {
        nodeResults.push(unavailableMember(member, "Discovered shard primary is no longer primary or belongs to a different replica set."));
        unavailableCount++;
        continue;
      }
      if (isSharded) member.name = memberHello.me || memberHello.primary || member.name;

      const sampleStartedAt = Date.now();
      const initialDiagnosticResult = admin.runCommand({ getDiagnosticData: 1 });
      if (!initialDiagnosticResult || initialDiagnosticResult.ok !== 1 || !initialDiagnosticResult.data) {
        nodeResults.push(unavailableMember(member, "getDiagnosticData did not return diagnostic data."));
        unavailableCount++;
        continue;
      }

      sleep(CPU_SAMPLE_INTERVAL_MS);
      const diagnosticResult = admin.runCommand({ getDiagnosticData: 1 });
      if (!diagnosticResult || diagnosticResult.ok !== 1 || !diagnosticResult.data) {
        nodeResults.push(unavailableMember(member, "getDiagnosticData did not return diagnostic data."));
        unavailableCount++;
        continue;
      }
      const sampleElapsedMs = Date.now() - sampleStartedAt;
      if (isSharded) {
        const finalHello = admin.runCommand({ hello: 1 });
        if (!finalHello || finalHello.ok !== 1 || finalHello.setName !== member.replicaSet || finalHello.isWritablePrimary !== true ||
          (finalHello.me || finalHello.primary || member.name) !== member.name ||
            String(finalHello.electionId || "") !== String(memberHello.electionId || "")) {
          nodeResults.push(unavailableMember(member, "Shard primary changed during diagnostic sampling; rerun the check."));
          unavailableCount++;
          continue;
        }
      }

      const initialDiagnosticData = normalizeDiagnosticData(initialDiagnosticResult.data);
      const diagnosticData = normalizeDiagnosticData(diagnosticResult.data);
      const serverStatus = diagnosticData.serverStatus || {};
      const version = String(serverStatus.version || "unknown");
      const wtCache = serverStatus.wiredTiger && serverStatus.wiredTiger.cache
        ? serverStatus.wiredTiger.cache
        : {};
      const wtCacheBytes = numberValue(wtCache["bytes currently in the cache"]);
      const wtCacheMaximumBytes = numberValue(wtCache["maximum bytes configured"]);
      const wtCacheDirtyLeafBytes = numberValue(wtCache["tracked dirty leaf page bytes in the cache"]);
      const wtCacheFillRatioPercent = cacheFillRatioPercent(wtCacheBytes, wtCacheMaximumBytes);
      const wtCacheDirtyLeafFillRatioPercent = cacheFillRatioPercent(wtCacheDirtyLeafBytes, wtCacheMaximumBytes);
      const systemMemory = diagnosticData.systemMetrics && diagnosticData.systemMetrics.memory
        ? diagnosticData.systemMetrics.memory
        : {};
      const systemMemoryAvailableKB = numberValue(systemMemory.MemAvailable_kb);
      const systemMemoryTotalKB = numberValue(systemMemory.MemTotal_kb);
      const systemMemoryFreeKB = numberValue(systemMemory.MemFree_kb);
      if (systemMemoryAvailableKB === null || systemMemoryAvailableKB < 0 ||
          systemMemoryTotalKB === null || systemMemoryTotalKB <= 0) {
        const missing = [];
        if (systemMemoryAvailableKB === null || systemMemoryAvailableKB < 0) missing.push(diagnosticData.systemMetricsPath + ".memory.MemAvailable_kb");
        if (systemMemoryTotalKB === null || systemMemoryTotalKB <= 0) missing.push(diagnosticData.systemMetricsPath + ".memory.MemTotal_kb");
        nodeResults.push({
          ...unavailableMember(member, "Required diagnostic memory field(s) unavailable: " + missing.join(", ")),
          serverVersion: version
        });
        unavailableCount++;
        continue;
      }

      const systemMemoryTotalBytes = systemMemoryTotalKB * KIB;
      const systemMemoryAvailableBytes = systemMemoryAvailableKB * KIB;
      const systemMemoryFreeBytes = systemMemoryFreeKB === null ? null : systemMemoryFreeKB * KIB;
      const availablePercent = (systemMemoryAvailableKB / systemMemoryTotalKB) * 100;
      const utilizationPercent = 100 - availablePercent;
      const tcmalloc = serverStatus.tcmalloc || {};
      const tcmallocStats = tcmalloc.tcmalloc || {};
      const pageheapFreeBytes = numberValue(tcmallocStats.pageheap_free_bytes);
      const ssMemoryFragmentationRatio = pageheapFreeBytes === null
        ? null
        : (100 * pageheapFreeBytes) / systemMemoryTotalBytes;
      const initialCPU = initialDiagnosticData.systemMetrics && initialDiagnosticData.systemMetrics.cpu
        ? initialDiagnosticData.systemMetrics.cpu
        : {};
      const currentCPU = diagnosticData.systemMetrics && diagnosticData.systemMetrics.cpu
        ? diagnosticData.systemMetrics.cpu
        : {};
      const cpuPercent = cpuPercentages(initialCPU, currentCPU);
      const systemCPUUserPercent = cpuPercent.user;
      const systemCPUIOWaitPercent = cpuPercent.iowait;
      const initialDisks = initialDiagnosticData.systemMetrics && initialDiagnosticData.systemMetrics.disks
        ? initialDiagnosticData.systemMetrics.disks
        : {};
      const currentDisks = diagnosticData.systemMetrics && diagnosticData.systemMetrics.disks
        ? diagnosticData.systemMetrics.disks
        : {};
      const diskQueues = diskAverageQueueLengths(initialDisks, currentDisks, sampleElapsedMs);
      const warnings = [];
      if (systemCPUUserPercent === null || systemCPUIOWaitPercent === null) {
        warnings.push("system CPU counters unavailable");
        unavailableMetricGroups++;
      }
      if (diskQueues.length === 0 || diskQueues.some((diskQueue) => diskQueue.averageQueueLength === null)) {
        warnings.push("disk queue counters unavailable");
        unavailableMetricGroups++;
      }
      if (wtCacheFillRatioPercent === null) {
        warnings.push("WiredTiger cache fill metric unavailable");
        unavailableMetricGroups++;
      }
      if (wtCacheDirtyLeafFillRatioPercent === null) {
        warnings.push("WiredTiger dirty leaf cache metric unavailable");
        unavailableMetricGroups++;
      }
      if (availablePercent < MIN_FREE_MEMORY_PERCENT) {
        lowMemoryCount++;
        warnings.push("low system memory available");
      }
      if (systemCPUUserPercent !== null && systemCPUUserPercent > MAX_SYSTEM_CPU_USER_PERCENT) {
        highCPUUserCount++;
        warnings.push("high system CPU user");
      }
      if (systemCPUIOWaitPercent !== null && systemCPUIOWaitPercent > MAX_SYSTEM_CPU_IOWAIT_PERCENT) {
        highCPUIOWaitCount++;
        warnings.push("high system CPU iowait");
      }
      for (const diskQueue of diskQueues) {
        if (diskQueue.averageQueueLength !== null && diskQueue.averageQueueLength > MAX_DISK_AVERAGE_QUEUE_LENGTH) {
          highDiskQueueCount++;
          warnings.push(`high average disk queue length on ${diskQueue.device}`);
        }
      }
      if (wtCacheFillRatioPercent !== null && wtCacheFillRatioPercent > MAX_WT_CACHE_FILL_RATIO_PERCENT) {
        highWTCacheFillCount++;
        warnings.push("high WiredTiger cache fill ratio");
      }
      if (wtCacheDirtyLeafFillRatioPercent !== null && wtCacheDirtyLeafFillRatioPercent > MAX_WT_CACHE_DIRTY_LEAF_FILL_RATIO_PERCENT) {
        highWTCacheDirtyLeafFillCount++;
        warnings.push("high WiredTiger dirty leaf cache fill ratio");
      }
      const band = warnings.length > 0 ? "WARN" : "OK";

      nodeResults.push({
        host: member.name,
        ...(isSharded ? { shard: member.shard, replicaSet: member.replicaSet } : {}),
        state: member.stateStr || "UNKNOWN",
        status: band,
        serverVersion: version,
        systemMemoryTotalMB: systemMemoryTotalKB / KIB,
        systemMemoryFreeMB: systemMemoryFreeKB === null ? null : systemMemoryFreeKB / KIB,
        systemMemoryAvailableMB: systemMemoryAvailableKB / KIB,
        systemMemoryAvailablePercent: Number(availablePercent.toFixed(2)),
        systemMemoryUtilizationPercent: Number(utilizationPercent.toFixed(2)),
        pageheapFreeMB: pageheapFreeBytes === null ? null : pageheapFreeBytes / (KIB * KIB),
        systemCPUUserPercent: systemCPUUserPercent === null ? null : Number(systemCPUUserPercent.toFixed(2)),
        systemCPUIOWaitPercent: systemCPUIOWaitPercent === null ? null : Number(systemCPUIOWaitPercent.toFixed(2)),
        diskAverageQueueLengths: diskQueues,
        ssWTCacheFillRatioPercent: wtCacheFillRatioPercent === null ? null : Number(wtCacheFillRatioPercent.toFixed(2)),
        ssWTCacheDirtyLeafFillRatioPercent: wtCacheDirtyLeafFillRatioPercent === null ? null : Number(wtCacheDirtyLeafFillRatioPercent.toFixed(2)),
        warnings: warnings,
        ssMemoryFragmentationRatio: ssMemoryFragmentationRatio === null ? null : Number(ssMemoryFragmentationRatio.toFixed(4)),
        memoryMetricSource: "getDiagnosticData.data." + diagnosticData.systemMetricsPath + ".memory",
        fragmentationFormula: `100 * serverStatus.tcmalloc.tcmalloc.pageheap_free_bytes / (${diagnosticData.systemMetricsPath}.memory.MemTotal_kb * 1024)`
      });
    } catch (error) {
      nodeResults.push(unavailableMember(member, "Direct member inspection failed: " + errorText(error)));
      unavailableCount++;
    } finally {
      if (isSharded && memberConnection && typeof memberConnection.close === "function") memberConnection.close();
    }
  }

  function memberWarningSummary(member) {
    const measurements = {
      "low system memory available": `${member.systemMemoryAvailablePercent}%`,
      "high system CPU user": `${member.systemCPUUserPercent}%`,
      "high system CPU iowait": `${member.systemCPUIOWaitPercent}%`,
      "high WiredTiger cache fill ratio": `${member.ssWTCacheFillRatioPercent}%`,
      "high WiredTiger dirty leaf cache fill ratio": `${member.ssWTCacheDirtyLeafFillRatioPercent}%`
    };
    for (const disk of member.diskAverageQueueLengths || []) {
      measurements[`high average disk queue length on ${disk.device}`] = String(disk.averageQueueLength);
    }
    const details = (member.warnings || []).map(warning =>
      Object.prototype.hasOwnProperty.call(measurements, warning)
        ? `${warning} (${measurements[warning]})`
        : warning
    );
    if (member.error) details.push(String(member.error).replace(/\s+/g, " "));
    const identity = [member.state];
    if (member.shard !== undefined) identity.push(`shard=${member.shard}`);
    if (member.replicaSet !== undefined) identity.push(`replicaSet=${member.replicaSet}`);
    return `${member.host} (${identity.join(", ")}): ${details.join(", ")}`;
  }

  let message;
  let status;
  const thresholdWarnings = [];
  if (lowMemoryCount > 0) thresholdWarnings.push(`system memory available is below 10% on ${lowMemoryCount} data-bearing member(s)`);
  if (highCPUUserCount > 0) thresholdWarnings.push(`system CPU user exceeds 75% on ${highCPUUserCount} data-bearing member(s)`);
  if (highCPUIOWaitCount > 0) thresholdWarnings.push(`system CPU iowait exceeds 5% on ${highCPUIOWaitCount} data-bearing member(s)`);
  if (highDiskQueueCount > 0) thresholdWarnings.push(`average disk queue length exceeds 10 on ${highDiskQueueCount} disk(s)`);
  if (highWTCacheFillCount > 0) thresholdWarnings.push(`WiredTiger cache fill ratio exceeds 85% on ${highWTCacheFillCount} data-bearing member(s)`);
  if (highWTCacheDirtyLeafFillCount > 0) thresholdWarnings.push(`WiredTiger dirty leaf cache fill ratio exceeds 5% on ${highWTCacheDirtyLeafFillCount} data-bearing member(s)`);
  if (unavailableCount > 0) {
    thresholdWarnings.push(`${isSharded ? "Shard primary" : "Memory"} analysis was incomplete on ${unavailableCount} data-bearing member(s)`);
  }
  if (unavailableMetricGroups > 0) {
    thresholdWarnings.push(`${unavailableMetricGroups} optional metric group(s) unavailable across data-bearing member(s)`);
  }
  if (thresholdWarnings.length > 0) {
    status = "WARN";
    message = thresholdWarnings.join("; ") + ".";
    const affectedMembers = nodeResults.filter(member => member.status === "WARN" || member.status === "UNAVAILABLE");
    message += " Affected members: " + affectedMembers.map(memberWarningSummary).join("; ") + ".";
  } else {
    status = "OK";
    message = `All memory, CPU, disk queue, and WiredTiger cache thresholds are within limits on all ${members.length} data-bearing member(s).`;
  }

  emit(status, message, {
    topology: isSharded ? "sharded" : "replica_set",
    ...(isSharded ? { scope: "shard_primaries", shardsReported: members.length } : { replicaSet: hello.setName }),
    thresholds: {
      minimumFreeMemoryPercent: MIN_FREE_MEMORY_PERCENT,
      maximumSystemCPUUserPercent: MAX_SYSTEM_CPU_USER_PERCENT,
      maximumSystemCPUIOWaitPercent: MAX_SYSTEM_CPU_IOWAIT_PERCENT,
      maximumDiskAverageQueueLength: MAX_DISK_AVERAGE_QUEUE_LENGTH,
      maximumWTCacheFillRatioPercent: MAX_WT_CACHE_FILL_RATIO_PERCENT,
      maximumWTCacheDirtyLeafFillRatioPercent: MAX_WT_CACHE_DIRTY_LEAF_FILL_RATIO_PERCENT,
      cpuSampleIntervalMs: CPU_SAMPLE_INTERVAL_MS
    },
    dataBearingMembers: members.length,
    arbitersExcluded: arbitersExcluded,
    lowMemoryMembers: lowMemoryCount,
    highCPUUserMembers: highCPUUserCount,
    highCPUIOWaitMembers: highCPUIOWaitCount,
    highDiskQueueCount: highDiskQueueCount,
    highWTCacheFillMembers: highWTCacheFillCount,
    highWTCacheDirtyLeafFillMembers: highWTCacheDirtyLeafFillCount,
    unavailableMembers: unavailableCount,
    unavailableMetricGroups: unavailableMetricGroups,
    members: nodeResults
  });
})();