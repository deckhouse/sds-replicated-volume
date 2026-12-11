# rvr_scheduling_controller

This controller schedules `ReplicatedVolumeReplica` (RVR) resources by selecting the best node and LVMVolumeGroup for each unscheduled replica.

## Purpose

The controller reconciles all RVRs belonging to a single `ReplicatedVolume` (RV) in one pass:

1. **Node/LVG selection** — selects node and LVMVolumeGroup (and ThinPool for LVMThin) for unscheduled Diskful and TieBreaker replicas
2. **Topology-aware placement** — Zonal (sticky zone), TransZonal (round-robin across zones), or Ignored (no zone constraints)
3. **Extender integration** — calls the scheduler-extender for Diskful capacity scoring (`FilterAndScore`) and reservation confirmation (`NarrowReservation`)
4. **Condition management** — sets the `Scheduled` condition on RVRs to report scheduling outcome
5. **Access replica handling** — removes stale `Scheduled` conditions from Access replicas (Access replicas are not scheduled by this controller)

## Interactions

| Direction | Resource/Controller | Relationship |
|-----------|---------------------|--------------|
| ← input | ReplicatedVolume | Reads configuration (topology, FTT, GMDR, volumeAccess, replicatedStoragePoolName), reservation annotation, volume size |
| ← input | ReplicatedVolumeAttachment | Lists RVAs for the RV to determine attach-to nodes (via `getIntendedAttachments`) |
| ← input | ReplicatedStoragePool | Reads eligible nodes (with node/LVG readiness and zone info), pool type |
| ← input | ReplicatedVolumeReplica | Reads spec (type, nodeName, LVG), classifies by type/scheduling state/deletion |
| → manages | ReplicatedVolumeReplica | Patches spec (NodeName, LVMVolumeGroupName, LVMVolumeGroupThinPoolName) and status (Scheduled condition) |
| ↔ external | scheduler-extender | FilterAndScore (capacity scoring) + NarrowReservation (reservation confirmation) |

## Algorithm

The controller is triggered by RV name (primary resource) and reconciles all RVRs for that RV:

```
load RV, RVRs (sorted by ID), RSP

Guard 1: RV not found → WaitingForReplicatedVolume on all RVRs → Done
Guard 2: RV has no configuration → WaitingForReplicatedVolume on all RVRs → Done
Guard 3: RSP not found → WaitingForReplicatedVolume on all RVRs → Done

getIntendedAttachments (list RVAs → sorted unique node names)
build schedulingContext (classify RVRs, compute zones, eligible nodes, occupied nodes, attachToNodes)

if Access replicas exist:
    remove Scheduled condition from Access RVRs

if Scheduled replicas exist:
    set Scheduled=True on already-scheduled RVRs

if all non-Access replicas are scheduled → Done

if some replica has no node at all:
    reconcileNodeLoad → NodeLoad: node → replicas already on it
        (one indexed read per eligible node; skipped when every replica left is
        back only for its LVG, since it is narrowed to the node it sits on)

compute unscheduled = All - Scheduled
    (deleting RVRs are not excluded: the scheduler places replicas, it does not
    decide whether they are needed; unnecessary ones disappear on their own)

Phase 2: for each unscheduled Diskful (in ID order):
    build per-RVR pipeline → filter → score via extender → SelectBest
    NarrowReservation on best candidate
    patch RVR spec + set Scheduled condition
    update schedulingContext (occupied nodes, zone counts)

Phase 3: for each unscheduled TieBreaker (in ID order):
    build per-RVR pipeline → filter → SelectBest (no extender scoring)
    patch RVR spec + set Scheduled condition
    update schedulingContext (occupied nodes, zone counts)
```

## Reconciliation Structure

