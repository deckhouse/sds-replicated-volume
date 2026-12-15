# rsc_controller

This controller manages `ReplicatedStorageClass` (RSC) resources by aggregating status from associated `ReplicatedStoragePool` (RSP) and `ReplicatedVolume` (RV) resources.

## Purpose

The controller reconciles `ReplicatedStorageClass` status with:

1. **Spec defaulting** — fills controller-managed optional spec fields (`systemNetworkNames`, `configurationRolloutStrategy`, `eligibleNodesConflictResolutionStrategy`, `eligibleNodesPolicy`) with defaults when not set by the user
2. **Storage pool management** — auto-generates and manages an RSP based on `spec.storage` configuration
3. **StorageClass management** — creates and manages a Kubernetes `StorageClass` with the same name as the RSC; deletes and recreates the SC when immutable spec fields change. The SC carries the labels of the RSC except those with an ignored prefix (`STORAGE_CLASS_LABEL_IGNORED_PREFIXES`) plus `storage.deckhouse.io/managed-by`; a label change updates the SC in place.
4. **Configuration snapshot** — resolved configuration from spec, stored in `status.configuration`
5. **Generations/Revisions** — for quick change detection between RSC and RSP
6. **Conditions** — 4 conditions describing the current state
7. **Phase and message** — operational state summary derived from conditions, deletion state, and rollout strategy state
8. **Volume statistics** — counts of total, aligned, stale, and conflict volumes
9. **Deletion cleanup** — releases RSP `usedBy` entries, deletes managed StorageClass, and removes finalizer on RSC deletion; the StorageClass delete (and, outside deletion, its recreate on an immutable spec change) is held back with `Ready=False`/`InUse` while PVs or unbound PVCs still reference it, and retried every minute. While a terminating RSC still has volumes, the same usage check runs on the normal path and reports Ready=False/InUse (phase Terminating) without waiting for the volumes to go

> **Note:** RSC does not calculate eligible nodes directly. It uses `RSP.Status.EligibleNodes` from the associated storage pool and validates them against topology and FTT/GMDR requirements.

## Interactions

| Direction | Resource/Controller | Relationship |
|-----------|---------------------|--------------|
| ← input | rsp_controller | Reads `RSP.Status.EligibleNodes` for validation |
| ← input | ReplicatedVolume | Reads RVs for volume statistics |
| → manages | ReplicatedStoragePool | Creates/updates auto-generated RSP |
| → manages | StorageClass | Creates/updates/deletes Kubernetes StorageClass |

## Algorithm

The controller fills optional spec fields with defaults (if not set by the user), creates/updates an RSP from `spec.storage`, validates eligible nodes against topology and FTT/GMDR requirements, and aggregates volume statistics:

```
readiness = storagePoolReady AND eligibleNodesValid
configuration = resolved(spec) if readiness else previous
volumeStats = classify(trackedRVs) into pending | stale | aligned (mutually exclusive)
```

## Reconciliation Structure

```
Reconcile (root) [Pure orchestration]
├── getRSC (nil if not found)
├── getSortedRVsByRSC
├── getUsedStoragePoolNames
├── rscShouldBeDeleted?
│   └── reconcileDeletion [Pure orchestration]
│       ├── delete managed StorageClass (remove finalizer, delete SC);
│       │   in use (PVs/unbound PVCs) → Ready=False InUse, requeue after 1 minute, keep RSC finalizer
│       ├── reconcileRSPRelease × N (release all RSPs from usedBy)
│       └── remove finalizer from RSC (if RSC still exists)
├── reconcileMigrationFromRSP [Target-state driven]
│   └── migrate spec.storagePool → spec.storage (deprecated field); if both are set and differ,
│       keep spec.storage, drop spec.storagePool and log it (no status: the conflict is resolved)
├── Storage nil check → Ready=False InvalidConfiguration, Done
├── reconcileDefaults [Conditional target evaluation]
│   └── fill nil optional spec fields (systemNetworkNames, strategies, policy) and patch
├── reconcileMigrationConfigurationFormat [Conditional target evaluation]
│   └── nil out old-format status.configuration
├── reconcileMetadata [Conditional target evaluation]
│   └── add finalizer (if not present)
├── reconcileRSP [Conditional target evaluation]
│   └── ensure auto-generated RSP exists with finalizer and usedBy
├── reconcileStorageClass [Conditional target evaluation]
│   └── ensure Kubernetes StorageClass exists; delete+recreate on immutable spec change,
│       patch in place on a label/annotation/finalizer change;
│       an SC of another provisioner → Ready=False StorageClassConflict, requeue after 1 minute;
│       the recreate is held back the same way as deletion when the old SC is still in use
│       (PVs/unbound PVCs) → Ready=False InUse, requeue after 1 minute
├── ensureStoragePool
│   └── status.storagePoolName + StoragePoolReady condition
├── ensureConfiguration
│   └── status.configuration + Ready condition
├── ensureVolumeSummaryAndConditions
│   └── status.volumes + ConfigurationRolledOut/VolumesSatisfyEligibleNodes conditions
├── ensurePhaseAndMessage
│   └── status.phase + status.message (derived from conditions + deletion + rollout strategy)
├── patchRSCStatus (if changed)
└── reconcileUnusedRSPs [Pure orchestration]
    └── reconcileRSPRelease [Conditional target evaluation]
        └── release RSPs no longer referenced by this RSC
```

