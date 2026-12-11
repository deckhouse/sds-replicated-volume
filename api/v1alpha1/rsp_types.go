/*
Copyright 2023 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"slices"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReplicatedStoragePool is a Kubernetes Custom Resource that defines a configuration for Linstor Storage-pools.
// +kubebuilder:object:generate=true
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=rsp
// +kubebuilder:metadata:labels=heritage=deckhouse
// +kubebuilder:metadata:labels=module=sds-replicated-volume
// +kubebuilder:metadata:labels=backup.deckhouse.io/cluster-config=true
// +kubebuilder:selectablefield:JSONPath=.status.phase
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description="The age of this resource"
// +kubebuilder:printcolumn:name="Message",type=string,priority=1,JSONPath=`.status.message`
type ReplicatedStoragePool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ReplicatedStoragePoolSpec   `json:"spec"`
	Status            ReplicatedStoragePoolStatus `json:"status,omitempty"`
}

// ReplicatedStoragePoolList contains a list of ReplicatedStoragePool
// +kubebuilder:object:generate=true
// +kubebuilder:object:root=true
type ReplicatedStoragePoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []ReplicatedStoragePool `json:"items"`
}

// GetStatusConditions is an adapter method to satisfy objutilv1.StatusConditionObject.
// It returns the root object's `.status.conditions`.
func (rsp *ReplicatedStoragePool) GetStatusConditions() []metav1.Condition {
	return rsp.Status.Conditions
}

// SetStatusConditions is an adapter method to satisfy objutilv1.StatusConditionObject.
// It sets the root object's `.status.conditions`.
func (rsp *ReplicatedStoragePool) SetStatusConditions(conditions []metav1.Condition) {
	rsp.Status.Conditions = conditions
}

// GetStatusPhase returns .status.phase as a string.
func (rsp *ReplicatedStoragePool) GetStatusPhase() string { return string(rsp.Status.Phase) }

// Defines desired rules for Linstor's Storage-pools.
// +kubebuilder:object:generate=true
// +structType=atomic
// +kubebuilder:validation:XValidation:rule="self.type != 'LVMThin' || self.lvmVolumeGroups.all(g, has(g.thinPoolName) && size(g.thinPoolName) > 0)",message="thinPoolName is required for each lvmVolumeGroups entry when type is LVMThin"
// +kubebuilder:validation:XValidation:rule="self.type != 'LVM' || self.lvmVolumeGroups.all(g, !has(g.thinPoolName) || size(g.thinPoolName) == 0)",message="thinPoolName must not be specified when type is LVM"
type ReplicatedStoragePoolSpec struct {
	// Defines the volumes type.
	//
	// Might be:
	// - `LVM`: For Thick.
	// - `LVMThin`: For Thin.
	// +kubebuilder:validation:Enum=LVM;LVMThin
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	Type ReplicatedStoragePoolType `json:"type"`
	// The list of LVMVolumeGroup resources whose Volume Groups/Thin-pools are used to create
	// Storage Pools in the LINSTOR backend.
	//
	// > **Caution.** Every LVMVolumeGroup resource must have the same type (Thin/Thick) as specified
	// > in the `spec.type` field.
	//
	// > The field is immutable after creation; to add LVMVolumeGroups, recreate the resource.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	LVMVolumeGroups []ReplicatedStoragePoolLVMVolumeGroups `json:"lvmVolumeGroups"`
	// Only meaningful with the new control-plane.
	//
	// Array of zones the Storage pool's volumes should be replicated in.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MaxLength=63
	// +listType=set
	// +optional
	Zones []string `json:"zones,omitempty"`
	// Only meaningful with the new control-plane.
	//
	// NodeLabelSelector filters nodes eligible for storage pool participation.
	//
	// Only nodes matching this selector can store data.
	// If not specified, all nodes with matching LVMVolumeGroups are candidates.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, e.operator in ['In', 'NotIn', 'Exists', 'DoesNotExist'])",message="matchExpressions[].operator must be one of: In, NotIn, Exists, DoesNotExist"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, (e.operator in ['Exists', 'DoesNotExist']) ? (!has(e.values) || size(e.values) == 0) : (has(e.values) && size(e.values) > 0))",message="matchExpressions[].values must be empty for Exists/DoesNotExist operators, non-empty for In/NotIn"
	// +optional
	NodeLabelSelector *metav1.LabelSelector `json:"nodeLabelSelector,omitempty"`
	// TODO(systemnetwork): When multi-network support is implemented, raise MaxItems to 10.

	// Only meaningful with the new control-plane.
	//
	// SystemNetworkNames specifies network names used for DRBD replication traffic.
	// Specify exactly one network: Internal (the node network) or a SystemNetwork name
	// in DNS-1123 subdomain format, limited to 253 characters. Defaults to Internal.
	// Temporarily immutable until network migration is supported.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="systemNetworkNames is immutable"
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.all(n, n == 'Internal' || (size(n) <= 253 && n.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')))",message="Network must be Internal or a DNS-1123 subdomain of at most 253 characters"
	// +kubebuilder:default:={"Internal"}
	// +listType=atomic
	SystemNetworkNames []string `json:"systemNetworkNames"`
	// Only meaningful with the new control-plane.
	//
	// EligibleNodesPolicy defines policies for managing eligible nodes.
	//
	// Always present with defaults.
	// +kubebuilder:default={notReadyGracePeriod: "10m"}
	EligibleNodesPolicy ReplicatedStoragePoolEligibleNodesPolicy `json:"eligibleNodesPolicy"`
}

// EligibleNodesPolicy defines policies for managing eligible nodes.
// +kubebuilder:object:generate=true
type ReplicatedStoragePoolEligibleNodesPolicy struct {
	// NotReadyGracePeriod specifies how long to wait before removing
	// a not-ready node from the eligible nodes list.
	// If the node returns after evacuation, its former replicas have already been removed.
	// Each replacement copies the entire volume through the per-node resync limiter,
	// rather than catching up with bitmap-tracked changes. A shorter grace period restores
	// redundancy sooner, but more often causes unnecessary full copies after temporary outages.
	// +kubebuilder:default="10m"
	NotReadyGracePeriod metav1.Duration `json:"notReadyGracePeriod"`
}

// ReplicatedStoragePoolType enumerates possible values for ReplicatedStoragePool spec.type field.
type ReplicatedStoragePoolType string

// ReplicatedStoragePool spec.type possible values.
// Keep these in sync with `ReplicatedStoragePoolSpec.Type` validation enum.
const (
	// ReplicatedStoragePoolTypeLVM means Thick volumes backed by LVM.
	ReplicatedStoragePoolTypeLVM ReplicatedStoragePoolType = "LVM"
	// ReplicatedStoragePoolTypeLVMThin means Thin volumes backed by LVM Thin pools.
	ReplicatedStoragePoolTypeLVMThin ReplicatedStoragePoolType = "LVMThin"
)

func (t ReplicatedStoragePoolType) String() string {
	return string(t)
}

type ReplicatedStoragePoolLVMVolumeGroups struct {
	// Selected LVMVolumeGroup resource's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-.]{0,251}[a-z0-9])?$`
	Name string `json:"name"`
	// The name of the selected Thin-pool within the LVMVolumeGroup. Required if the
	// ReplicatedStoragePool type is LVMThin.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$`
	// +optional
	ThinPoolName string `json:"thinPoolName,omitempty"`
}

// Displays current information about the state of the LINSTOR storage pool.
// +kubebuilder:object:generate=true
type ReplicatedStoragePoolStatus struct {
	// List of conditions that reflect the current state of the resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Phase is the operational state summary of the storage pool.
	// +kubebuilder:validation:Enum=Ready;WaitingForLVMVolumeGroups;InvalidConfiguration
	// +optional
	Phase ReplicatedStoragePoolPhase `json:"phase,omitempty"`
	// Message is a human-readable description of the current phase.
	//
	// Mirrors the Ready condition message.
	// +optional
	Message string `json:"message,omitempty"`

	// EligibleNodesRevision is incremented when eligible nodes change.
	// +optional
	EligibleNodesRevision int64 `json:"eligibleNodesRevision,omitempty"`
	// EligibleNodes lists nodes eligible for this storage pool.
	// +kubebuilder:validation:MaxItems=1000
	// +listType=atomic
	// +optional
	EligibleNodes []ReplicatedStoragePoolEligibleNode `json:"eligibleNodes,omitempty"`

	// UsedBy tracks which resources are using this storage pool.
	// +optional
	UsedBy ReplicatedStoragePoolUsedBy `json:"usedBy,omitempty"`
}

// ReplicatedStoragePoolUsedBy tracks resources using this storage pool.
// +kubebuilder:object:generate=true
type ReplicatedStoragePoolUsedBy struct {
	// ReplicatedStorageClassNames lists RSC names using this storage pool.
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=atomic
	// +optional
	ReplicatedStorageClassNames []string `json:"replicatedStorageClassNames,omitempty"`
}

// ReplicatedStoragePoolPhase represents the operational state of the ReplicatedStoragePool.
type ReplicatedStoragePoolPhase string

// ReplicatedStoragePool phase values.
const (
	// ReplicatedStoragePoolPhaseReady means eligible nodes are computed successfully.
	ReplicatedStoragePoolPhaseReady ReplicatedStoragePoolPhase = "Ready"
	// ReplicatedStoragePoolPhaseWaitingForLVMVolumeGroups means referenced LVGs are not found.
	ReplicatedStoragePoolPhaseWaitingForLVMVolumeGroups ReplicatedStoragePoolPhase = "WaitingForLVMVolumeGroups"
	// ReplicatedStoragePoolPhaseInvalidConfiguration means spec validation failed.
	ReplicatedStoragePoolPhaseInvalidConfiguration ReplicatedStoragePoolPhase = "InvalidConfiguration"
)

func (p ReplicatedStoragePoolPhase) String() string {
	return string(p)
}

// ReplicatedStoragePoolEligibleNode represents a node eligible for placing volumes of this storage pool.
// +kubebuilder:object:generate=true
type ReplicatedStoragePoolEligibleNode struct {
	// NodeName is the Kubernetes node name.
	// +kubebuilder:validation:MaxLength=253
	NodeName string `json:"nodeName"`
	// ZoneName is the zone this node belongs to.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	ZoneName string `json:"zoneName,omitempty"`
	// LVMVolumeGroups lists LVM volume groups available on this node.
	// +kubebuilder:validation:MaxItems=50
	// +listType=atomic
	// +optional
	LVMVolumeGroups []ReplicatedStoragePoolEligibleNodeLVMVolumeGroup `json:"lvmVolumeGroups,omitempty"`
	// Unschedulable indicates whether new volumes should not be scheduled to this node.
	Unschedulable bool `json:"unschedulable"`
	// Evicting indicates that a ReplicatedNodeEviction requests eviction of this node.
	// New data and voting replicas (Diskful, LiminalDiskful, TieBreaker, ShadowDiskful)
	// cannot be placed here; Access replicas are allowed. The node remains eligible.
	Evicting bool `json:"evicting"`
	// NodeReady indicates whether the Kubernetes node is ready.
	NodeReady bool `json:"nodeReady"`
	// AgentReady indicates whether the sds-replicated-volume agent on this node is ready.
	AgentReady bool `json:"agentReady"`
}

// ReplicatedStoragePoolEligibleNodeLVMVolumeGroup represents an LVM volume group on an eligible node.
// +kubebuilder:object:generate=true
type ReplicatedStoragePoolEligibleNodeLVMVolumeGroup struct {
	// Name is the LVMVolumeGroup resource name.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// ThinPoolName is the thin pool name (for LVMThin storage pools).
	// +kubebuilder:validation:MaxLength=128
	// +optional
	ThinPoolName string `json:"thinPoolName,omitempty"`
	// Unschedulable indicates whether new volumes should not use this volume group.
	Unschedulable bool `json:"unschedulable"`
	// Ready indicates whether the LVMVolumeGroup (and its thin pool, if applicable) is ready.
	Ready bool `json:"ready"`
}

// ──────────────────────────────────────────────────────────────────────────────
// EligibleNodesSortedIndex
//

// EligibleNodesSortedIndex provides sorted access to EligibleNodes by NodeName.
// It lazily builds a sorting index only if the input slice is not already sorted,
// avoiding allocations in the common case.
//
// Zero value is not usable; create via NewEligibleNodesSortedIndex.
//
// +kubebuilder:object:generate=false
type EligibleNodesSortedIndex struct {
	nodes   []ReplicatedStoragePoolEligibleNode
	indices []int // nil if already sorted (identity mapping)
}

// NewEligibleNodesSortedIndex creates a sorted index for the given nodes.
// If nodes are already sorted by NodeName, no allocation occurs (O(n) check only).
// If not sorted, builds and sorts an index slice (O(n log n), O(n) int allocations).
func NewEligibleNodesSortedIndex(nodes []ReplicatedStoragePoolEligibleNode) EligibleNodesSortedIndex {
	// Check if already sorted — O(n), zero allocations.
	sorted := slices.IsSortedFunc(nodes, func(a, b ReplicatedStoragePoolEligibleNode) int {
		if a.NodeName < b.NodeName {
			return -1
		}
		if a.NodeName > b.NodeName {
			return 1
		}
		return 0
	})

	if sorted {
		return EligibleNodesSortedIndex{nodes: nodes, indices: nil}
	}

	// Build index slice — O(n) allocations.
	indices := make([]int, len(nodes))
	for i := range indices {
		indices[i] = i
	}

	// Sort index by NodeName — O(n log n).
	sort.Slice(indices, func(i, j int) bool {
		return nodes[indices[i]].NodeName < nodes[indices[j]].NodeName
	})

	return EligibleNodesSortedIndex{nodes: nodes, indices: indices}
}

// Len returns the number of nodes.
func (s EligibleNodesSortedIndex) Len() int {
	return len(s.nodes)
}

// NodeName returns the node name at sorted position i.
func (s EligibleNodesSortedIndex) NodeName(i int) string {
	if s.indices == nil {
		return s.nodes[i].NodeName
	}
	return s.nodes[s.indices[i]].NodeName
}

// At returns pointer to node at sorted position i.
func (s EligibleNodesSortedIndex) At(i int) *ReplicatedStoragePoolEligibleNode {
	if s.indices == nil {
		return &s.nodes[i]
	}
	return &s.nodes[s.indices[i]]
}