```
Reconcile (root) [Pure orchestration]
├── getRV, getRVRsByRVName
├── Guard 1: RV not found → reconcileRVRsCondition (WaitingForReplicatedVolume) → Done
├── Guard 2: no configuration → reconcileRVRsCondition (WaitingForReplicatedVolume) → Done
├── getRSP
├── Guard 3: RSP not found → reconcileRVRsCondition (WaitingForReplicatedVolume) → Done
├── getIntendedAttachments (list RVAs → sorted unique node names)
├── computeSchedulingContext
├── reconcileRVRsConditionAbsent (Access replicas) [In-place reconciliation]
├── reconcileRVRsCondition (Scheduled=True for already-scheduled) [In-place reconciliation]
├── all scheduled? → Done
├── reconcileNodeLoad (only if some replica has no node; one indexed read per eligible node)
├── Phase 2: for each unscheduled Diskful
│   └── reconcileOneRVRScheduling [In-place reconciliation]
│       ├── Build pipeline (TakeLVGsFromEligibleNodes or TakeOnlyNodesFromEligibleNodes)
│       ├── WithPredicate: node not ready (Unschedulable, NodeReady, AgentReady)
│       ├── WithPredicate: node evicting (Evicting)
│       ├── WithPredicate: LVG not ready (Diskful only)
│       ├── WithPredicate: node occupied / node mismatch (assigned)
│       ├── WithPredicate: zone filter (Zonal: majority zone, TransZonal: least-loaded zone)
│       ├── FilteredAndScoredBySchedulerExtender (Diskful only)
│       ├── WithPredicate: attach-to bonus +1000 (Diskful only)
│       ├── WithNodeScore: multi-LVG node bonus +2 (Diskful, volumeAccess != Any)
│       ├── WithZoneScore: zone capacity penalty -800 (Diskful + Zonal only)
│       ├── SelectBest (by score → node load → node name → LVG name)
│       ├── NarrowReservation (Diskful only)
│       └── reconcileRVRPlacement [In-place reconciliation]
│           ├── applyPlacementFromEntry → patchRVR (main domain)
│           └── reconcileRVRCondition (Scheduled=True)
├── Phase 3: for each unscheduled TieBreaker
│   └── reconcileOneRVRScheduling (same pipeline, no extender scoring)
└── Done
```

## Algorithm Flow

```mermaid
flowchart TD
    Start([Reconcile]) --> LoadRV[Get RV by name]
    LoadRV --> LoadRVRs[Get RVRs by RV name]
    LoadRVRs --> Guard1{RV exists?}
    Guard1 -->|No| SetWaiting1["Scheduled=Unknown<br/>WaitingForReplicatedVolume<br/>on all RVRs"]
    SetWaiting1 --> Done1([Done])

    Guard1 -->|Yes| Guard2{RV has configuration?}
    Guard2 -->|No| SetWaiting2["Scheduled=Unknown<br/>WaitingForReplicatedVolume<br/>on all RVRs"]
    SetWaiting2 --> Done2([Done])

    Guard2 -->|Yes| LoadRSP[Get RSP]
    LoadRSP --> Guard3{RSP exists?}
    Guard3 -->|No| SetWaiting3["Scheduled=Unknown<br/>WaitingForReplicatedVolume<br/>on all RVRs"]
    SetWaiting3 --> Done3([Done])

    Guard3 -->|Yes| GetRVAs[getIntendedAttachments]
    GetRVAs --> BuildCtx[computeSchedulingContext]
    BuildCtx --> AccessCheck{Access replicas?}
    AccessCheck -->|Yes| RemoveCond[Remove Scheduled condition]
    AccessCheck -->|No| ScheduledCheck

    RemoveCond --> ScheduledCheck{Already-scheduled replicas?}
    ScheduledCheck -->|Yes| SetScheduled["Scheduled=True<br/>on scheduled RVRs"]
    ScheduledCheck -->|No| AllDoneCheck

    SetScheduled --> AllDoneCheck{All non-Access scheduled?}
    AllDoneCheck -->|Yes| DoneAll([Done])

    AllDoneCheck -->|No| Phase2["Phase 2: Schedule<br/>unscheduled Diskful"]
    Phase2 --> Phase3["Phase 3: Schedule<br/>unscheduled TieBreaker"]
    Phase3 --> DoneFinal([Done])
```

## Scheduling Pipeline

Each unscheduled RVR is processed through a per-RVR scheduling pipeline built from composable steps:

```
Source → Predicate filters → Scoring → SelectBest
```

### Pipeline Components

| Component | Type | Description |
|-----------|------|-------------|
| `TakeLVGsFromEligibleNodes` | Source | One candidate per node×LVG pair (Diskful) |
| `TakeOnlyNodesFromEligibleNodes` | Source | One candidate per node, no LVG (TieBreaker) |
| `WithPredicate` | Filter | Removes candidates that don't match a condition |
| `FilteredAndScoredBySchedulerExtender` | Filter+Score | Calls extender, merge-joins scores, excludes unscored/zero-score |
| `WithNodeScore` | Score | Groups by node, adds score to all candidates in a group |
| `WithZoneScore` | Score | Groups by zone, adds score to all candidates in a group |
| `SelectBest` | Selection | Picks the highest-scored candidate, breaking ties by how many replicas the node already carries (deterministic tiebreak) |

The `node evicting` filter applies to every replica entering the pipeline, including replicas
with a node already assigned but no LVG. If no candidate survives, `SchedulingFailed` includes
`excluded: node evicting`. Access replicas bypass this scheduler.

### Pipeline Steps (per RVR)

