// tasks/orphans_check.js
// Runner injects: DEST_URI (required), WARN_THRESHOLD (optional). SOURCE_URI is unused.
// Prints exactly one JSON object on stdout.

(function () {
    "use strict";

function checkOrphansOnDestination() {
    const taskName = "check_orphans_on_destination";

    if (typeof DEST_URI === "undefined" || !DEST_URI) {
        print(JSON.stringify({
            task: taskName,
            status: "ERROR",
            message: "DEST_URI is required but was not provided.",
            data: {}
        }));
        return;
    }

    let warnThreshold = 0.05;
    if (typeof WARN_THRESHOLD !== "undefined") {
        const parsed = parseFloat(WARN_THRESHOLD);
        if (!isNaN(parsed) && parsed > 0 && parsed < 1) {
            warnThreshold = parsed;
        }
    }

    try {
        const conn = new Mongo(DEST_URI);
        const adminDb = conn.getDB("admin");
        adminDb.runCommand({ ping: 1 });

        let hello = null;
        try {
            hello = adminDb.runCommand({ hello: 1 });
        } catch (_) {}
        if (!hello || hello.ok !== 1) {
            try {
                hello = adminDb.runCommand({ isMaster: 1 });
            } catch (_) {}
        }

        const isMongos = !!(hello && (hello.msg === "isdbgrid" || hello.isdbgrid === true));
        if (!isMongos) {
            print(JSON.stringify({
                task: taskName,
                status: "SKIP",
                message: "Destination is not a mongos; orphan-document check skipped.",
                data: { topology: "not_mongos" }
            }));
            return;
        }

        const configDb = conn.getDB("config");

        const collections = configDb.collections.find({ dropped: { $ne: true }, key: { $exists: true } }).toArray()
            .filter(c => c._id && c._id !== "config.system.sessions");

        if (collections.length === 0) {
            print(JSON.stringify({
                task: taskName,
                status: "OK",
                message: "No sharded collections to check.",
                data: {}
            }));
            return;
        }

        const namespaces = collections.map(c => c._id);
        const chunkCountsByNs = {};

        collections.forEach(collInfo => {
            const ns = collInfo._id;
            chunkCountsByNs[ns] = {};
            configDb.chunks.aggregate([
                { $match: { uuid: collInfo.uuid } },
                { $group: { _id: "$shard", nChunks: { $sum: 1 } } }
            ]).forEach(doc => {
                chunkCountsByNs[ns][doc._id] = doc.nChunks;
            });
        });

        let distributionDocs = [];
        try {
            const distRes = adminDb.runCommand({
                aggregate: 1,
                pipeline: [
                    { $shardedDataDistribution: {} },
                    { $match: { ns: { $in: namespaces } } }
                ],
                cursor: {}
            });

            if (!distRes || distRes.ok !== 1) {
                const distErrMsg = distRes && (distRes.errmsg || distRes.codeName || String(distRes.code) || String(distRes));
                const unsupportedDistStage = /shardedDataDistribution|unrecognized pipeline stage|not supported|CommandNotFound|no such command|FailedToParse/i
                    .test(String(distErrMsg));

                if (unsupportedDistStage) {
                    print(JSON.stringify({
                        task: taskName,
                        status: "SKIP",
                        message: "$shardedDataDistribution is not supported in this environment; orphan-document check skipped.",
                        data: { reason: "unsupported_sharded_data_distribution" }
                    }));
                    return;
                }

                throw new Error(distErrMsg || "Failed to run aggregate command for $shardedDataDistribution.");
            }

            distributionDocs = distRes.cursor && Array.isArray(distRes.cursor.firstBatch)
                ? distRes.cursor.firstBatch.slice()
                : [];

            let cursorId = distRes.cursor ? distRes.cursor.id : 0;
            while (cursorId && String(cursorId) !== "0") {
                const moreRes = adminDb.runCommand({
                    getMore: cursorId,
                    collection: "$cmd.aggregate"
                });

                if (!moreRes || moreRes.ok !== 1) {
                    const moreErrMsg = moreRes && (moreRes.errmsg || moreRes.codeName || String(moreRes.code) || String(moreRes));
                    throw new Error(moreErrMsg || "Failed to drain aggregate cursor for $shardedDataDistribution.");
                }

                const nextBatch = moreRes.cursor && Array.isArray(moreRes.cursor.nextBatch)
                    ? moreRes.cursor.nextBatch
                    : [];
                distributionDocs = distributionDocs.concat(nextBatch);
                cursorId = moreRes.cursor ? moreRes.cursor.id : 0;
            }
        } catch (distErr) {
            const distErrText = distErr && distErr.message ? distErr.message : String(distErr);
            const unsupportedDistStage = /shardedDataDistribution|unrecognized pipeline stage|not supported|CommandNotFound|no such command|FailedToParse/i
                .test(distErrText);

            if (unsupportedDistStage) {
                print(JSON.stringify({
                    task: taskName,
                    status: "SKIP",
                    message: "$shardedDataDistribution is not supported in this environment; orphan-document check skipped.",
                    data: { reason: "unsupported_sharded_data_distribution" }
                }));
                return;
            }

            throw distErr;
        }

        const distributionByNs = {};
        distributionDocs.forEach(doc => {
            distributionByNs[doc.ns] = doc;
        });

        const report = {};
        let warnFlag = false;

        collections.forEach(collInfo => {
            const ns = collInfo._id;
            const distDoc = distributionByNs[ns];
            const chunkCounts = chunkCountsByNs[ns] || {};
            const shardBreakdown = {};
            const shardNames = new Set(Object.keys(chunkCounts));

            if (distDoc && Array.isArray(distDoc.shards)) {
                distDoc.shards.forEach(shard => shardNames.add(shard.shardName));
            }

            let totalOrphanDocs = 0;
            let totalPhysicalDocs = 0;

            Array.from(shardNames).sort().forEach(shardName => {
                const shardDist = distDoc && Array.isArray(distDoc.shards)
                    ? distDoc.shards.find(s => s.shardName === shardName)
                    : null;

                const orphanDocs = shardDist ? (shardDist.numOrphanedDocs || 0) : 0;
                const ownedDocs = shardDist ? (shardDist.numOwnedDocuments || 0) : 0;
                const totalDocs = orphanDocs + ownedDocs;
                const orphanPercent = totalDocs > 0
                    ? ((orphanDocs / totalDocs) * 100).toFixed(2)
                    : "0.00";

                totalOrphanDocs += orphanDocs;
                totalPhysicalDocs += totalDocs;

                shardBreakdown[shardName] = {
                    chunks: chunkCounts[shardName] || 0,
                    orphanDocs: orphanDocs,
                    orphanPercent: orphanPercent,
                    orphanedSizeBytes: shardDist ? (shardDist.orphanedSizeBytes || 0) : 0,
                    ownedDocs: ownedDocs,
                    ownedSizeBytes: shardDist ? (shardDist.ownedSizeBytes || 0) : 0,
                    totalDocs: totalDocs
                };

                if (totalDocs > 0 && (orphanDocs / totalDocs) > warnThreshold) {
                    warnFlag = true;
                }
            });

            report[ns] = {
                mongos: {
                    note: "Checked via $shardedDataDistribution on admin DB",
                    numOrphanedDocs: totalOrphanDocs,
                    totalDocs: totalPhysicalDocs
                },
                shardBreakdown: shardBreakdown
            };
        });

        const finalStatus = warnFlag ? "WARN" : "OK";
        const finalMessage = warnFlag
            ? `WARNING: One or more collections have orphan documents on one or more shards above the configured reporting threshold of ${(warnThreshold * 100).toFixed(0)}%. Per-shard orphan percentages may remain at 100% until cleanup completes.`
            : `All shards are within the ${(warnThreshold * 100).toFixed(0)}% orphan threshold.`;

        print(JSON.stringify({
            task: taskName,
            status: finalStatus,
            message: finalMessage,
            data: report
        }));
    } catch (connErr) {
        print(JSON.stringify({
            task: taskName,
            status: "ERROR",
            message: "Failed to connect or execute against DEST_URI: " + (connErr && connErr.message ? connErr.message : String(connErr)),
            data: {}
        }));
    }
}

checkOrphansOnDestination();
})();
