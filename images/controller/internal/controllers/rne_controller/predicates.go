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

package rnecontroller

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
)

// rnePredicates returns predicates for ReplicatedNodeEviction events.
// Reacts to generation changes and the start of deletion; status and finalizer writes are skipped.
func rnePredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.TypedFuncs[client.Object]{
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}}
}

// rvrPredicates returns predicates for ReplicatedVolumeReplica events.
// Reacts to:
//   - Create: always (a replica appeared on a node)
//   - Update: changes to spec.nodeName, spec.type or status.backingVolume presence
//   - Delete: always (a replica left a node)
func rvrPredicates() []predicate.Predicate {
	return []predicate.Predicate{
		predicate.TypedFuncs[client.Object]{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				oldRVR, okOld := e.ObjectOld.(*v1alpha1.ReplicatedVolumeReplica)
				newRVR, okNew := e.ObjectNew.(*v1alpha1.ReplicatedVolumeReplica)
				if !okOld || !okNew || oldRVR == nil || newRVR == nil {
					return true
				}
				return oldRVR.Spec.NodeName != newRVR.Spec.NodeName ||
					oldRVR.Spec.Type != newRVR.Spec.Type ||
					(oldRVR.Status.BackingVolume == nil) != (newRVR.Status.BackingVolume == nil)
			},
		},
	}
}

// rvPredicates reacts to markers, blockers, maintenance and semantic eviction or evacuation condition changes.
// Updates map both old and new objects, waking nodes even after markers or reports disappear.
func rvPredicates() []predicate.Predicate {
	hasEvictionReport := func(obj client.Object) bool {
		rv, ok := obj.(*v1alpha1.ReplicatedVolume)
		return !ok || rv == nil || len(rv.Status.EvictionMoves) > 0 || len(rv.Status.EvictionBlockers) > 0 ||
			isEvictionOrEvacuationReason(obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType))
	}
	return []predicate.Predicate{predicate.TypedFuncs[client.Object]{
		CreateFunc: func(e event.TypedCreateEvent[client.Object]) bool { return hasEvictionReport(e.Object) },
		DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool { return hasEvictionReport(e.Object) },
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldRV, okOld := e.ObjectOld.(*v1alpha1.ReplicatedVolume)
			newRV, okNew := e.ObjectNew.(*v1alpha1.ReplicatedVolume)
			if !okOld || !okNew || oldRV == nil || newRV == nil {
				return true
			}
			if oldRV.Spec.Maintenance != newRV.Spec.Maintenance ||
				!slices.Equal(oldRV.Status.EvictionMoves, newRV.Status.EvictionMoves) ||
				!slices.Equal(oldRV.Status.EvictionBlockers, newRV.Status.EvictionBlockers) {
				return true
			}
			oldCond := obju.GetStatusCondition(oldRV, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			newCond := obju.GetStatusCondition(newRV, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			if !isEvictionOrEvacuationReason(oldCond) && !isEvictionOrEvacuationReason(newCond) {
				return false
			}
			return !obju.AreConditionsSemanticallyEqual(oldRV, newRV, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		},
	}}
}

// isEvictionOrEvacuationReason mechanically recognizes RV eviction and evacuation reports, regardless of markers.
func isEvictionOrEvacuationReason(cond *metav1.Condition) bool {
	if cond == nil {
		return false
	}
	switch cond.Reason {
	case v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionBlocked,
		v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionInProgress,
		v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonConflictResolutionBlocked,
		v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonConflictResolutionInProgress:
		return true
	default:
		return false
	}
}

// rspPredicates reacts to pools with Evicting nodes appearing or going away, and to
// EligibleNodesRevision changes, which cover the Evicting flags (see areEligibleNodesEqual in
// rsp_controller).
func rspPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.TypedFuncs[client.Object]{
		CreateFunc: func(e event.TypedCreateEvent[client.Object]) bool { return hasEvictingNode(e.Object) },
		DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool { return hasEvictingNode(e.Object) },
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldRSP, okOld := e.ObjectOld.(*v1alpha1.ReplicatedStoragePool)
			newRSP, okNew := e.ObjectNew.(*v1alpha1.ReplicatedStoragePool)
			return !okOld || !okNew || oldRSP == nil || newRSP == nil ||
				oldRSP.Status.EligibleNodesRevision != newRSP.Status.EligibleNodesRevision
		},
		GenericFunc: func(event.TypedGenericEvent[client.Object]) bool { return false },
	}}
}

// hasEvictingNode reports whether the pool marks any node Evicting.
func hasEvictingNode(obj client.Object) bool {
	rsp, ok := obj.(*v1alpha1.ReplicatedStoragePool)
	return !ok || rsp == nil || slices.ContainsFunc(rsp.Status.EligibleNodes, func(node v1alpha1.ReplicatedStoragePoolEligibleNode) bool {
		return node.Evicting
	})
}

// llvPredicates reacts to volume-label presence and actual LV node changes.
// Cleanup status alone does not unblock completion; the final Delete does.
func llvPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.TypedFuncs[client.Object]{
		CreateFunc: func(e event.TypedCreateEvent[client.Object]) bool {
			return len(indexes.ExtractLLVReplicatedVolumeNodeName(e.Object)) > 0
		},
		DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool {
			return len(indexes.ExtractLLVReplicatedVolumeNodeName(e.Object)) > 0
		},
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldLLV, okOld := e.ObjectOld.(*snc.LVMLogicalVolume)
			newLLV, okNew := e.ObjectNew.(*snc.LVMLogicalVolume)
			if !okOld || !okNew || oldLLV == nil || newLLV == nil {
				return true
			}
			return !slices.Equal(indexes.ExtractLLVReplicatedVolumeNodeName(oldLLV), indexes.ExtractLLVReplicatedVolumeNodeName(newLLV))
		},
	}}
}