Links to detailed algorithms: [`reconcileDefaults`](#reconciledefaults-details), [`reconcileRSP`](#reconcilersp-details), [`reconcileStorageClass`](#reconcilestorageclass-details), [`ensureStoragePool`](#ensurestoragepool-details), [`ensureConfiguration`](#ensureconfiguration-details), [`ensureVolumeSummaryAndConditions`](#ensurevolumesummaryandconditions-details), [`reconcileRSPRelease`](#reconcilersp-release-details)

## Algorithm Flow

High-level overview of the reconciliation flow. See [Detailed Algorithms](#detailed-algorithms) for method-specific diagrams.

```mermaid
flowchart TD
    Start([Reconcile]) --> GetRSC["Get RSC (nil if not found)"]
    GetRSC --> GetRVs[Get RVs by RSC]
    GetRVs --> GetUsedPools[Get usedStoragePoolNames]

    GetUsedPools --> ShouldDelete{rscShouldBeDeleted?}
    ShouldDelete -->|Yes| Deletion[reconcileDeletion]
    Deletion --> DeletionDone([Done])

    ShouldDelete -->|No| Migration{storagePool not empty?}
    Migration -->|Yes| MigrationStep[reconcileMigrationFromRSP]
    Migration -->|No| CheckStorage
    MigrationStep -->|Done: RSP not found| MigrationDone([Done])
    MigrationStep -->|Continue| CheckStorage

    CheckStorage{Storage nil?}
    CheckStorage -->|Yes| StorageInvalid["Ready=False InvalidConfiguration"]
    StorageInvalid --> StorageInvalidDone([Done])
    CheckStorage -->|No| NeedsDefaults{needsDefaults?}

    NeedsDefaults -->|Yes| Defaults[reconcileDefaults]
    NeedsDefaults -->|No| Metadata
    Defaults --> Metadata[reconcileMetadata]

    Metadata --> ReconcileRSP[reconcileRSP]
    ReconcileRSP --> ReconcileSC[reconcileStorageClass]
    ReconcileSC --> EnsureStoragePool[ensureStoragePool]
    EnsureStoragePool --> EnsureConfig[ensureConfiguration]
    EnsureConfig --> EnsureVolumes[ensureVolumeSummaryAndConditions]
    EnsureVolumes --> EnsurePhase[ensurePhaseAndMessage]
    EnsurePhase --> PatchDecision{Changed?}
    PatchDecision -->|Yes| PatchStatus[Patch RSC status]
    PatchDecision -->|No| ReleaseRSPs
    PatchStatus --> ReleaseRSPs

    ReleaseRSPs[reconcileUnusedRSPs] --> EndNode([Done])
```

## Conditions

### Ready

Indicates overall readiness of the storage class configuration.

The configuration of the current spec is **accepted** when `status.configurationGeneration ==
metadata.generation`; that is the gate `rv_controller` uses to hand the configuration to volumes.
`Ready=False` tells apart whether it is accepted:

- not accepted (`WaitingForStoragePool`, `InsufficientEligibleNodes`): new volumes wait for the
  configuration, existing ones keep the previous one;
- accepted (`Degraded`): the configuration stays in effect and new volumes keep getting it, but the
  storage pool or its eligible nodes have degraded since it was accepted, so replicas can be placed
  only on the nodes the storage pool still offers. Getting the configuration does not mean a new
  volume can be formed.

| Status | Reason | When |
|--------|--------|------|
| True | Ready | Configuration accepted and validated |
| False | InvalidConfiguration | `spec.storage` is missing. The webhook requires it, so such a class bypassed admission and stays invalid until its spec is fixed; a class carried over from the LINSTOR control-plane always has `spec.storagePool` and is migrated (or waits for its storage pool) before this check |
| False | StorageClassConflict | A StorageClass of another provisioner holds the name of the RSC. The controller leaves it alone and checks again every minute; the class gets its StorageClass once the name is free |
| False | WaitingForStoragePool | Not accepted: waiting for the target RSP to become ready (message starts with `Pending: …`) |
| False | InsufficientEligibleNodes | Not accepted: RSP eligible nodes do not meet topology and FTT/GMDR requirements (message starts with `Pending: …`) |
| False | Degraded | Accepted, but the RSP is not ready (cause in `StoragePoolReady`) or its eligible nodes no longer meet the requirements (cause in the message); the message ends with `configuration generation N stays in effect` |
| False | InUse | The StorageClass cannot be deleted (RSC is terminating; reported while volumes still exist as well) or recreated (an immutable spec field changed) because PVs or unbound PVCs still reference it; the message lists them. The controller checks again every minute and finishes automatically once they are gone |

A status patch that changes the status or the reason of Ready records one Kubernetes Event on the
RSC (`patchRSCStatus`, `conditions.RecordTransition` of sds-common-lib): `Warning` when Ready turns
False, `Normal` otherwise, with the reason of the condition. A change of the message alone records
nothing, and neither does a change of the other conditions. The RSC is cluster-scoped, so its Events
are in the `default` namespace.

### StoragePoolReady

Indicates whether the associated storage pool exists and is ready.

| Status | Reason | When |
|--------|--------|------|
| True | (from RSP) | RSP exists and has Ready=True |
| False | StoragePoolNotFound | RSP does not exist |
| Unknown | Pending | RSP has no Ready condition yet |
| False | (from RSP) | Propagated from RSP.Ready condition |

### ConfigurationRolledOut

Indicates whether all tracked volumes are aligned with the storage class (current configuration
applied and layout converged). It is derived from the mutually exclusive volume categories
described in [Volume Statistics](#volume-statistics), evaluated in this precedence order:

| # | Status | Reason | When | Message |
|---|--------|--------|------|---------|
| 1 | Unknown | NewConfigurationNotYetObserved | `pendingObservation > 0` — at least one volume owes a verdict | `N volume(s) pending observation` |
| 2 | False | ConfigurationRolloutInProgress | `staleConfiguration > 0` AND `ConfigurationRolloutStrategy.type=RollingUpdate` (a nil strategy counts as RollingUpdate) | `N volume(s) not yet aligned with the storage class configuration` |
| 2 | False | ConfigurationRolloutDisabled | `staleConfiguration > 0` AND `ConfigurationRolloutStrategy.type=NewVolumesOnly` | `N volume(s) not yet aligned with the storage class configuration; automatic rollout is disabled` |
| 3 | True | RolledOutToAllVolumes | no pending and no stale volumes, i.e. `aligned == tracked volumes` | All volumes have configuration matching the storage class |

> **Note:** the reason is chosen by the strategy **type** alone, and the messages report the honest
> stale count. `rollingUpdate.maxParallel` throttling is enforced by `rv_controller` (each volume
> either rolls out or reports `ConfigurationReady=False/ConfigurationRolloutInProgress` while it
> waits for a slot), and both kinds of volume are stale for this class-level aggregate — the budget
> changes how fast the count drops, not what it counts.

Under `NewVolumesOnly` a volume that already has a configuration keeps it and reports
`ConfigurationReady=False/NewerConfigurationHeld` (see `rv_controller`). Such a held volume is
stale on both axes at once — it runs an older configuration generation *and* reports
`ConfigurationReady=False` — and is still counted exactly once, because the classification is
mutually exclusive.

**The rollout budget and the resync limiter are unrelated budgets, and they do compose.**
`rollingUpdate.maxParallel` bounds how many volumes of this class may carry a configuration that
has not converged yet; the resync-slot limiter (a fixed `4` per node, enforced by
`rvr_scheduling_controller`) bounds how many resync ends a single *node* carries at a time. Neither
one is expressed in the other's units, and neither knows about the other: a volume can hold a
rollout slot for as long as its replica waits for a resync slot, and a node can be at its resync
limit while the class has free rollout slots.

The visible consequence is a slower drop of `staleConfiguration`, not a stuck rollout. A volume
whose new replica is waiting on a resync slot reports `MembershipLayoutConverged=False/Converging`,
so it counts as stale for this aggregate and keeps its rollout slot — which is the same rule that
already applies to a volume waiting on a plain resync. It is also what happens on a mass event
outside any rollout: losing a node makes every volume that lost a copy heal itself (see
`rv_controller`, pattern P3), each healing volume is stale until it converges, and each holds one
rollout slot of its class while it does. Before the heal existed those volumes held their slots
*indefinitely*; the heal bounds the hold rather than introducing it.

### VolumesSatisfyEligibleNodes

Indicates whether all volumes satisfy placement, including completion of planned node eviction.

| Status | Reason | When | Message |
|--------|--------|------|---------|
| True | AllVolumesSatisfy | No RV is known to be in conflict | `All volumes have replicas on eligible nodes` |
| False | ConflictResolutionInProgress | `inConflictWithEligibleNodes > 0` AND `EligibleNodesConflictResolutionStrategy.type=RollingRepair` (a nil strategy counts as RollingRepair) | `N volume(s) have unresolved replica placement: E resolving, B blocked (needs attention); O in other conflicts` |
| False | ManualConflictResolution | `inConflictWithEligibleNodes > 0` AND `EligibleNodesConflictResolutionStrategy.type=Manual` | `N volume(s) have unresolved replica placement; resolution strategy is Manual` |

The RollingRepair message groups the same volumes as `status.volumes.inConflictWithEligibleNodes`:
those with a present `SatisfyEligibleNodes` condition whose status is not True, including Unknown
and conditions from an older generation. No additional freshness filter is applied to the groups.

| RV `SatisfyEligibleNodes` reason | Message group |
|--------------------------------|---------------|
| `ConflictResolutionInProgress`, `EvictionInProgress` | `E resolving` (evacuation, a recognized manual removal, or planned eviction) |
| `ConflictResolutionBlocked`, `EvictionBlocked` | `B blocked (needs attention)` |
| Any other reason | `O in other conflicts` |

`E + B + O = N`; these are message counts, with no new status fields. The class reason stays
`ConflictResolutionInProgress` even if every conflict is blocked or outside automatic
repair's scope. It names the strategy, not a guarantee that any member is currently leaving.
Manual retains its reason without the breakdown. Planned eviction can be pending on an eligible
node, so the message describes unresolved placement rather than asserting non-eligibility. The rollout phase message names
`resolution strategy: RollingRepair`; higher-priority health conditions can still select another
phase.

RollingRepair evacuates diskful and tie-breaker members from non-eligible nodes that are not ready
longer than the pool's grace period, or whose Node object is absent. Live-node label, zone and
LVMVolumeGroup conflicts still need operator action. There is no separate limit on the number of
volumes evacuated concurrently; replacement synchronization uses the per-node resync limiter.
Configuration rollout retains its separate budget. See [Evacuation](../rv_controller/README.md#evacuation) for guards and recovery.

## Phase

The `status.phase` field is an operational state summary derived from conditions, deletion state, and rollout strategy state. The `status.message` field provides a human-readable description.

Phase derivation (evaluation order):

| # | Phase | When | Operator action |
|---|-------|------|-----------------|
| 1 | **Terminating** | DeletionTimestamp set; the message names the number of volumes the finalizer still waits for; as soon as PVs/unbound PVCs still reference the StorageClass (even while volumes exist), Ready=False/InUse and the message names them (and the remaining volumes) | Delete the remaining volumes, or the PVs/unbound PVCs named in the message |
| 2 | **InvalidConfiguration** | Ready=False/InvalidConfiguration or Ready=False/StorageClassConflict | Fix RSC spec; for a conflict, delete the other StorageClass or recreate the RSC under another name |
| 3 | **Degraded** | Ready=False/Degraded, including the case where the StorageClass recreate is blocked by PVs/unbound PVCs still referencing it (Ready=False/InUse) | New volumes still get the configuration, but their replicas fit only on the nodes the pool still offers; check the RSP, LVGs and node health (see the message and `StoragePoolReady`), or delete/migrate the PVs/unbound PVCs named in the message |
| 4 | **WaitingForStoragePool** | StoragePoolReady != True | New volumes wait; check RSP, LVGs, node health |
| 5 | **InsufficientNodes** | Ready=False/InsufficientEligibleNodes | New volumes wait; add nodes or adjust FTT/GMDR |
| 6 | **InvalidConfiguration** | Ready=False (other reasons, or not set yet) | Fix RSC spec |
| 7 | **RollingOut** | Ready=True, divergence exists, at least one auto-fix active | Wait, system is working |
| 8 | **PartiallyAligned** | Ready=True, divergence exists, all auto-fixes disabled | Enable rollout or fix manually |
| 9 | **Ready** | Ready=True, all aligned (or no volumes) | Nothing |

Rules 2 and 3 come before the storage pool check: a class without `spec.storage` has no pool to
wait for, a StorageClass of another provisioner keeps the name taken whatever the pool reports, and a degraded class keeps working on its accepted configuration whatever the pool
reports. After them `WaitingForStoragePool` and `InsufficientNodes` mean only "the configuration
of the current spec is not accepted yet".

**RollingOut vs PartiallyAligned:** The two rollout strategies (ConfigurationRolloutStrategy, EligibleNodesConflictResolutionStrategy) are independently enabled/disabled. If at least one auto-fix is active for a divergent concern, the phase is RollingOut. If all divergent concerns have their auto-fix disabled, the phase is PartiallyAligned. The message explains which concerns are active and which are disabled.

## Eligible Nodes Validation

RSC does not calculate eligible nodes. The `rsp_controller` calculates them and stores in `RSP.Status.EligibleNodes`.

RSC validates that the eligible nodes from RSP meet the FTT/GMDR and topology requirements.

Layout formulas: `D = FTT + GMDR + 1` (diskful replicas), `TB = 1` if D is even and `FTT = D/2` (else 0), `totalReplicas = D + TB`.

**Ignored/default topology** — global node counts:

| FTT | GMDR | D | TB | Min nodes | Min nodes with disks |
|-----|------|---|----|-----------|---------------------|
| 0 | 0 | 1 | 0 | 1 | 1 |
| 0 | 1 | 2 | 0 | 2 | 2 |
| 1 | 0 | 2 | 1 | 3 | 2 |
| 1 | 1 | 3 | 0 | 3 | 3 |
| 1 | 2 | 4 | 1 | 5 | 4 |
| 2 | 1 | 4 | 0 | 4 | 4 |
| 2 | 2 | 5 | 0 | 5 | 5 |

**TransZonal topology** — zone counts (composite mode allows fewer zones for some layouts):

| FTT | GMDR | Min zones | Min zones with disks |
|-----|------|-----------|---------------------|
| 0 | 1 | 2 | 2 |
| 1 | 0 | 3 | 2 |
| 1 | 1 | 3 | 3 |
| 1 | 2 | 3 | 3 |
| 2 | 1 | 4 | 4 |
| 2 | 2 | 3 | 3 |

**Zonal topology** — per-zone requirements (each zone must independently meet the Ignored/default requirements).

If validation fails, RSC sets `Ready=False` with reason `InsufficientEligibleNodes` while the
configuration of the current spec is not accepted yet, and with reason `Degraded` once it is
accepted (the eligible nodes shrank afterwards).

## Volume Statistics

The controller aggregates statistics from all `ReplicatedVolume` resources referencing this RSC.

**Tracked volumes.** Only Auto-mode volumes take part in the rollout: a Manual-mode volume carries
its configuration in its own spec, so the class neither rolls anything out to it nor waits for it.
Manual volumes are excluded explicitly by `spec.configurationMode` (they are still counted in
`Total` and in `InConflictWithEligibleNodes`).

**Rollout categories.** Every tracked volume is classified into exactly one category by a
short-circuit ladder — **pending → stale → aligned**, first match wins. The order is normative:
there are two tracked conditions, so a volume with one `Unknown` and one `False` would otherwise
match two categories, and "we do not know yet" is weaker than any verdict. Hence the invariant:

```text
pendingObservation + staleConfiguration + aligned == tracked volumes
```

The tracked conditions form the *configuration axis* only: `ConfigurationReady` and
`MembershipLayoutConverged`. `SatisfyEligibleNodes` is deliberately not part of it — a volume can run the
current configuration perfectly while sitting on a node that is no longer eligible.

| Category | Counter | Rule |
|----------|---------|------|
| pending | `PendingObservation` | `ConfigurationObservedGeneration != RSC.ConfigurationGeneration` (an unset `0` is **not** acknowledgment), **or** a tracked condition carries no verdict: absent, `Unknown` (e.g. `MembershipLayoutConverged=Unknown/VolumeDeleting`), or written for an older `metadata.generation` of the volume |
| stale | `StaleConfiguration` | otherwise: `ConfigurationGeneration != RSC.ConfigurationGeneration` (an older configuration is applied — for example held by `NewVolumesOnly`), **or** a tracked condition is `False` |
| aligned | `Aligned` | otherwise: the current configuration generation is applied and both tracked conditions are `True` for the volume's current generation |

Adding a category (for example a maintenance "suspended" one) means adding a rung at its
precedence position; the counters and the invariant follow automatically.

Other counters:

- **Total** — count of all volumes (tracked or not)
- **InConflictWithEligibleNodes** — volumes where the `SatisfyEligibleNodes` condition is present and not `True` (a missing condition is not counted — the volume has not been evaluated yet)
- **UsedStoragePoolNames** — sorted list of storage pool names referenced by volumes

> **Note:** all counters are always computed. The rollout counters are never nil: the categories
> are exhaustive, so "we do not know" is expressed as `pendingObservation`, not as a missing value.

## Managed Metadata

| Type | Key | Managed On | Purpose |
|------|-----|------------|---------|
| Finalizer | `sds-replicated-volume.deckhouse.io/rsc-controller` | RSC | Prevent deletion while RVs exist or RSPs reference this RSC in usedBy |
| Finalizer | `sds-replicated-volume.deckhouse.io/rsc-controller` | RSP | Prevent RSP deletion while any RSC references it |
| Finalizer | `storage.deckhouse.io/sds-replicated-volume` | StorageClass | Prevent SC deletion by external actors while RSC exists |
| Label | `storage.deckhouse.io/managed-by=sds-replicated-volume` | StorageClass | Mark SC as managed by this controller |
| Annotation | `storage.deckhouse.io/volumesnapshotclass=sds-replicated-volume` | StorageClass | Name the module's VolumeSnapshotClass for snapshots of the SC volumes (the storage-foundation VolumeSnapshot webhook defaults `volumeSnapshotClassName` from it); set only when `spec.storage.type` is `LVMThin`, a value set by hand is replaced, and the annotation is removed from the SC of thick volumes |
| Status field | `status.phase` | RSC | Operational state summary |
| Status field | `status.message` | RSC | Human-readable description of the current phase |

## Watches

| Resource | Events | Handler |
|----------|--------|---------|
| RSC | For() (primary) | — |
| RSP | Generation change, EligibleNodesRevision change, Ready condition change | mapRSPToRSC (includes usedBy names for orphan cleanup) |
| RV | metadata.generation change (condition freshness is generation-relative), spec.replicatedStorageClassName change, status.ConfigurationGeneration / status.ConfigurationObservedGeneration change, ConfigurationReady/SatisfyEligibleNodes/MembershipLayoutConverged condition changes | rvEventHandler |

## Indexes

| Index | Field | Purpose |
|-------|-------|---------|
| `IndexFieldRSCByStoragePool` | `spec.storagePool` | Find RSCs referencing an RSP (migration from deprecated field) |
| `IndexFieldRSCByStatusStoragePoolName` | `status.storagePoolName` | Find RSCs using an RSP (auto-generated) |
| `IndexFieldRVByReplicatedStorageClassName` | `spec.replicatedStorageClassName` | Find RVs referencing an RSC |
| `IndexFieldRSPByUsedByRSCName` | `status.usedBy.replicatedStorageClassNames` | Find RSPs referencing an RSC (for cleanup) |

## Data Flow

```mermaid
flowchart TD
    subgraph inputs [Inputs]
        RSCSpec[RSC.spec]
        RSP[RSP.status]
        RVs[ReplicatedVolumes]
    end

    subgraph reconcilers [Reconcilers]
        ReconcileDefaults[reconcileDefaults]
        ReconcileRSP[reconcileRSP]
        EnsureStoragePool[ensureStoragePool]
        EnsureConfig[ensureConfiguration]
        EnsureVols[ensureVolumeSummaryAndConditions]
        EnsurePhaseMsg[ensurePhaseAndMessage]
    end

    subgraph status [Status Output]
        StoragePoolName[status.storagePoolName]
        StoragePoolGen[status.storagePoolBasedOnGeneration]
        EligibleRev[status.storagePoolEligibleNodesRevision]
        Config[status.configuration]
        ConfigGen[status.configurationGeneration]
        Conds[status.conditions]
        Vol[status.volumes]
        PhaseField[status.phase]
        MessageField[status.message]
    end

    RSCSpec --> ReconcileDefaults
    ReconcileDefaults -->|"Fills nil fields, patches spec"| RSCSpec

    RSCSpec --> ReconcileRSP
    ReconcileRSP -->|Creates/updates| RSP

    RSCSpec --> EnsureStoragePool
    RSP --> EnsureStoragePool
    EnsureStoragePool --> StoragePoolName
    EnsureStoragePool --> StoragePoolGen
    EnsureStoragePool -->|StoragePoolReady| Conds

    RSCSpec --> EnsureConfig
    RSP --> EnsureConfig
    EnsureConfig --> Config
    EnsureConfig --> ConfigGen
    EnsureConfig --> EligibleRev
    EnsureConfig -->|Ready| Conds

    RSCSpec --> EnsureVols
    RVs --> EnsureVols
    EnsureVols --> Vol
    EnsureVols -->|ConfigurationRolledOut| Conds
    EnsureVols -->|VolumesSatisfyEligibleNodes| Conds

    Conds --> EnsurePhaseMsg
    Vol --> EnsurePhaseMsg
    EnsurePhaseMsg --> PhaseField
    EnsurePhaseMsg --> MessageField
```

---

## Detailed Algorithms

### reconcileDefaults Details

**Purpose:** Fills controller-managed optional spec fields with default values when they are nil. This handles both old RSCs created before these fields existed and new RSCs that omit them. After this step, `systemNetworkNames`, `configurationRolloutStrategy`, `eligibleNodesConflictResolutionStrategy`, and `eligibleNodesPolicy` are guaranteed non-nil.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileDefaults]) --> Check{Any nil?}
    Check -->|No| Skip([Continue])
    Check -->|Yes| FillDefaults[applySpecDefaults]
    FillDefaults --> PatchSpec[Patch RSC main resource]
    PatchSpec -->|Error| Fail([Fail])
    PatchSpec --> End([Continue])
```

**Default values:**

| Field | Default |
|-------|---------|
| `systemNetworkNames` | `["Internal"]` |
| `configurationRolloutStrategy` | `{type: RollingUpdate, rollingUpdate: {maxParallel: 5}}` |
| `eligibleNodesConflictResolutionStrategy` | `{type: RollingRepair}` |
| `eligibleNodesPolicy` | `{notReadyGracePeriod: 10m}` |

### ensureStoragePool Details

**Purpose:** Updates `status.storagePoolName`, `status.storagePoolBasedOnGeneration`, and the `StoragePoolReady` condition.

**Algorithm:**

```mermaid
flowchart TD
    Start([ensureStoragePool]) --> ApplyPool[Apply storagePoolName and generation]
    ApplyPool --> CheckRSP{RSP exists?}
    CheckRSP -->|No| SetNotFound[StoragePoolReady=False StoragePoolNotFound]
    CheckRSP -->|Yes| CopyCondition[Copy Ready condition from RSP]
    SetNotFound --> End([Return changed])
    CopyCondition --> End
```

**Data Flow:**

| Input | Output |
|-------|--------|
| `targetStoragePoolName` | `status.storagePoolName` |
| `rsc.Generation` | `status.storagePoolBasedOnGeneration` |
| `rsp.Ready` condition | `StoragePoolReady` condition |

### ensureConfiguration Details

**Purpose:** Validates eligible nodes against topology and FTT/GMDR requirements, updates `status.configuration`, `status.configurationGeneration`, `status.storagePoolEligibleNodesRevision`, and the `Ready` condition.

**Algorithm:**

```mermaid
flowchart TD
    Start([ensureConfiguration]) --> CheckGen{StoragePoolBasedOnGeneration == Generation?}
    CheckGen -->|No| Panic[PANIC: caller bug]
    CheckGen -->|Yes| CheckSPReady{StoragePoolReady == True?}
    CheckSPReady -->|No| AcceptedSP{Config in sync?}
    AcceptedSP -->|Yes| SetDegradedSP[Ready=False Degraded]
    AcceptedSP -->|No| SetWaiting[Ready=False WaitingForStoragePool]
    SetDegradedSP --> End([Return])
    SetWaiting --> End
    CheckSPReady -->|Yes| NeedsValidation{Revision changed OR config not in sync?}
    NeedsValidation -->|Yes| Validate[Validate eligible nodes]
    NeedsValidation -->|No| CheckConfigSync
    Validate -->|Invalid| AcceptedEN{Config in sync?}
    AcceptedEN -->|Yes| SetDegradedEN[Ready=False Degraded]
    AcceptedEN -->|No| SetInvalid[Ready=False InsufficientEligibleNodes]
    SetDegradedEN --> End
    SetInvalid --> End
    Validate -->|Valid| UpdateRevision[Update StoragePoolEligibleNodesRevision if changed]
    UpdateRevision --> CheckConfigSync{ConfigurationGeneration == Generation?}
    CheckConfigSync -->|Yes| ReAssertReady[Re-assert Ready=True]
    ReAssertReady --> End
    CheckConfigSync -->|No| ApplyConfig[Apply new configuration]
    ApplyConfig --> SetReady[Ready=True]
    SetReady --> End
```

**Data Flow:**

| Input | Output |
|-------|--------|
| `rsp.Status.EligibleNodes` | Validated against topology and FTT/GMDR |
| `rsp.Status.EligibleNodesRevision` | `status.storagePoolEligibleNodesRevision` |
| `rsc.Spec` (topology, FTT/GMDR, etc.) | `status.configuration` |
| `rsc.Generation` | `status.configurationGeneration` |
| Validation result | `Ready` condition |

### ensureVolumeSummaryAndConditions Details

**Purpose:** Computes volume statistics from RVs and sets `ConfigurationRolledOut` and `VolumesSatisfyEligibleNodes` conditions.

**Algorithm:**

```mermaid
flowchart TD
    Start([ensureVolumeSummaryAndConditions]) --> ComputeSummary[Compute volume summary from RVs]
    ComputeSummary --> ApplySummary[Apply summary to status.volumes]

    ApplySummary --> CheckConflicts{InConflictWithEligibleNodes > 0?}
    CheckConflicts -->|Yes| CheckResolutionStrategy{RollingRepair enabled?}
    CheckResolutionStrategy -->|Yes| SetConflictInProgress[VolumesSatisfyEligibleNodes=False ConflictResolutionInProgress]
    CheckResolutionStrategy -->|No| SetManualResolution[VolumesSatisfyEligibleNodes=False ManualConflictResolution]
    CheckConflicts -->|No| SetAllSatisfy[VolumesSatisfyEligibleNodes=True]

    SetConflictInProgress --> CheckPending
    SetManualResolution --> CheckPending
    SetAllSatisfy --> CheckPending

    CheckPending{PendingObservation > 0?}
    CheckPending -->|Yes| SetNotObserved[ConfigurationRolledOut=Unknown]
    SetNotObserved --> End([Return])
    CheckPending -->|No| CheckStale{StaleConfiguration > 0?}

    CheckStale -->|Yes| CheckRolloutStrategy{RollingUpdate enabled?}
    CheckRolloutStrategy -->|Yes| SetRolloutInProgress[ConfigurationRolledOut=False InProgress]
    CheckRolloutStrategy -->|No| SetRolloutDisabled[ConfigurationRolledOut=False Disabled]
    CheckStale -->|No| SetRolledOut[ConfigurationRolledOut=True]

    SetRolloutInProgress --> End
    SetRolloutDisabled --> End
    SetRolledOut --> End
```

**Data Flow:**

| Input | Output |
|-------|--------|
| RV list | `status.volumes.total` |
| RV configuration generations + tracked conditions | `status.volumes.aligned`, `staleConfiguration`, `pendingObservation` (mutually exclusive) |
| RV `SatisfyEligibleNodes` condition | `status.volumes.inConflictWithEligibleNodes` |
| RV storage pool names | `status.volumes.usedStoragePoolNames` |
| Volume counters + strategy | `ConfigurationRolledOut` condition |
| Conflict counters + strategy | `VolumesSatisfyEligibleNodes` condition |

### reconcileRSP Details

**Purpose:** Ensures the auto-generated RSP exists with proper finalizer and usedBy tracking.

**Pool identity:** the RSP name is `auto-rsp-<fnv128-hex>` of every RSC spec field that is an input
of the eligible nodes computation: `storage` (type and LVMVolumeGroups with thin pools), `zones`,
`nodeLabelSelector`, `systemNetworkNames` and `eligibleNodesPolicy.notReadyGracePeriod`
(`computeStoragePoolChecksum`). Classes share a pool only if all of them match, and a change to
any of them moves the class to a new pool: the volumes are rolled out to it according to
`configurationRolloutStrategy`, and the previous pool is released once no volume uses it.

The name is computed once per `metadata.generation` and cached in `status.storagePoolName`
(`computeTargetStoragePool`). A module update that changes the name format (for example, adding a
field to the checksum) therefore does not rename the pools of existing classes: a class moves to
the new name on its next spec change of **any** field, including fields outside the pool identity
such as `reclaimPolicy` or `replication`.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileRSP]) --> GetRSP[Get RSP by name]
    GetRSP -->|Error| Fail([Fail])
    GetRSP -->|Not found| CreateRSP[Create new RSP]
    CreateRSP -->|AlreadyExists| Requeue([DoneAndRequeue])
    CreateRSP -->|Other error| Fail
    CreateRSP --> CheckFinalizer
    GetRSP -->|Found| CheckFinalizer{Has finalizer?}

    CheckFinalizer -->|No| AddFinalizer[Add finalizer + Patch main]
    AddFinalizer -->|Error| Fail
    AddFinalizer --> CheckUsedBy
    CheckFinalizer -->|Yes| CheckUsedBy{RSC in usedBy?}

    CheckUsedBy -->|No| AddUsedBy[Add to usedBy + Patch status]
    AddUsedBy -->|Error| Fail
    AddUsedBy --> End([Return RSP])
    CheckUsedBy -->|Yes| End
```

**Data Flow:**

| Input | Output |
|-------|--------|
| `targetStoragePoolName` | RSP lookup/creation |
| `rsc.Spec.Storage` | RSP spec (type, lvmVolumeGroups) |
| `rsc.Spec.Zones`, `NodeLabelSelector`, `SystemNetworkNames` | RSP spec |
| `rsc.Spec.EligibleNodesPolicy` | RSP spec (eligibleNodesPolicy) |
| `rsc.Name` | `status.usedBy` |

### reconcileStorageClass Details

**Purpose:** Creates or updates the Kubernetes StorageClass that corresponds to this RSC. SC name equals RSC name. When immutable spec fields differ (parameters, reclaimPolicy, volumeBindingMode), the SC is deleted and recreated — but only once an uncached, cluster-wide check (`sds-common-lib/inuse.StorageClassUsage`) confirms no PV or unbound PVC still references it; otherwise the old SC is left untouched and the RSC gets `Ready=False`/`InUse` with the blockers named in the message, requeued after a minute. A terminating RSC never creates or recreates its StorageClass. A StorageClass of another provisioner is never changed or deleted: the RSC gets `Ready=False` with reason `StorageClassConflict`, and the controller checks again after a minute, as it does not watch StorageClasses.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileStorageClass]) --> GetSC[Get SC by RSC name]
    GetSC -->|Error| Fail([Fail])
    GetSC -->|Not found| Create[Create target SC]
    Create -->|Error| Fail
    Create --> End([Continue])

    GetSC -->|Found| CheckOwn{Replicated provisioner?}
    CheckOwn -->|No| Conflict[Ready=False StorageClassConflict, patch RSC status]
    Conflict --> Requeue([Done, requeue after 1 minute])
    CheckOwn -->|Yes| CheckSpec{Spec in sync?}
    CheckSpec -->|No| CheckInUse{In use by PV/unbound PVC?}
    CheckInUse -->|Yes| InUse[Ready=False InUse, patch RSC status]
    InUse --> RequeueInUse([Done, requeue after 1 minute])
    CheckInUse -->|No| RemoveFin1[Remove finalizer from old SC]
    RemoveFin1 --> DeleteOld[Delete old SC]
    DeleteOld --> Recreate[Create target SC]
    Recreate --> End

    CheckSpec -->|Yes| CheckMeta{Metadata in sync?}
    CheckMeta -->|No| PatchMeta[Patch SC metadata]
    PatchMeta --> End
    CheckMeta -->|Yes| End
