# rsp_controller

>
SDN-backed pools require an existing, non-deleting SystemNetwork with IPAM and a usable
SystemNetworkIP in each candidate node's NodeNetworkStatus. Network availability is not
a link-health check and does not depend on the SystemNetwork Ready condition.
NodeNetworkStatus and SystemNetwork events recalculate affected pools, including excluded
nodes. Partial exclusions are reported in Ready messages; exclusion of all candidates sets
`NoNodesWithRequiredSystemNetworks`. Eligible nodes and their revision are updated on failure too.
Watches and reads require `SDN_ENABLED=true` and both Kinds at startup; otherwise they remain
disabled until restart. Internal-only pools do not read SDN resources.

This controller manages the `ReplicatedStoragePool` status fields by aggregating information from LVMVolumeGroups, Nodes, agent Pods, and ReplicatedNodeEvictions.

## Purpose

The controller reconciles `ReplicatedStoragePool` status with:

1. **Eligible nodes** — nodes that can host volumes of this storage pool
2. **Eligible nodes revision** — for quick change detection
3. **Ready condition** — describing the current state
4. **Phase and message** — quick operational state summary (Ready / WaitingForLVMVolumeGroups / InvalidConfiguration) with human-readable detail

## Interactions

| Direction | Resource/Controller | Relationship |
|-----------|---------------------|--------------|
| ← input | LVMVolumeGroup | Reads LVGs referenced by RSP spec |
| ← input | Node | Reads nodes matching selector |
| ← input | Pod (agent) | Reads agent pod readiness |
| ← input | ReplicatedNodeEviction | Lists requests and marks their nodes as Evicting |
| → used by | rsc_controller | RSC uses `RSP.Status.EligibleNodes` for validation |
| → used by | node_controller | Reads `RSP.Status.EligibleNodes` to manage node labels |

## Algorithm

A node is eligible if **all** conditions are met:

```
eligible = matchesNodeLabelSelector
       AND matchesZones
       AND (nodeReady OR withinGracePeriod)
```

For each eligible node, the controller also records LVG readiness, agent readiness, and `Evicting`.
One List of all cluster-scoped ReplicatedNodeEvictions supplies the set of node names under eviction.
Only requests without `deletionTimestamp` count: cancellation clears the flag immediately, even
while a finalizer keeps the request object alive. A request outside the pool does not change it.

`Evicting` never removes the node from the list (grace-based exclusion is unchanged), and a change
of the flag increments `eligibleNodesRevision`. The controller never writes Node cordon.

## Reconciliation Structure

```
Reconcile (root) [In-place reconciliation]
├── getRSP                                    — fetch the RSP
├── getLVGsByRSP                              — fetch LVGs referenced by RSP
├── Validation step (details)
│   ├── validateRSPAndLVGs                    — validate RSP/LVG configuration
│   ├── NodeLabelSelector parsing             — build node selector
│   └── Zones validation                      — add zone requirement
├── getSortedNodes                            — fetch nodes (filtered by selector)
├── getAgentReadiness                         — fetch agent pods and compute readiness
├── getEvictingNodeNames                       — list requests without deletionTimestamp
├── computeActualEligibleNodes (details)      — compute eligible nodes list
│   ├── buildLVGByNodeMap (details)           — map LVGs to nodes
│   └── Grace period logic (details)          — handle NotReady nodes
├── applyEligibleNodesAndIncrementRevisionIfChanged
├── applyReadyCondTrue/applyReadyCondFalse    — set Ready condition
├── applyPhase                                — set phase + message (derived from Ready condition)
└── patchRSPStatus                            — persist status changes
```

