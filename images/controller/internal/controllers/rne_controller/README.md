# rne_controller

This controller owns the status and cancellation finalizer of `ReplicatedNodeEviction` (`rne`):
the request to take a live node out of service for good.

## Purpose

An `rne` is named after the node it evicts (`metadata.name == spec.nodeName`, enforced by CEL),
so a node has at most one request. The controller reports how far the eviction has got: how many
data and voting replicas are still on the node, on how many volumes, which moves are blocked
and why, and whether the node is already evicted. Events record the start, completion and new
volume blockers.

This controller reports progress. `rsp_controller` excludes the requested node from new data
and voting placements, and `rv_controller` drives Diskful moves. The finalizer clears persisted
move markers when the operator deletes the request.

## Interactions

| Direction | Resource/Controller | Relationship |
|-----------|---------------------|--------------|
| ← input | ReplicatedNodeEviction | The request: `spec.nodeName` |
| ← input | ReplicatedVolumeReplica | Replicas on the node (index `spec.nodeName`) |
| ← input | ReplicatedVolume | `spec.maintenance`, `status.evictionMoves`, `status.evictionBlockers`, `SatisfyEligibleNodes`, datamesh members; read once per distinct counted volume through the cached client |
| ← input | ReplicatedStoragePool | The RV configuration's pool, read once per pool through the cache to explain exclusion without an RV handoff; `status.eligibleNodes[].Evicting`, listed by node index during cancellation |
| ← input | LVMLogicalVolume | Volume-labelled backing LLVs indexed by `status.nodeName`, read only after the counted replicas are gone |
| → output | ReplicatedNodeEviction metadata | Cancellation finalizer |
| → output | ReplicatedVolume status | During cancellation only: remove `evictionMoves` for the request node |
| → output | ReplicatedNodeEviction status | `phase`, sticky `reason`, `startedAt`, `completedAt`, `replicas`, `volumes`, `blockedVolumes`, conditions `Completed` and `Blocked` |
| → output | Events on ReplicatedNodeEviction | Start, completion and volume blocking transitions after a successful status patch |

## Algorithm

A replica keeps the node from being evicted while it **holds data or a vote** there:

```
holdsDataOrVote = spec.type != Access OR status.backingVolume != nil
```

Diskful, ShadowDiskful and TieBreaker replicas count. An Access replica counts only while it
still keeps a backing volume: a replica demoted from Diskful gets its `spec.type` flipped before
its LLV is torn down. An Access replica without a backing volume does not prevent `Completed`,
even while a pod uses it. A data or voting replica being deleted counts until the object is gone,
because its DRBD resource and LLV are still being torn down in ordinary deletion.

`rvr_controller.reconcileMetadata` retains the RVR finalizer while the DRBDResource exists, and
while any LLV exists during ordinary deletion, which is how an unattached evictee leaves.
Evacuation is different: the RVR can disappear while its LLV remains Terminating with the
sds-node-configurator finalizer. That finalizer keeps the backing LV until cleanup on the
returning node. Therefore, after the last counted RVR is gone, this controller also waits for
volume-labelled LLVs on `status.nodeName` to disappear.
The SNC API defines that field as the node where the LV resides; no owner/RVR lookup is needed.

This answers "is the node clean yet", not "which replica to move": it also counts replicas that
are already leaving. Completion additionally waits for backing storage cleanup:

| Data or voting replicas / volume-labelled LLVs on the node | `phase` | Condition `Completed` |
|----------------------|---------|-----------------------|
| No counted RVR and no backing LLV | `Completed` | `True`, reason `NodeEvicted` |
| Some counted RVRs | `InProgress` | `False`, reason `InProgress` |
| No counted RVR, but backing LLVs remain | `InProgress` | `False`, reason `InProgress`; waiting for deletion of N backing volume(s) |

- `replicas.remaining` is the number of such replicas, `volumes.remaining` the number of
  distinct volumes they belong to.
- `startedAt` and `replicas.initial` are set on the first pass and never change afterwards.
- `status.reason=HandedOffToEvacuation` is set when any counted replica is handed off, including
  one beyond the ten displayed blockers. It is sticky: recovery, a changed blocker or completion
  never clears it. There are no other non-empty values.
- LLV waiting does not change the replica or volume counters; they can all be zero while the
  phase is `InProgress`. The message lists sorted LLV names, at most ten followed by `...`.
  Unlabelled LLVs and LLVs on other nodes do not block; LLVs are not read while counted RVRs remain.
- `completedAt` is set when the phase becomes `Completed`. If counted replicas or backing LLVs
  come back on the node, the phase returns to `InProgress` and `completedAt` is cleared.
- `replicas.inProgress` counts the above RVRs named by `replicaName` in their own RV's
  `status.evictionMoves`, with the same `nodeName`, **excluding blocked volumes**. A terminating
  RVR still counts; a marker for another node or volume does not. Missing RV means no move in
  progress. `inProgress` and `blocked` never overlap.