```

**Data Flow:**

| Input | Output |
|-------|--------|
| `rsc.Name` | SC name |
| `rsc.Spec.ReclaimPolicy` | `sc.ReclaimPolicy` |
| `rsc.Spec.VolumeAccess` | `sc.VolumeBindingMode` (Local/EventuallyLocal/PreferablyLocal → WaitForFirstConsumer; Any → Immediate) |
| CSI provisioner constant | `sc.Provisioner` |
| `rsc.Name` | `sc.Parameters[replicated.csi.storage.deckhouse.io/replicatedStorageClassName]` |
| `rsc.Spec.VolumeCleanup` (when set) | `sc.Parameters[replicated.csi.storage.deckhouse.io/volumeCleanup]` |
| Managed-by label + finalizer | SC metadata |

### reconcileRSP Release Details

**Purpose:** Releases an RSP that is no longer used by this RSC. Removes RSC from usedBy and deletes the RSP if no more users.

**Algorithm:**

```mermaid
flowchart TD
    Start([reconcileRSPRelease]) --> GetRSP[Get RSP by name]
    GetRSP -->|Error| Fail([Fail])
    GetRSP -->|Not found| End([Continue])
    GetRSP -->|Found| CheckUsedBy{RSC in usedBy?}

    CheckUsedBy -->|No| End
    CheckUsedBy -->|Yes| RemoveUsedBy[Remove RSC from usedBy + Patch status]
    RemoveUsedBy -->|Error| Fail

    RemoveUsedBy --> CheckEmpty{usedBy empty?}
    CheckEmpty -->|No| End
    CheckEmpty -->|Yes| CheckFinalizer{Has finalizer?}

    CheckFinalizer -->|Yes| RemoveFinalizer[Remove finalizer + Patch main]
    RemoveFinalizer -->|Error| Fail
    RemoveFinalizer --> DeleteRSP[Delete RSP]
    CheckFinalizer -->|No| DeleteRSP

    DeleteRSP -->|Error| Fail
    DeleteRSP --> End
```

**Data Flow:**

| Input | Action |
|-------|--------|
| `rspName` | RSP lookup |
| `rscName` | Remove from `status.usedBy.replicatedStorageClassNames` |
| Empty usedBy | Triggers RSP deletion |
