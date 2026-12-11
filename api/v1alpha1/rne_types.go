/*
Copyright 2026 Flant JSC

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
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReplicatedNodeEviction is a request to take a live node out of service for good. While the
// request exists, the node receives no new data or voting replicas, and every data or voting
// replica on it (Diskful, ShadowDiskful, TieBreaker) is replaced by a replica on another node;
// the old replica leaves only after its replacement is UpToDate. Access replicas of pods running
// on the node are not moved.
//
// The object is named after the node, so a node has at most one request. Deleting the request
// before it completes cancels the eviction; a completed request stays until it is deleted.
//
// +kubebuilder:object:generate=true
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=rne
// +kubebuilder:metadata:labels=module=sds-replicated-volume
// +kubebuilder:selectablefield:JSONPath=.spec.nodeName
// +kubebuilder:selectablefield:JSONPath=.status.phase
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.nodeName"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Remaining",type=integer,JSONPath=".status.replicas.remaining"
// +kubebuilder:printcolumn:name="Blocked",type=integer,JSONPath=".status.replicas.blocked"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.nodeName",message="metadata.name must be equal to spec.nodeName"
type ReplicatedNodeEviction struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   ReplicatedNodeEvictionSpec   `json:"spec"`
	Status ReplicatedNodeEvictionStatus `json:"status,omitempty"`
}

// ReplicatedNodeEvictionList contains a list of ReplicatedNodeEviction.
// +kubebuilder:object:generate=true
// +kubebuilder:object:root=true
type ReplicatedNodeEvictionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []ReplicatedNodeEviction `json:"items"`
}

// GetStatusConditions is an adapter method to satisfy objutilv1.StatusConditionObject.
// It returns the root object's `.status.conditions`.
func (o *ReplicatedNodeEviction) GetStatusConditions() []metav1.Condition {
	return o.Status.Conditions
}

// SetStatusConditions is an adapter method to satisfy objutilv1.StatusConditionObject.
// It sets the root object's `.status.conditions`.
func (o *ReplicatedNodeEviction) SetStatusConditions(conditions []metav1.Condition) {
	o.Status.Conditions = conditions
}

// GetStatusPhase returns .status.phase as a string.
func (o *ReplicatedNodeEviction) GetStatusPhase() string { return string(o.Status.Phase) }

// Specifies the node to evict.
// +kubebuilder:object:generate=true
// +structType=atomic
type ReplicatedNodeEvictionSpec struct {
	// Name of the node to evict. It must be equal to the name of the object.
	//
	// > Important: this field is immutable and cannot be changed after the resource is created.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeName is immutable"
	NodeName string `json:"nodeName"`
}

// Reports the progress of the eviction.
// +kubebuilder:object:generate=true
type ReplicatedNodeEvictionStatus struct {
	// Phase of the eviction. Might be:
	// - Pending (the request has not been processed yet);
	// - InProgress (data or voting replicas are still on the node);
	// - Completed (no data or voting replica of any volume is left on the node: their
	//   ReplicatedVolumeReplicas are deleted and their backing volumes and DRBD resources are
	//   torn down; Access replicas of running pods do not count).
	// +kubebuilder:validation:Enum=Pending;InProgress;Completed
	// +optional
	Phase ReplicatedNodeEvictionPhase `json:"phase,omitempty"`

	// Reason qualifies the phase. Might be:
	// - HandedOffToEvacuation (the node is gone or unavailable, and the volumes left on it are
	//   handed off to evacuation).
	// +kubebuilder:validation:Enum=HandedOffToEvacuation
	// +optional
	Reason ReplicatedNodeEvictionReason `json:"reason,omitempty"`

	// Time the eviction started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// Time the eviction completed.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// Conditions reflecting the state of the eviction.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Counters of the data and voting replicas on the node.
	// +optional
	Replicas *ReplicatedNodeEvictionReplicaCounts `json:"replicas,omitempty"`

	// Counters of the volumes that still have a data or voting replica on the node.
	// +optional
	Volumes *ReplicatedNodeEvictionVolumeCounts `json:"volumes,omitempty"`

	// Volumes whose replica on the node cannot move right now, with the reason. The list holds at
	// most 10 entries; replicas.blocked counts all of them. HandedOffToEvacuation entries
	// remain here and in replicas.blocked, but do not make the Blocked condition True.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:XValidation:rule="self.all(x, self.exists_one(y, x.volume == y.volume))",message="volume must be unique"
	// +listType=atomic
	// +optional
	BlockedVolumes []EvictionBlockedVolume `json:"blockedVolumes,omitempty"`
}

// ReplicatedNodeEvictionPhase enumerates possible values for ReplicatedNodeEviction status.phase.
type ReplicatedNodeEvictionPhase string

const (
	// ReplicatedNodeEvictionPhasePending means the request has not been processed yet.
	ReplicatedNodeEvictionPhasePending ReplicatedNodeEvictionPhase = "Pending"
	// ReplicatedNodeEvictionPhaseInProgress means data or voting replicas are still on the node.
	ReplicatedNodeEvictionPhaseInProgress ReplicatedNodeEvictionPhase = "InProgress"
	// ReplicatedNodeEvictionPhaseCompleted means no data or voting replica is left on the node.
	ReplicatedNodeEvictionPhaseCompleted ReplicatedNodeEvictionPhase = "Completed"
)

func (p ReplicatedNodeEvictionPhase) String() string { return string(p) }

// ReplicatedNodeEvictionReason enumerates possible values for ReplicatedNodeEviction status.reason.
type ReplicatedNodeEvictionReason string

const (
	// ReplicatedNodeEvictionReasonHandedOffToEvacuation means the node is gone or unavailable and
	// the volumes left on it are handed off to evacuation.
	ReplicatedNodeEvictionReasonHandedOffToEvacuation ReplicatedNodeEvictionReason = "HandedOffToEvacuation"
)

func (r ReplicatedNodeEvictionReason) String() string { return string(r) }

// ReplicatedNodeEvictionReplicaCounts counts the data and voting replicas on the evicted node.
// +kubebuilder:object:generate=true
// +structType=atomic
type ReplicatedNodeEvictionReplicaCounts struct {
	// Number of data and voting replicas on the node when the eviction started.
	// +kubebuilder:validation:Minimum=0
	Initial int32 `json:"initial"`

	// Number of data and voting replicas still on the node.
	// +kubebuilder:validation:Minimum=0
	Remaining int32 `json:"remaining"`

	// Number of replicas on the node whose replacement is being created or synchronized.
	// +kubebuilder:validation:Minimum=0
	InProgress int32 `json:"inProgress"`

	// Number of replicas on the node that cannot move right now; see blockedVolumes.
	// +kubebuilder:validation:Minimum=0
	Blocked int32 `json:"blocked"`
}

// ReplicatedNodeEvictionVolumeCounts counts the volumes with a data or voting replica on the
// evicted node.
// +kubebuilder:object:generate=true
// +structType=atomic
type ReplicatedNodeEvictionVolumeCounts struct {
	// Number of volumes that still have a data or voting replica on the node.
	// +kubebuilder:validation:Minimum=0
	Remaining int32 `json:"remaining"`
}

// A volume whose replica on the evicted node cannot move right now.
// +kubebuilder:object:generate=true
type EvictionBlockedVolume struct {
	// Name of the ReplicatedVolume.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=120
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z.+_-]*$`
	Volume string `json:"volume"`

	// Name of the ReplicatedVolumeReplica on the evicted node.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=123
	// +kubebuilder:validation:Pattern=`^.+-([0-9]|[12][0-9]|3[01])$`
	Replica string `json:"replica"`

	// Why the replica cannot move. Might be:
	// - NoEligibleNode (no node can take the replacement; the message carries the scheduler summary);
	// - WaitingForResyncSlot (the replacement waits for a free resync slot);
	// - WaitingForPodToLeave (the volume uses volumeAccess=Local and a pod still runs on the node);
	// - UnderMaintenance (the volume is paused with spec.maintenance);
	// - GuardBlocked (the volume does not allow the membership change yet);
	// - HandedOffToEvacuation (the node is unavailable, and evacuation takes the volume over).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=NoEligibleNode;WaitingForResyncSlot;WaitingForPodToLeave;UnderMaintenance;GuardBlocked;HandedOffToEvacuation
	Reason EvictionBlockReason `json:"reason"`

	// Human-readable details: what blocks the replica and what to do about it.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
}

// TruncateEvictionMessage bounds eviction status messages and event notes to 1024 bytes
// without splitting a UTF-8 rune, adding "..." when truncated. conditions.TruncateMessage
// has a different limit (32768 characters); conditions.truncateEventNote is unexported.
func TruncateEvictionMessage(message string) string {
	const maxBytes = 1024
	if len(message) <= maxBytes {
		return message
	}
	const ellipsis = "..."
	cut := maxBytes - len(ellipsis)
	for !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + ellipsis
}