- `replicas.blocked` counts all data and voting replicas whose volumes are blocked, without a
  display limit. A volume has one replica on a node.
- `blockedVolumes` contains `{volume, replica, reason, message}` for the first ten blocked
  volumes sorted by volume name. `replica` is the RVR on the evicted node. An empty list is nil
  and omitted from JSON. Messages are limited to 1024 bytes at a rune boundary, ending in `...`
  when truncated, using `v1alpha1.TruncateEvictionMessage` for both status and event notes.
- A completed request stays until the operator deletes it.

`Pending` is the phase of a request the controller has not processed yet; the controller itself
never writes it.

## Blocker classification

The RV owns the convergence verdict. This controller does not rerun placement, convergence or
safety guards. For each counted replica, the first matching row wins:

| Observation | Block reason | Message |
|-------------|--------------|---------|
| RV absent or deleting | None | — |
| `rv.IsUnderMaintenance()` | `UnderMaintenance` | Names `spec.maintenance` and says the replica will move when maintenance is cleared |
| `rv.status.evictionBlockers` has an entry whose `replicaName` equals this RVR's name | Copy that entry's `reason` | Copy its `message`; for `WaitingForPodToLeave`, prepend sorted consumer pod names when available |
| No matching RV entry, and the replica node is absent from the existing pool's `status.eligibleNodes` | `GuardBlocked` | Names the node and pool, explains that RV has not handed the replica to evacuation and its prerequisites (RSC with RollingRepair, Node absent or NotReady beyond grace), and asks the operator to return the node to the pool or resolve the conflict manually; appends `SatisfyEligibleNodes.message` when present |
| No matching entry | None | A matching move marker counts as in progress |