1. **Source**: `TakeLVGsFromEligibleNodes` (Diskful) or `TakeOnlyNodesFromEligibleNodes` (TieBreaker)
2. **Node readiness**: exclude Unschedulable, NodeReady=false, AgentReady=false
3. **Node eviction**: exclude `Evicting=true` with the diagnostic label `node evicting`
4. **LVG readiness** (Diskful only): exclude Unschedulable or Ready=false LVGs
5. **Node occupancy**: exclude occupied nodes (unscheduled RVR) or narrow to assigned node (partially-scheduled RVR)
6. **Zone filter** (topology-dependent): Zonal majority or TransZonal least-loaded
7. **Extender scoring** (Diskful only): `FilterAndScore` via scheduler-extender
8. **Attach-to bonus** (Diskful only): +1000 to nodes from RVA objects (`getIntendedAttachments`)
9. **Multi-LVG bonus** (Diskful, volumeAccess != Any): +2 to nodes with >1 LVG
10. **Zone capacity penalty** (Diskful + Zonal only): -800 to zones with insufficient free nodes
11. **SelectBest**: highest score → least loaded node (`NodeLoad`, replicas on it across all volumes) → alphabetical node name → alphabetical LVG name

The load key is what places TieBreakers: nothing above it scores a diskless
candidate, so without it every tie-breaker in the cluster lands on whichever
eligible node sorts first by name. It matters for Diskful too, because the
extender's capacity score is coarse enough that nodes routinely tie on it.

`NodeLoad` is built once per reconciliation, and only when some replica has no node at
all: one that is back merely for its LVG is narrowed to the node it sits on, so no two
nodes are ever compared for it. Reconciliations with nothing left to place skip it at
the guard above.

It is a snapshot, not updated as replicas are placed. What keeps the replicas of one
volume off the same node is the `node occupied` predicate, which reads `OccupiedNodes`;
by the time a node could be counted again it is already out of the candidates.

It is counted with one indexed read per eligible node rather than one read of every
replica in the cluster. Only the count is wanted, and listing the whole collection
materialises every replica into the list's backing array; per node only that node's
replicas are live at a time. Nodes outside the pool are not counted at all — a replica
there can never be a candidate.

Between volumes the count is a snapshot, and the controller runs ten reconciliations
at a time (`MaxConcurrentReconciles`), so workers do not see each other's placements.
Ten that start from the same snapshot pick the same quietest nodes, and the overshoot
is bounded by the worker count times the replicas per volume — not by how many volumes
are waiting — with the next snapshot routing around it.

That bound assumes the informer cache catches up between two consecutive
reconciliations of the same worker. The assumption is weakest for a TieBreaker: nothing
scores a diskless candidate, so its pass has no round trip to the scheduler-extender to
sit through and is the shortest one there is.

### Diagnostic Summary

Each pipeline step tracks how many candidates it excluded. When no candidate survives, the `SchedulingFailed` condition message contains the full pipeline summary (e.g., `"4 candidates (node×LVG) from 2 eligible nodes; 4 excluded: node not ready"`).

That summary only reaches the failure paths. A successful placement is reported by
a `V(2)` line instead — `replica placed`, with the replica type, the chosen node and
LVG, the score and the node's load:

```
"replica placed" logger="schedule-rvr" controller="replicatedvolume"
  controllerKind="ReplicatedVolume" ReplicatedVolume="/pvc-a6f05e2b" reconcileID="…"
  rvr="pvc-a6f05e2b-2" type="TieBreaker" node="hv-07" lvg="" score=0 nodeLoad=612
```

Everything up to `rvr` comes from the phase logger and controller-runtime; the fields
after it are the decision. `nodeLoad` is absent when the replica already had a node and
came back only for its LVG: no load was counted on that path, and a zero would read as
an idle node rather than an unasked question. `score=0` on a TieBreaker is the normal case, not a fault —
nothing scores a diskless candidate, which is why the type is a field of its own.

It is the only record of what the choice was made against: the `Scheduled` condition
says the replica was placed, never why that node.

`V(2)` lands below the controller's threshold, so the line is off by default. The
module's `logLevel` does not turn it on — that setting is wired to `linstor-*` and the
CSI parts, and never reaches this controller. The threshold lives in the `slogh.cfg`
key of the `controller-config` ConfigMap:

```
level=DEBUG    # INFO by default; the numeric form, -2, is accepted as well
```

No restart is needed: `slogh` watches the file and reloads it, and it survives the
symlink swap Kubernetes performs on a ConfigMap update. Expect up to a minute or so
before the change lands — the kubelet refreshes the mount on its own schedule. The
agent is configured the same way, through its own `slogh.cfg`.

The edit also runs against what Helm believes the ConfigMap should hold, so the next
module sync restores `INFO` — treat it as a switch for the length of an investigation,
not a setting.

Watching the placements that follow is enough to answer "why did it land there": an
uneven spread is a property of the stream of decisions, not of any single one, so
there is no need to recover the decisions already made.

