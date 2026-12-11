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

const (
	// ReplicatedNodeEvictionCondBlockedType indicates that some volumes cannot move off the node through planned eviction.
	// Volumes handed off to evacuation do not make this condition True.
	ReplicatedNodeEvictionCondBlockedType                        = "Blocked"
	ReplicatedNodeEvictionCondBlockedReasonGuardBlocked          = "GuardBlocked"          // Safety guards or another layout change prevent eviction.
	ReplicatedNodeEvictionCondBlockedReasonHandedOffToEvacuation = "HandedOffToEvacuation" // False: evacuation takes over replicas and no planned eviction blockers remain.
	ReplicatedNodeEvictionCondBlockedReasonMultiple              = "Multiple"              // Volumes are blocked for different reasons.
	ReplicatedNodeEvictionCondBlockedReasonNoEligibleNode        = "NoEligibleNode"        // A replacement cannot be scheduled.
	ReplicatedNodeEvictionCondBlockedReasonNotBlocked            = "NotBlocked"            // No volumes are blocked.
	ReplicatedNodeEvictionCondBlockedReasonUnderMaintenance      = "UnderMaintenance"      // A volume is paused.
	ReplicatedNodeEvictionCondBlockedReasonWaitingForPodToLeave  = "WaitingForPodToLeave"  // The replica is attached on the evicted node.
	ReplicatedNodeEvictionCondBlockedReasonWaitingForResyncSlot  = "WaitingForResyncSlot"  // A replacement is queued for resync capacity.
)

const (
	// ReplicatedNodeEvictionCondCompletedType indicates whether the node holds no data or voting
	// replica of any volume any more. Access replicas of pods running on the node do not count.
	//
	// Reasons describe whether replicas are still left on the node.
	ReplicatedNodeEvictionCondCompletedType              = "Completed"
	ReplicatedNodeEvictionCondCompletedReasonInProgress  = "InProgress"  // Data or voting replicas are still on the node.
	ReplicatedNodeEvictionCondCompletedReasonNodeEvicted = "NodeEvicted" // No data or voting replica is left on the node.
)