Links to detailed algorithms: [`Validation`](#validation-details), [`computeActualEligibleNodes`](#computeactualeligiblenodes-details), [`buildLVGByNodeMap`](#buildlvgbynodemap-details), [`Grace Period Logic`](#grace-period-logic-details)

## Algorithm Flow

High-level overview of the reconciliation flow. See [Detailed Algorithms](#detailed-algorithms) for step-specific diagrams.

```mermaid
flowchart TD
    Start([Reconcile]) --> GetRSP[Get RSP]
    GetRSP -->|NotFound| Done1([Done])
    GetRSP --> GetLVGs[Get LVGs by RSP]

    GetLVGs --> Validate[Validate LVGs, Selector, Zones]
    Validate -->|Invalid| SetFalse["Ready=False + phase + Patch"]
    SetFalse --> Done2([Done])

    Validate -->|Valid| GetInputs["Get Nodes + Agent Readiness + Evicting Nodes"]
    GetInputs --> Compute[computeActualEligibleNodes]
    Compute --> Apply["Apply eligible nodes +<br/>Ready=True + phase"]

    Apply --> PatchDecision{Changed?}
    PatchDecision -->|Yes| Patch[Patch status]
    PatchDecision -->|No| GraceCheck
    Patch --> GraceCheck{Grace period expiration?}

    GraceCheck -->|Yes| Requeue([RequeueAfter])
    GraceCheck -->|No| Done3([Done])
```

## Conditions

### Ready

Indicates whether the storage pool eligible nodes have been calculated successfully.

| Status | Reason | When |
|--------|--------|------|
| True | Ready | Eligible nodes calculated successfully |
| False | LVMVolumeGroupNotFound | Some LVMVolumeGroups not found |
| False | InvalidLVMVolumeGroup | RSP/LVG validation failed (e.g., thin pool not found) |
| False | InvalidNodeLabelSelector | NodeLabelSelector or Zones parsing failed |

A status patch that changes the status or the reason of Ready records one Kubernetes Event on the
RSP (`patchRSPStatus`, `conditions.RecordTransition` of sds-common-lib): `Warning` when Ready turns
False, `Normal` otherwise, with the reason of the condition. A change of the message alone — the
count of eligible nodes — records nothing. The RSP is cluster-scoped, so its Events are in the
`default` namespace.

### Phase

Quick operational state summary. Set by `applyPhase` alongside the Ready condition.

| Phase | When |
|-------|------|
| Ready | Eligible nodes calculated successfully |
| WaitingForLVMVolumeGroups | Referenced LVGs not found |
| InvalidConfiguration | Validation failed (LVG, selector, or zones) |

Message is passthrough from the Ready condition message.

## Eligible Nodes Details

A node is considered eligible for an RSP if **all** conditions are met (AND):

1. **NodeLabelSelector** — if the RSP has `nodeLabelSelector` specified, the node must match this selector; if not specified, the condition is satisfied for any node

2. **Zones** — if the RSP has `zones` specified, the node's `topology.kubernetes.io/zone` label must be in that list; if `zones` is not specified, the condition is satisfied for any node

3. **Ready status** — if the node has been `NotReady` longer than `spec.eligibleNodesPolicy.notReadyGracePeriod`, it is excluded from the eligible nodes list

> **Note:** Nodes are filtered by NodeLabelSelector and Zones before being passed to the eligible nodes computation. Nodes without matching LVMVolumeGroups are still included as they can serve as client-only or tiebreaker nodes.

For each eligible node, the controller records:

- **NodeName** — Kubernetes node name
- **ZoneName** — from `topology.kubernetes.io/zone` label
- **NodeReady** — current node readiness status
- **Unschedulable** — from `node.spec.unschedulable`
- **Evicting** — a non-deleting ReplicatedNodeEviction references this node
- **AgentReady** — whether the sds-replicated-volume agent pod on this node is ready
- **LVMVolumeGroups** — list of matching LVGs with:
  - **Name** — LVMVolumeGroup resource name
  - **ThinPoolName** — thin pool name (for LVMThin storage pools)
  - **Unschedulable** — from `storage.deckhouse.io/lvmVolumeGroupUnschedulable` annotation
  - **Ready** — LVG Ready condition status (and thin pool ready status for LVMThin)

## Managed Metadata

This controller manages `RSP.Status` fields only and does not create external labels, annotations, or finalizers.

| Type | Key | Managed On | Purpose |
|------|-----|------------|---------|
| Status field | `status.eligibleNodes` | RSP | List of eligible nodes |
| Status field | `status.eligibleNodesRevision` | RSP | Change detection counter |
| Status field | `status.conditions[Ready]` | RSP | Controller health condition |
| Status field | `status.phase` | RSP | Operational state summary |
| Status field | `status.message` | RSP | Human-readable detail (Ready condition message) |

## Watches

| Resource | Events | Handler |
|----------|--------|---------|
| ReplicatedStoragePool | Generation changes | Direct (primary) |
| ReplicatedNodeEviction | Create, Delete, presence of deletionTimestamp changes; status updates ignored | Index by eligible node name |
| Node | Label changes, Ready condition, spec.unschedulable | Index + selector matching |
| LVMVolumeGroup | Generation, unschedulable annotation, Ready condition, ThinPools[].Ready | Index by LVG name |
| Pod (agent) | Ready condition changes, namespace + label filter | Index by node name |

A request maps only to pools already containing its node. Nodes added later pick up the flag
from the full request List during normal pool reconciliation.

## Indexes

| Index | Field | Purpose |
|-------|-------|---------|
| RSP by eligible node name | `status.eligibleNodes[].nodeName` | Find RSPs where a node is eligible |
| RSP by LVMVolumeGroup name | `spec.lvmVolumeGroups[].name` | Find RSPs referencing a specific LVG |

## Data Flow

```mermaid
flowchart TD
    subgraph inputs [Inputs]
        RSP[RSP.spec]
        Nodes[Nodes]
        LVGs[LVMVolumeGroups]
        AgentPods[Agent Pods]
        RNE[ReplicatedNodeEvictions]
    end

    subgraph compute [Compute]
        BuildSelector[Build node selector<br>from NodeLabelSelector + Zones]
        BuildLVGMap[buildLVGByNodeMap]
        GetAgent[getAgentReadiness]
        GetEvicting[getEvictingNodeNames]
        ComputeEligible[computeActualEligibleNodes]
    end

    subgraph status [Status Output]
        EN[status.eligibleNodes]
        ENRev[status.eligibleNodesRevision]
        Conds[status.conditions]
        PhaseMsg["status.phase + status.message"]
    end

    RSP --> BuildSelector
    RSP --> BuildLVGMap
    Nodes --> BuildSelector
    BuildSelector -->|filtered nodes| ComputeEligible

    LVGs --> BuildLVGMap
    BuildLVGMap --> ComputeEligible

    AgentPods --> GetAgent
    GetAgent --> ComputeEligible
    RNE --> GetEvicting
    GetEvicting --> ComputeEligible

    ComputeEligible --> EN
    ComputeEligible --> ENRev
    ComputeEligible -->|Ready| Conds
    Conds --> PhaseMsg
```

---

## Detailed Algorithms

### Validation Details

**Purpose:** Validates RSP configuration before computing eligible nodes. Sets `Ready=False` and exits early on any validation failure.

**Algorithm:**

```mermaid
flowchart TD
    Start([Validation]) --> CheckLVGs{All LVGs found?}
    CheckLVGs -->|No| LVGNotFound[Ready=False LVMVolumeGroupNotFound]
    LVGNotFound --> Exit1([Exit])

    CheckLVGs -->|Yes| ValidateRSP[validateRSPAndLVGs]
    ValidateRSP -->|Invalid| InvalidLVG[Ready=False InvalidLVMVolumeGroup]
    InvalidLVG --> Exit2([Exit])

    ValidateRSP -->|Valid| ParseSelector[Parse NodeLabelSelector]
    ParseSelector -->|Error| InvalidSelector[Ready=False InvalidNodeLabelSelector]
    InvalidSelector --> Exit3([Exit])

    ParseSelector -->|OK| ParseZones[Parse Zones as label requirement]
    ParseZones -->|Error| InvalidZones[Ready=False InvalidNodeLabelSelector]
    InvalidZones --> Exit4([Exit])

    ParseZones -->|OK| Success([Continue to computation])
```

**Validation checks:**

| Check | Condition | Reason |
|-------|-----------|--------|
| LVG existence | All `spec.lvmVolumeGroups[].name` must exist | `LVMVolumeGroupNotFound` |
| ThinPool reference | For LVMThin: `thinPoolName` must exist in LVG spec | `InvalidLVMVolumeGroup` |
| NodeLabelSelector | Must be valid `metav1.LabelSelector` | `InvalidNodeLabelSelector` |
| Zones | Must be valid values for `topology.kubernetes.io/zone` | `InvalidNodeLabelSelector` |

### computeActualEligibleNodes Details

**Purpose:** Computes the list of eligible nodes for an RSP. Also returns the earliest grace period expiration time for requeue scheduling.

**Precondition:** Input `nodes` are already pre-filtered by NodeLabelSelector and Zones.

**Algorithm:**

```mermaid
flowchart TD
    Start([computeActualEligibleNodes]) --> BuildLVGMap[buildLVGByNodeMap]
    BuildLVGMap --> GetGrace[Get gracePeriod from spec]

    GetGrace --> LoopStart{For each node}
    LoopStart -->|Done| Return([Return eligibleNodes, earliestExpiration])

    LoopStart --> CheckGrace["nodegrace.IsReadyOrWithinGrace"]
    CheckGrace -->|NotReady beyond grace| Skip[Skip node]
    Skip --> LoopStart

    CheckGrace -->|Ready or within grace| TrackExpiration{NotReady within grace?}
    TrackExpiration -->|Yes| UpdateExpiration[Track earliest expiration]
    TrackExpiration -->|No| BuildEntry
    UpdateExpiration --> BuildEntry

    BuildEntry[Build EligibleNode entry] --> AddToResult[Add to result]
    AddToResult --> LoopStart
```

**Data Flow:**

| Input | Output |
|-------|--------|
| `rsp.Spec.EligibleNodesPolicy.NotReadyGracePeriod` | Grace period duration |
| `nodes[]` (pre-filtered) | Candidate nodes |
| `lvgs` map | LVG readiness per node |
| `agentReadyByNode` map | Agent readiness per node |
| — | `eligibleNodes[]` |
| — | `worldStateExpiresAt` (for requeue) |

**EligibleNode entry fields:**

| Field | Source |
|-------|--------|
| `NodeName` | `node.name` |
| `ZoneName` | `node.labels[topology.kubernetes.io/zone]` |
| `NodeReady` | From grace period check |
| `Unschedulable` | `node.spec.unschedulable` |
| `AgentReady` | `agentReadyByNode[nodeName]` |
| `LVMVolumeGroups` | From `buildLVGByNodeMap` |

### buildLVGByNodeMap Details

**Purpose:** Builds a map from node name to list of LVMVolumeGroup entries for the RSP. Used to populate `eligibleNode.LVMVolumeGroups`.

**Algorithm:**

```mermaid
flowchart TD
    Start([buildLVGByNodeMap]) --> LoopRefs{For each RSP LVG ref}
    LoopRefs -->|Done| SortResult[Sort LVGs by name per node]
    SortResult --> Return([Return map])

    LoopRefs --> LookupLVG[Lookup LVG in lvgs map]
    LookupLVG -->|Not found| SkipLVG[Skip]
    SkipLVG --> LoopRefs

    LookupLVG -->|Found| GetNode[Get nodeName from LVG]
    GetNode -->|Empty| SkipNode[Skip]
    SkipNode --> LoopRefs

    GetNode -->|Has node| CheckReady[isLVGReady]
    CheckReady --> BuildEntry[Build LVG entry]
    BuildEntry --> AppendToNode[Append to node's list]
    AppendToNode --> LoopRefs
```

**LVG Readiness Logic (`isLVGReady`):**

| RSP Type | Ready Condition |
|----------|-----------------|
| LVM | `lvg.Ready == True` |
| LVMThin | `lvg.Ready == True` AND `lvg.Status.ThinPools[name].Ready == True` |

**Data Flow:**

| Input | Output |
|-------|--------|
| `lvgs` map (name → lvgView) | — |
| `rsp.Spec.LVMVolumeGroups[]` | — |
| `rsp.Spec.Type` | Determines readiness check |
| — | `map[nodeName][]EligibleNodeLVMVolumeGroup` |

**EligibleNodeLVMVolumeGroup fields:**

| Field | Source |
|-------|--------|
| `Name` | `lvg.Name` |
| `ThinPoolName` | `rsp.Spec.LVMVolumeGroups[].ThinPoolName` |
| `Unschedulable` | `lvg.Annotations[storage.deckhouse.io/lvmVolumeGroupUnschedulable]` |
| `Ready` | From `isLVGReady` |

### Grace Period Logic Details

**Purpose:** Implements the `spec.eligibleNodesPolicy.notReadyGracePeriod` behavior. Nodes that became `NotReady` recently are kept in the eligible list for a grace period to avoid disruption during temporary node issues.

Once a node is excluded after its grace period expires, volumes of classes using RollingRepair
can evacuate their diskful and tie-breaker members, subject to safety guards;
an absent Node qualifies too. See [Evacuation in the volume controller](../rv_controller/README.md#evacuation).

**Algorithm:**

```mermaid
flowchart TD
    Start(["nodegrace.IsReadyOrWithinGrace"]) --> GetReadyCond[Get node Ready condition]
    GetReadyCond -->|Not found| MissingReady["Ready: false, within grace,<br>expiration: zero"]

    GetReadyCond -->|Found| CheckStatus{Status == True?}
    CheckStatus -->|True| ReturnReady([Ready: true, expiration: zero])

    CheckStatus -->|False| GetTransition[Get LastTransitionTime]
    GetTransition --> CalcExpiration[expiration = transition + gracePeriod]

    CalcExpiration --> CheckExpired{"now > expiration?"}
    CheckExpired -->|Yes| ReturnExpired([Ready: false, expiration: zero, exclude from list])
    CheckExpired -->|No| ReturnWithinGrace([Ready: false, expiration: time, include with nodeReady=false])
```

**Key behaviors:**

| Node State | Action | `nodeReady` field | Requeue |
|------------|--------|-------------------|---------|
| Ready | Include | `true` | No |
| Ready condition absent | Include if other eligibility checks pass; not an evacuation candidate | `false` | No grace-period deadline |
| NotReady for at most gracePeriod (Ready=False or Unknown) | Include | `false` | Yes, at expiration time |
| NotReady longer than gracePeriod | Exclude | — | No |

**Requeue logic:**

When any node is within grace period, the controller calculates the earliest expiration time and returns `RequeueAfter` to re-reconcile when the grace period expires. This ensures nodes are removed from eligible list promptly when their grace period ends.

**Data Flow:**

| Input | Output |
|-------|--------|
| `node.Status.Conditions[Ready]` | — |
| `rsp.Spec.EligibleNodesPolicy.NotReadyGracePeriod` | — |
| `now` | — |
| — | `nodeReady` (bool) |
| — | `notReadyBeyondGrace` (bool) |
| — | `expiration` (time, zero if Ready, expired or Ready condition absent) |