## Conditions

### Scheduled

Indicates whether the replica's placement is complete for its type (see [Scheduled Detection](#scheduled-detection)): a node plus, for replica types that carry a backing volume, an LVG and a ThinPool if applicable.

| Status | Reason | When |
|--------|--------|------|
| True | Scheduled | Placement is complete for the replica type: node only for TieBreaker; node + LVG + ThinPool (if applicable) for Diskful/ShadowDiskful |
| False | SchedulingFailed | No suitable candidate found (pipeline summary in message); re-checked every `schedulingFailedRequeueInterval` |
| False | ExtenderUnavailable | Scheduler extender is unreachable or reservation failed |
| Unknown | WaitingForReplicatedVolume | RV not found, RV has no configuration, or RSP not found |
| Unknown | WaitingForResyncSlot | Placement of a not-yet-placed Diskful is deferred by the resync budget — either a node that would *send* the replica its data is at its limit, or every candidate node that could *receive* it is (see [Resync Budget](#resync-budget)) |
| (absent) | — | Access replica (condition removed by this controller) |

`Unknown` rather than `False` for `WaitingForResyncSlot` is deliberate: the buckets of `computeActualSchedulingFailureMessages` key on `IsFalse()`, so `False` would be reported as a scheduling failure. Waiting for a slot is not a failure.

Space is judged by the scheduler-extender, and freeing space changes nothing this controller
watches. The periodic re-check of `SchedulingFailed` (`schedulingFailedRequeueInterval`, 30 s) is
the progress mechanism; when the failure is unchanged, the retry does not write status again. It
applies to every `SchedulingFailed`: a failure left by local filters alone is already woken by the
watches, and the re-check is only a backstop there.

## Resync Budget

A Diskful replica that has no node yet receives the whole volume over the network once it is
placed. A fixed budget of `4` (the `resyncSlotsPerNode` constant in `controller.go`) caps how many such transfers a
node may take part in at once, counted in *resync ends* — a transfer between two nodes occupies one
end on each. The decision itself lives in `internal/syncbudget`, a pure package holding no state.

Claims are ordered by class, then by volume name: `IOBlocked` precedes `Deficit`, which precedes
`Eviction`. `None` means no claim. A configured-copy deficit takes priority over an eviction on
the same volume.

`Eviction` comes from `rv.status.evictionMoves`: each marker whose evictee is still a Diskful or
LiminalDiskful datamesh member adds one copy to the resync demand. With `D = FTT + GMDR + 1`, each sender is charged
`max(0, D + moves - upToDateVoters)` ends. The marker requests a slot even before its replacement
is created, while `replacementName` is absent. Once the replacement is UpToDate, the extra demand
is satisfied; a marker whose evictee has left the datamesh adds no demand. Evictions share the
ordinary resync budget, with no separate limit on the number of concurrent node evictions.
TB markers add no demand and generate no resync claim: moving a TieBreaker copies no data.

The budget reads twice, both times through an index: the volumes that
could claim a slot, and the replicas carrying resync ends. Each volume the first read returns then
costs one more read for its own replicas, because whether a member holds usable data is recorded on
the replica while the member entry says only where it sits — so the fan-out is one read per volume
short of a copy, not per volume in the cluster. Those per-volume reads alias the cache like the two
wide ones; only `getRVRsByRVName`, whose replicas the root `Reconcile` goes on to patch, copies.

Each of those reads becomes a claim before the next one is made, and the replicas behind it are let
go: the walk needs the claims, and holding every candidate's replicas until the whole queue is built
would put the cluster back in memory a piece at a time — the very thing the two narrowed listings
exist to avoid.

Senders are all the per-volume reads are used for. What a claimant already occupies comes from the
occupancy reading instead, split per volume. Admission charges a claim only the increment over its
own ends, and that subtraction holds only while those ends are already in the map being judged
against; taken from two readings, an end that appeared between them would be subtracted from the
charge and missing from the map at once, and a node would take one end past the limit.

Neither selection overlaps the node-load counting above: the counts are over every replica on a
node, the budget's over the few that are transferring. The two stay separate questions rather than
one being derivable from the other.

Reading both collections whole instead, as the first version of the limiter did, cost more memory
per worker on a cluster of thousands of volumes than the controller is allowed in total — which is
why the selections must stay complete for what they feed, and why the predicates deciding them are
the same functions `syncbudget` counts by rather than copies of them.

The two sides of a transfer are enforced in different places, because the two sets of nodes are
chosen in different places:

- **Sending side** — a gate in `Reconcile`, before the per-replica pipeline runs. The nodes holding
  the data cannot be swapped for others, so this is a property of the volume and is decided once
  for all of its replicas.
- **Receiving side** — a `no free resync end` filter inside the pipeline, next to `node not ready`
  and the zone filters, because the receiving node is chosen there.

The sending-side gate and a receiving-side filter that rejects every candidate reaching it report
`Scheduled=Unknown` / `WaitingForResyncSlot` and requeue. The budget is the last local filter;
extender scoring runs after it. If the budget rejects some candidates and extender scoring rejects
the rest, the result stays `SchedulingFailed` with the usual pipeline summary and is re-checked
every `schedulingFailedRequeueInterval`.

Nothing wakes a waiting replica when a resync elsewhere finishes; the fixed requeue
(`resyncSlotRequeueInterval`) is the progress mechanism. A fan-out over nodes was rejected: a node
may host up to 500 DRBD devices, so one node's transition would enqueue up to 500 volumes.

## Zone Scheduling Logic

Zone filtering depends on the topology mode configured in the RSC (via `rv.Status.Configuration.Topology`).

### Ignored

No zone filtering. Replicas are placed purely by score.

### Zonal (sticky)

All replicas (Diskful and TieBreaker) should land in the **same zone**.

**Zone preference**: `computePreferredZones` selects zones with the **most Diskful replicas** (sticky behavior). If replicas are already spread across multiple zones (inconsistent state), all tied zones are preferred and a warning is logged.

**Zone capacity penalty** (Diskful only): zones where the number of free nodes is less than `remainingDemand` receive a **-800** score penalty. Required Diskful count: `D = FTT + GMDR + 1`. `remainingDemand = D - alreadyScheduledDiskful`. When `remainingDemand <= 0`, no penalty is applied.

### TransZonal (round-robin)

Replicas should be **evenly spread** across zones.

**Diskful zone preference**: zones with the **fewest Diskful replicas** (balances quorum across zones).

**TieBreaker zone preference**: zones with the fewest total replicas (Diskful + TieBreaker); among ties, zones with the fewest TieBreaker replicas (balances the tie-breaker quorum independently).

No zone capacity penalty is applied for TransZonal — replicas are already spread by the zone filter.

The scheduler uses greedy round-robin and does not enforce the max-D-per-zone constraint (`D − qmr`) or required zone counts directly. It relies on RSC-level CEL validation to restrict TransZonal to valid zone counts for each FTT/GMDR combination (e.g., FTT=2,GMDR=2 allows only 3 or 5 zones). Given valid zone counts, the round-robin naturally satisfies the distribution constraints.

## Scheduling Context

The `schedulingContext` is built once per Reconcile invocation by `computeSchedulingContext` and shared across all per-RVR pipeline runs. It is updated after each successful placement.

| Field | Source | Description |
|-------|--------|-------------|
| `EligibleNodes` | `rsp.Status.EligibleNodes` | Candidate nodes (a clone owned by the context — including each node's `LVMVolumeGroups` — sorted by NodeName; the RSP is a read-only input) |
| `OccupiedNodes` | RVRs with `spec.nodeName != ""` | Nodes already used by any RVR of **this** volume; a hard filter, so its replicas land on distinct nodes |
| `NodeLoad` | RVRs on each eligible node, across all volumes | Node → replicas on it; the tie-break below the score. Nil unless some replica has no node yet |
| `Unplaced` | RVRs with `spec.nodeName == ""` | Replicas needing a node, as opposed to ones back only for their LVG; gates the count above |
| `AttachToNodes` | RVA objects (via `getIntendedAttachments`) | Nodes preferred for attachment (sorted, deduplicated; a clone owned by the context) |
| `ReservationID` | RV annotation or computed from LLV name | Scheduler-extender reservation key |
| `Size` | `rv.Spec.Size` | Volume size in bytes |
| `Topology` | `rv.Status.Configuration.Topology` | Zonal / TransZonal / Ignored |
| `FailuresToTolerate` | `rv.Status.Configuration.FailuresToTolerate` | 0–2 |
| `GuaranteedMinimumDataRedundancy` | `rv.Status.Configuration.GuaranteedMinimumDataRedundancy` | 0–2 |
| `VolumeAccess` | `rv.Status.Configuration.VolumeAccess` | Any / Local / PreferablyLocal |
| `ReplicasByZone` | Computed from eligible nodes + RVRs | Zone → IDSet of replicas in that zone |
| `All` | RVRs | IDSet of all RVR IDs |
| `Access` | RVRs with type=Access | IDSet |
| `Diskful` | RVRs with type=Diskful | IDSet |
| `TieBreaker` | RVRs with type=TieBreaker | IDSet |
| `Scheduled` | RVRs whose placement is complete for their type (`isReplicaScheduled`) | IDSet |

### Scheduled Detection

An RVR is considered "scheduled" when `spec.nodeName` is set **and** the type-specific criterion below holds (`isReplicaScheduled`). The criterion is type-aware because the placement pipelines are: a TieBreaker is placed by the node-only pipeline (`TakeOnlyNodesFromEligibleNodes`) and never gets an LVG.

| Replica type | Criterion (on top of `spec.nodeName`) |
|--------------|---------------------------------------|
| TieBreaker | nothing else — the node is the whole placement |
| Access | never scheduled by this controller (created directly on the node where it is needed; the condition is removed) |
| Diskful, ShadowDiskful | `spec.lvmVolumeGroupName` is set, and the pool type matches: for LVMThin `spec.lvmVolumeGroupThinPoolName` must be set, for LVM (thick) it must be empty |

Requiring an LVG from a TieBreaker would keep it permanently unscheduled — in particular a tie-breaker retyped from Diskful by the r3→r2 migration, which keeps its node (`spec.nodeName` is immutable once set) but has its backing-volume fields cleared — and would re-run the pipeline for it on every reconcile even though there is nothing left to decide.

## Managed Metadata

This controller does not manage finalizers, labels, or owner references. It only patches:

| Domain | Fields | Purpose |
|--------|--------|---------|
| RVR spec (main) | `nodeName`, `lvmVolumeGroupName`, `lvmVolumeGroupThinPoolName` | Placement result |
| RVR status | `conditions[Scheduled]` | Scheduling outcome |

## Watches

| Resource | Events | Handler |
|----------|--------|---------|
| ReplicatedVolume | Create, Delete, Generic (default); Update: `status.configurationGeneration` changes | For() (primary) |
| ReplicatedVolumeReplica | Create (default): new RVR needs scheduling; Update: spec changes (generation bump) or `SatisfyEligibleNodes=False`; Delete (default): freed node may unblock pending scheduling | mapRVRToRV (by `spec.replicatedVolumeName`) |
| ReplicatedStoragePool | Create, Delete, Generic (default); Update: `status.eligibleNodesRevision` changes | mapRSPToRV (index lookup by storage pool name) |

### RV Predicates

- Update: reacts to `status.configurationGeneration` changes (configuration resolved by rv_controller)
- Create, Delete, Generic: default `true` (not explicitly filtered)

### RVR Predicates

- Create: default `true` (new RVR needs scheduling)
- Update: generation changed (spec changes) OR `SatisfyEligibleNodes` condition is False (needs re-scheduling after node changes)
- Delete: default `true` (a deleted RVR frees a node, which may unblock pending scheduling for other RVRs that previously failed with "node mismatch (assigned)")
- Generic: default `true`

### RSP Predicates

- Create, Delete, Generic: default `true`
- Update: `status.eligibleNodesRevision` changed (eligible nodes updated by rsp_controller)

## Indexes

| Index | Field | Purpose |
|-------|-------|---------|
| `IndexFieldRVRByReplicatedVolumeName` | `spec.replicatedVolumeName` | List RVRs for an RV (used by `getRVRsByRVName`) |
| `IndexFieldRVAByReplicatedVolumeName` | `spec.replicatedVolumeName` | List RVAs for an RV (used by `getIntendedAttachments`) |
| `IndexFieldRVByStoragePoolName` | `status.configuration.replicatedStoragePoolName` | Map RSP events to RVs (used by `mapRSPToRV`) |
| `IndexFieldRVRByNodeName` | `spec.nodeName` | Count the replicas on one node (used by `reconcileNodeLoad`) |
| `IndexFieldRVByResyncClaimCandidacy` | derived, `syncbudget.MayClaim` | List the volumes that could claim a resync slot (used by `getRVsClaimingResyncSlots`) |
| `IndexFieldRVRByResyncEndsOccupancy` | derived, `syncbudget.OccupiesEnds` | List the replicas carrying resync ends (used by `getRVRsOccupyingResyncEnds`) |

The last two keys are derived rather than read off a field, and both derive from `status`, which
moves as a resync progresses. That is a recomputation of the extractor per object update, against
listings that would otherwise materialise the whole cluster — a trade taken deliberately. Because
the key is a predicate, a volume or replica it rejects carries no key at all rather than a second
value, so each index holds only what it selects.

`reconcileNodeLoad` reads through `IndexFieldRVRByNodeName`, once per eligible node.
Every index above is registered by `controllers.RegisterIndexes`, which "must be invoked
before any controller starts listing with `MatchingFields`" — a read through an index
nobody registered fails at runtime, on every reconciliation that reaches it.

## Data Flow

```mermaid
flowchart TD
    subgraph inputs [Inputs]
        RV["RV.status.configuration<br/>RV.spec.size"]
        RVAs["RVA.spec.nodeName<br/>(attach-to nodes)"]
        RSP["RSP.status.eligibleNodes<br/>RSP.spec.type"]
        RVRs["RVR.spec (type, node, LVG)<br/>RVR.status (conditions)"]
        Extender[scheduler-extender]
    end

    subgraph compute [Compute]
        BuildCtx[computeSchedulingContext]
        Pipeline["Per-RVR pipeline<br/>filter + score"]
    end

    subgraph reconcilers [Reconcilers]
        CondAbsent[reconcileRVRsConditionAbsent]
        CondSet[reconcileRVRsCondition]
        OneRVR[reconcileOneRVRScheduling]
        Place[reconcileRVRPlacement]
    end

    subgraph outputs [Outputs]
        RVRSpec["RVR.spec<br/>nodeName, LVG, thinPool"]
        RVRCond["RVR.status.conditions<br/>Scheduled"]
    end

    RV --> BuildCtx
    RVAs --> BuildCtx
    RSP --> BuildCtx
    RVRs --> BuildCtx

    BuildCtx --> CondAbsent
    BuildCtx --> CondSet
    BuildCtx --> Pipeline

    Extender --> Pipeline
    Pipeline --> OneRVR
    OneRVR --> Place
    Place --> RVRSpec
    Place --> RVRCond
    CondAbsent --> RVRCond
    CondSet --> RVRCond
    OneRVR --> RVRCond
```

---

## Detailed Algorithms

### computeSchedulingContext Details

**Purpose:** Builds the shared scheduling state from RV, RSP, RVRs, and attach-to nodes (from RVAs) in a single pass.

**Algorithm:**

```mermaid
flowchart TD
    Start([computeSchedulingContext]) --> SortNodes["Clone eligibleNodes from the RSP<br/>with their LVMVolumeGroups<br/>and sort the clone by NodeName"]
    SortNodes --> InitCtx["Initialize context:<br/>topology, FTT, GMDR, volumeAccess,<br/>attachToNodes (clone), reservationID, size"]

    InitCtx --> LoopRVR{For each RVR}
    LoopRVR -->|Done| ComputeZones[computeReplicasByZone]
    ComputeZones --> Return([Return schedulingContext])

    LoopRVR --> Classify["Add to All set<br/>Classify: Access / Diskful / TieBreaker"]
    Classify --> CheckNode{NodeName set?}
    CheckNode -->|No| LoopRVR
    CheckNode -->|Yes| MarkOccupied[Add to OccupiedNodes]
    MarkOccupied --> CheckType{"isReplicaScheduled:<br/>replica type?"}
    CheckType -->|TieBreaker| MarkScheduled[Add to Scheduled]
    CheckType -->|Access| LoopRVR
    CheckType -->|Diskful / ShadowDiskful| CheckLVG{LVG set?}
    CheckLVG -->|No| LoopRVR
    CheckLVG -->|Yes| CheckPoolType{"Pool type consistent?<br/>LVMThin: ThinPool set<br/>LVM: ThinPool empty"}
    CheckPoolType -->|Yes| MarkScheduled
    CheckPoolType -->|No| LoopRVR
    MarkScheduled --> LoopRVR
```

**Data Flow:**

| Input | Description |
|-------|-------------|
| `rv.Status.Configuration` | Topology, FTT, GMDR, volumeAccess |
| `attachToNodes` (from RVAs via `getIntendedAttachments`) | Preferred attachment nodes (sorted, deduplicated) |
| `rv.Annotations[SchedulingReservationIDAnnotationKey]` | CSI reservation ID (if set) |
| `rv.Spec.Size` | Volume size |
| `rsp.Status.EligibleNodes` | Candidate nodes with LVG/zone info |
| `rsp.Spec.Type` | LVM or LVMThin (for scheduled detection) |
| `rvrs` | All RVRs for this RV |

| Output | Description |
|--------|-------------|
| `schedulingContext` | Shared mutable state for per-RVR pipeline runs |

---

### reconcileOneRVRScheduling Details

**Purpose:** Builds a fresh candidate pipeline for a single unscheduled RVR, selects the best candidate, and places the RVR. Updates the scheduling context after successful placement.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileOneRVRScheduling]) --> BuildSource{Diskful?}
    BuildSource -->|Yes| LVGSource[TakeLVGsFromEligibleNodes]
    BuildSource -->|No| NodeSource[TakeOnlyNodesFromEligibleNodes]

    LVGSource --> NodeFilter
    NodeSource --> NodeFilter

    NodeFilter["Filter: node not ready<br/>(Unschedulable, NodeReady, AgentReady)"]
    NodeFilter --> EvictingFilter["Filter: node evicting<br/>(Evicting)"]
    EvictingFilter --> LVGFilter{Diskful?}
    LVGFilter -->|Yes| LVGReadyFilter["Filter: LVG not ready<br/>(Unschedulable, Ready)"]
    LVGFilter -->|No| OccupiedFilter

    LVGReadyFilter --> OccupiedFilter
    OccupiedFilter{NodeName set?}
    OccupiedFilter -->|No| ExcludeOccupied["Filter: node occupied"]
    OccupiedFilter -->|Yes| NarrowToNode["Filter: node mismatch<br/>(keep only assigned node)"]

    ExcludeOccupied --> ZoneFilter
    NarrowToNode --> ZoneFilter

    ZoneFilter{Topology?}
    ZoneFilter -->|Zonal| ZonalFilter["Filter: zonal majority<br/>(most Diskful)"]
    ZoneFilter -->|TransZonal| TransZonalFilter["Filter: transZonal min<br/>(fewest replicas)"]
    ZoneFilter -->|Ignored| ScoringStep

    ZonalFilter --> ScoringStep
    TransZonalFilter --> ScoringStep

    ScoringStep{Diskful?}
    ScoringStep -->|Yes| ExtenderScore["FilteredAndScoredBySchedulerExtender"]
    ExtenderScore -->|Error| SetExtUnavail["Scheduled=False<br/>ExtenderUnavailable"]
    SetExtUnavail --> ReturnErr([Return error])

    ExtenderScore -->|OK| AttachBonus{AttachTo nodes?}
    AttachBonus -->|Yes| AddBonus["+1000 attach-to bonus"]
    AttachBonus -->|No| MultiLVG
    AddBonus --> MultiLVG

    ScoringStep -->|No| SelectStep

    MultiLVG{volumeAccess != Any?}
    MultiLVG -->|Yes| MultiLVGBonus["+2 multi-LVG bonus"]
    MultiLVG -->|No| ZonePenalty

    MultiLVGBonus --> ZonePenalty
    ZonePenalty{Zonal + remainingDemand > 0?}
    ZonePenalty -->|Yes| AddPenalty["-800 zone capacity penalty"]
    ZonePenalty -->|No| SelectStep
    AddPenalty --> SelectStep

    SelectStep[SelectBest]
    SelectStep --> CheckBest{Best found?}
    CheckBest -->|No| SetFailed["Scheduled=False<br/>SchedulingFailed<br/>(pipeline summary)"]
    SetFailed --> ReturnFail(["Continue + requeue after<br/>schedulingFailedRequeueInterval"])

    CheckBest -->|Yes| NarrowRes{Diskful?}
    NarrowRes -->|Yes| CallNarrow[NarrowReservation]
    CallNarrow -->|Error| SetNarrowFail["Scheduled=False<br/>ExtenderUnavailable"]
    SetNarrowFail --> ReturnNarrowErr([Return error])

    CallNarrow -->|OK| Place
    NarrowRes -->|No| Place

    Place[reconcileRVRPlacement]
    Place --> UpdateCtx["sctx.Update:<br/>mark node occupied,<br/>add to zone replica set"]
    UpdateCtx --> ReturnOK([Continue])
```

**Data Flow:**

| Input | Description |
|-------|-------------|
| `rvr` | The RVR to schedule |
| `sctx` | Shared scheduling context (eligible nodes, topology, zones, occupied nodes, node load) |
| scheduler-extender | Capacity scores and reservation (Diskful only) |

| Output | Description |
|--------|-------------|
| RVR spec patch | `nodeName`, `lvmVolumeGroupName`, `lvmVolumeGroupThinPoolName` |
| Scheduled condition | True (placed), False (failed/extender unavailable) |
| `sctx` mutation | Updated occupied nodes and zone replica counts |

---

### reconcileRVRPlacement Details

**Purpose:** Applies placement from a CandidateEntry to an RVR and patches both the main (spec) and status domains.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileRVRPlacement]) --> DeepCopy["base = rvr.DeepCopy()"]
    DeepCopy --> Apply[applyPlacementFromEntry]
    Apply --> CheckChanged{Fields changed?}
    CheckChanged -->|Yes| PatchMain[patchRVR]
    PatchMain -->|Error| Fail([Fail])
    CheckChanged -->|No| SetCond

    PatchMain --> SetCond["reconcileRVRCondition<br/>Scheduled=True"]
    SetCond --> End([Return])
```

**Data Flow:**

| Input | Description |
|-------|-------------|
| `rvr` | RVR to place |
| `entry` | Best candidate (node, LVG, ThinPool, score) |

| Output | Description |
|--------|-------------|
| `rvr.Spec.NodeName` | Set to `entry.Node.NodeName` |
| `rvr.Spec.LVMVolumeGroupName` | Set to `entry.LVGName()` |
| `rvr.Spec.LVMVolumeGroupThinPoolName` | Set to `entry.ThinPoolName()` |
| Scheduled condition | True / Scheduled |