Maintenance precedes the RV entries because the RV controller freezes convergence reports
while paused. `HandedOffToEvacuation` is copied only from the matching RV entry, regardless
of the current placement condition or pool eligibility. RV publishes it for actual evacuees
and evacuated replicas whose RVR still exists. A terminating RVR counts and follows the same
rule. See [handoff eligibility](../rv_controller/README.md#handoff-to-evacuation-and-cancellation).
Pool exclusion alone is a blockage: Manual strategy, no RSC, and a Ready or within-grace node
do not initiate automatic evacuation. The fallback can also appear briefly before RV publishes
its handoff. It sets `Blocked=True` and does not set `status.reason`, so the usual blockage alert
can fire. A missing RSP does not establish exclusion. RSP reads, including NotFound, are cached
once per pool per pass.

`rv_controller` owns the typed reasons and per-evictee details in
`rv.status.evictionBlockers`, written with `SatisfyEligibleNodes`. Each replica is classified
once per pass. The controller reads each volume and pool once, but does not list the volume's
RVRs or RVAs or infer blockers from scheduler conditions, attachment or access mode. Two
requests for different evictees in the same volume therefore copy their own entries. Only
`UnderMaintenance` and the fallback `GuardBlocked` for pool exclusion are decided here.
The controller does not read Node or RSC objects to infer a handoff.

Only volumes classified as `WaitingForPodToLeave` look up live pod consumers, matching
explicit PVC references or generic ephemeral claims through the PV's `claimRef`.
PV and pod reads bypass the manager's agent-only pod cache: each volume gets its PV by name,
while all volumes share one lazy, all-namespace Pod List for the evicted node per reconcile
pass (`spec.nodeName`, `resourceVersion=0` permits the API server's watch cache).
Sorted pod names enrich the blocker message; if no consumer is found, the RV message remains.

`Blocked` is published on the first pass, including for a completed request:

- No blocked volumes or handoffs: `False/NotBlocked`, empty message.
- Only `HandedOffToEvacuation` entries: `False/HandedOffToEvacuation`, for example
  `2 volume(s) handed off to evacuation`.
- Other blocked volumes: `True`, reason equal to their common block reason or `Multiple` if
  different, considering only those other blockers. Reasons are in alphabetical order, for
  example `3 volume(s) blocked: GuardBlocked: 1, NoEligibleNode: 2`. If handoffs also exist,
  append `; N volume(s) handed off to evacuation`.

Both counts include **all** entries, including those beyond the ten displayed volumes.
Handoffs stay in `blockedVolumes` and `replicas.blocked`, never in `replicas.inProgress`, and
still emit `VolumeBlocked`. They do not make `Blocked=True`: planned eviction is no longer
waiting for operator action on these volumes; evacuation owns their progress.

## Events

Events are recorded on the cluster-scoped `rne`, using action `Evict`, only after a successful
status patch. An unchanged status produces neither a patch nor events; a failed patch emits
nothing and can be retried. A nil recorder disables events.

| Type / reason | Trigger | Note |
|---------------|---------|------|
| Normal / `EvictionStarted` | The patch base has no `startedAt` | Initial replicas and volume count, evicted node |
| Normal / `EvictionCompleted` | Phase changes to `Completed` after backing LLVs are gone | No data or voting replicas remain on the node |
| Warning / `VolumeBlocked` | A displayed volume was absent from the old list or its reason changed | Volume, replica, reason and message |

A change to the block message alone does not repeat the warning. A volume beyond the first ten
gets `VolumeBlocked` only when it enters the displayed list. An empty node produces both start
and completion events on its first successful pass. Event notes, including their identity prefix,
are bounded to 1024 UTF-8 bytes with `...` at a rune boundary.

## Metrics and alert

The current metrics collector in `internal/metrics` publishes these gauges on the leader from
the cached `rne` status at scrape time. Series disappear with the object, without separate cleanup.
Both metrics omit deleting requests because cancellation freezes their status.

| Metric | Labels | Value |
|--------|--------|-------|
| `sds_node_eviction_replicas` | `node=spec.nodeName`, `state` | `status.replicas.remaining`, `.inProgress` or `.blocked` for the corresponding state |
| `sds_node_eviction_blocked_oldest_timestamp_seconds` | `node=spec.nodeName` | Unix seconds of the `Blocked` condition's `lastTransitionTime`, only while it is `True` |

`remaining` counts all data or voting replicas still on the node. `inProgress` and `blocked` are
disjoint subsets of that count. A request without `status.replicas` produces no replica series;
a `Completed` request keeps all three zero series until deleted.

The timestamp marks the start of a continuous `Blocked=True` period. Changing the reason or
the set of blocked volumes keeps the value, so it may predate the
oldest current blockage. `time() - sds_node_eviction_blocked_oldest_timestamp_seconds` gives the
duration of this continuous blockage. An absent or non-True `Blocked` condition produces no series.

[`D8ReplicatedNodeEvictionBlocked`](../../../../../monitoring/prometheus-rules/replicated-node-eviction.yaml)
fires when a node has had at least one blockage and no replica move in progress for 30 minutes.
See [blocker classification](#blocker-classification) for handoff semantics and the rule's
description for evacuation diagnostics, the threshold and its tradeoffs.

For a progress dashboard, show the three counts per node without adding the subsets to `remaining`:

```promql
max by (node, state) (sds_node_eviction_replicas)
```

## Cancellation and finalizer

| Finalizer | Resource | Released when |
|-----------|----------|---------------|
| `sds-replicated-volume.deckhouse.io/rne-controller` | ReplicatedNodeEviction | No pool marks this node `Evicting`, and a separate pass observes no RV markers for the node |

A live request gets the finalizer through a metadata patch with optimistic locking, then its
status is reconciled in the same pass. On deletion, the controller stops writing request status:

1. Without its own finalizer, it does nothing.
2. It lists all RSPs containing the node through `IndexFieldRSPByEligibleNodeName` and waits while
   any entry for that node has `Evicting=true`. `rsp_controller` ignores terminating requests
   and clears the flag. This ordering is retained; `rv_controller` independently ignores the
   flag once it observes the request as deleting or absent.
3. It lists RVs through `IndexFieldRVByEvictionMoveNodeName` (`status.evictionMoves.nodeName`),
   with the default deep copy enabled. It reconciles pointers to the returned list elements,
   computes an independent retained-marker list and assigns it directly, taking a patch
   base immediately before mutation. Each status patch uses an optimistic lock; unrelated markers
   and other status fields are preserved. A conflict requeues the pass and keeps the finalizer.
4. After any marker cleanup it returns `Done`, keeping the finalizer. The RV marker watch maps
   the old object too, so the removal itself wakes a new pass after the cache observes it.
   That pass checks pools and the index again. Only a pass finding no matching volumes releases
   the finalizer, also with an optimistic-lock metadata patch. No polling or explicit requeue
   is needed for successful cleanup; the RSP watch wakes the flag wait.

`Completed` requests use this same path. Once pools clear the flag, no marker means the finalizer
is removed without any RV patch. Finished moves stay finished. This controller never deletes
replicas: `rv_controller` deletes a replacement that has not joined yet, recognizing it by an
annotation rather than by the marker this controller clears. A joined replacement is handled by
ordinary convergence, and P5 may trim either surplus copy, including one on the formerly evicting
node.

For cancellation during handoff, see
[rv_controller's handoff and cancellation rules](../rv_controller/README.md#handoff-to-evacuation-and-cancellation).

The cross-controller late-marker race is closed by `rv_controller`: an RV pass that read
RSP **before** its flag cleared can still write a marker **after** the finalizer's last check,
but the next RV pass removes it when the cached RNE is absent or deleting. RV requires a live
RNE both to retain a marker and to classify a member as an evictee; stale `Evicting=true` alone
cannot restart the move. RNE deletion/deletionTimestamp events wake marked volumes through
`IndexFieldRVByEvictionMoveNodeName`, and RV marker changes wake RV even if the deletion event
arrived before that late write. Cleanup uses the ordinary root RV status patch. The RNE
finalizer and its own marker cleanup remain in place. With a live RNE, markers still survive
loss of the pool flag and protect the replacement during evacuation handoff.

## Reconciliation Structure

```text
Reconcile(name)
├── getRNE                     — not found → Done
├── deleting → reconcileDeletion
│   ├── getRSPsByEligibleNode   — any matching Evicting flag → Done; RSP watch wakes
│   ├── getRVsByEvictionMoveNode — mutable list elements, default deep copy
│   ├── computeTargetEvictionMoves — retain other nodes' markers; assign the independent result
│   ├── patchRVStatus          — optimistic lock; RV watch wakes verification
│   └── patchRNE               — remove finalizer only when no matching markers were found
├── reconcileFinalizer         — add finalizer with optimistic lock if absent
└── reconcileStatus
    ├── getRVRsOnNode           — index spec.nodeName (UnsafeDisableDeepCopy)
    ├── getRV                  — once per distinct counted volume, including NotFound
    ├── getRSPNodeExcluded     — once per configured pool of live, unpaused counted volumes
    ├── computeVolumeBlockReport — once per counted replica; cache its typed blocker
    ├── getPV / getSortedLocalConsumerPodNames — uncached, only WaitingForPodToLeave; one pod list per pass
    ├── computeEvictionProgressReport — counters, classified blockers, Blocked condition, capped list
    ├── getSortedLLVNamesOnNode — only at zero counted RVRs; backing-volume node index
    ├── computeEvictionStatusReport — previous status + progress + explicit time → all status values
    ├── applyEvictionProgress  — write computed values and conditions; clone the blocker list
    ├── computeEvictionEventsReport — compare new status with the patch base
    ├── patchRNEStatus         — one optimistic-lock request, only when status changed
    └── record computed events — only after the patch succeeds
```

## Watches

| Resource | Events | Mapping |
|----------|--------|---------|
| ReplicatedNodeEviction | create; update with a generation change or the start of deletion | itself |
| ReplicatedVolumeReplica | create, delete; update of `spec.nodeName`, `spec.type` or the presence of `status.backingVolume` | `rne` named after `spec.nodeName` (no lookup: a node without a request reconciles to nothing) |
| ReplicatedVolume | create/delete with markers, blockers or an eviction or evacuation condition reason; update on marker, blocker or maintenance changes, or semantic condition changes (status, reason, message, observed generation) where the old or new reason is `EvictionBlocked`, `EvictionInProgress`, `ConflictResolutionBlocked` or `ConflictResolutionInProgress` | Sorted unique union of marker and datamesh member nodes; Update maps both old and new objects |
| ReplicatedStoragePool | create/delete with `Evicting` nodes; update only when `status.eligibleNodesRevision` changes (it covers the `Evicting` flags) | each `Evicting` node; Update maps both old and new objects, so a node that lost the flag is woken too |
| LVMLogicalVolume | create/delete with a volume label and actual node; update when the extracted index key changes | `rne` named after `status.nodeName`; Update maps old and new objects, including label removal |

Member nodes are mapped because maintenance or another layout change can block eviction before
there is a move marker. A node without an `rne` causes a cheap not-found reconcile. Unrelated
RV condition changes and generation changes alone are ignored. Evacuation reason and message
changes keep `blockedVolumes.message` fresh after handoff.

There is no separate RVA watch or watch mapping foreign replacement RVRs back to the evicted
node. A replacement's `Scheduled` change or an evictee attachment makes `rv_controller` refresh
the typed blockers and condition. Either change wakes this controller, which copies the entry
for its own replica. A replica on the evicted node is already covered
by the RVR watch above. Workload pods are not watched: replacing a pod on the node without
changing RVA or RV does not wake `rne`; its displayed name updates on the next reconcile pass.

## RBAC

`templates/controller/rbac-for-us.yaml` places `replicatednodeevictions` in the read + patch
group so the controller can manage its finalizer; `update` is not needed. The shared ClusterRole
already grants patch on `replicatedvolumes/status` and get/list/watch on RSP, RV, RVR, RVA and LLV.
The ClusterRole also grants `get` on `persistentvolumes` and `get,list` on `pods` to name
workload consumers in `WaitingForPodToLeave`. The namespaced agent-pod Role is unchanged.
It grants no `delete` or `deletecollection` on core `nodes`: the operator or platform removes the
Node after completion; this controller never does.
The `d8:{{ .Chart.Name }}:controller:events` Role permits create/patch of `events.k8s.io` in
`default`, where client-go records events for cluster-scoped objects, including `rne`.
