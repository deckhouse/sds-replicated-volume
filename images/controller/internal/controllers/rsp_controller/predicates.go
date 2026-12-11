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

package rspcontroller

import (
	"maps"

	sdn "github.com/deckhouse/sdn/api/network.deckhouse.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	nodeutil "k8s.io/component-helpers/node/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

// nodeNetworkStatusPredicates compares published addresses and lifecycle fields only.
func nodeNetworkStatusPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.Funcs{UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
		old, okOld := e.ObjectOld.(*sdn.NodeNetworkStatus)
		newObj, okNew := e.ObjectNew.(*sdn.NodeNetworkStatus)
		if !okOld || !okNew || old == nil || newObj == nil {
			return true
		}
		return old.GetGeneration() != newObj.GetGeneration() ||
			!apiequality.Semantic.DeepEqual(old.GetDeletionTimestamp(), newObj.GetDeletionTimestamp()) ||
			!apiequality.Semantic.DeepEqual(old.Status.Addresses, newObj.Status.Addresses)
	}}}
}

// systemNetworkPredicates ignores status-only changes: addresses are observed on each node.
func systemNetworkPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.Funcs{UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
		old, okOld := e.ObjectOld.(*sdn.SystemNetwork)
		newObj, okNew := e.ObjectNew.(*sdn.SystemNetwork)
		if !okOld || !okNew || old == nil || newObj == nil {
			return true
		}
		return old.GetGeneration() != newObj.GetGeneration() ||
			!apiequality.Semantic.DeepEqual(old.GetDeletionTimestamp(), newObj.GetDeletionTimestamp())
	}}}
}

// rspPredicates returns predicates for ReplicatedStoragePool events.
// Filters to only react to generation changes (spec updates).
func rspPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.GenerationChangedPredicate{}}
}

// nodePredicates returns predicates for Node events.
// Filters to only react to:
//   - Label changes (for zone and node matching)
//   - Ready condition changes
//   - spec.unschedulable changes
func nodePredicates() []predicate.Predicate {
	return []predicate.Predicate{
		predicate.TypedFuncs[client.Object]{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				oldNode, okOld := e.ObjectOld.(*corev1.Node)
				newNode, okNew := e.ObjectNew.(*corev1.Node)
				if !okOld || !okNew || oldNode == nil || newNode == nil {
					return true
				}

				// Any label change (for zone and node matching).
				if !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) {
					return true
				}

				// Ready condition change.
				_, oldReady := nodeutil.GetNodeCondition(&oldNode.Status, corev1.NodeReady)
				_, newReady := nodeutil.GetNodeCondition(&newNode.Status, corev1.NodeReady)
				if (oldReady == nil) != (newReady == nil) ||
					(oldReady != nil && newReady != nil && oldReady.Status != newReady.Status) {
					return true
				}

				// spec.unschedulable change.
				if oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable {
					return true
				}

				return false
			},
		},
	}
}

// lvgPredicates returns predicates for LVMVolumeGroup events.
// Filters to only react to:
//   - Generation changes (spec updates, including spec.local.nodeName)
//   - Unschedulable annotation changes
//   - Ready condition status changes
//   - ThinPools[].Ready status changes
func lvgPredicates() []predicate.Predicate {
	return []predicate.Predicate{
		predicate.TypedFuncs[client.Object]{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				// Generation change (spec updates).
				if e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration() {
					return true
				}

				oldLVG, okOld := e.ObjectOld.(*snc.LVMVolumeGroup)
				newLVG, okNew := e.ObjectNew.(*snc.LVMVolumeGroup)
				if !okOld || !okNew || oldLVG == nil || newLVG == nil {
					return true
				}

				// Unschedulable annotation change.
				_, oldUnschedulable := oldLVG.Annotations[v1alpha1.LVMVolumeGroupUnschedulableAnnotationKey]
				_, newUnschedulable := newLVG.Annotations[v1alpha1.LVMVolumeGroupUnschedulableAnnotationKey]
				if oldUnschedulable != newUnschedulable {
					return true
				}

				// Ready condition status change.
				if lvgReadyConditionStatus(oldLVG) != lvgReadyConditionStatus(newLVG) {
					return true
				}

				// ThinPools[].Ready status change.
				if !areThinPoolsReadyEqual(oldLVG.Status.ThinPools, newLVG.Status.ThinPools) {
					return true
				}

				return false
			},
		},
	}
}

// lvgReadyConditionStatus returns the status of the Ready condition on an LVG.
func lvgReadyConditionStatus(lvg *snc.LVMVolumeGroup) metav1.ConditionStatus {
	if cond := meta.FindStatusCondition(lvg.Status.Conditions, "Ready"); cond != nil {
		return cond.Status
	}
	return metav1.ConditionUnknown
}

// areThinPoolsReadyEqual compares only the Ready field of thin pools by name.
func areThinPoolsReadyEqual(oldPools, newPools []snc.LVMVolumeGroupThinPoolStatus) bool {
	// Build map of name -> ready for old thin pools.
	oldReady := make(map[string]bool, len(oldPools))
	for _, tp := range oldPools {
		oldReady[tp.Name] = tp.Ready
	}

	// Check new thin pools against old.
	if len(oldPools) != len(newPools) {
		return false
	}
	for _, tp := range newPools {
		if oldReady[tp.Name] != tp.Ready {
			return false
		}
	}
	return true
}

// agentPodPredicates returns predicates for agent Pod events.
// Filters to only react to:
//   - Pods in the specified namespace with label app=agent
//   - Ready condition changes
//   - Create/Delete events
func agentPodPredicates(podNamespace string) []predicate.Predicate {
	return []predicate.Predicate{
		predicate.TypedFuncs[client.Object]{
			CreateFunc: func(e event.TypedCreateEvent[client.Object]) bool {
				pod, ok := e.Object.(*corev1.Pod)
				if !ok || pod == nil {
					return true // Be conservative on type assertion failure.
				}
				return pod.Namespace == podNamespace && pod.Labels["app"] == "agent"
			},
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				oldPod, okOld := e.ObjectOld.(*corev1.Pod)
				newPod, okNew := e.ObjectNew.(*corev1.Pod)
				if !okOld || !okNew || oldPod == nil || newPod == nil {
					return true // Be conservative on type assertion failure.
				}

				// Only care about agent pods in the target namespace.
				if newPod.Namespace != podNamespace || newPod.Labels["app"] != "agent" {
					return false
				}

				// React to Ready condition changes.
				oldReady := isPodReady(oldPod)
				newReady := isPodReady(newPod)
				return oldReady != newReady
			},
			DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool {
				pod, ok := e.Object.(*corev1.Pod)
				if !ok || pod == nil {
					return true // Be conservative on type assertion failure.
				}
				return pod.Namespace == podNamespace && pod.Labels["app"] == "agent"
			},
		},
	}
}

// isPodReady checks if a pod has the Ready condition set to True.
func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// rnePredicates reacts to eviction creation, removal, and cancellation.
// The immutable spec and status changes do not require pool reconciliation.
func rnePredicates() []predicate.Predicate {
	return []predicate.Predicate{
		predicate.Funcs{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				if e.ObjectOld == nil || e.ObjectNew == nil {
					return true
				}
				return e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
			},
			GenericFunc: func(_ event.TypedGenericEvent[client.Object]) bool { return false },
		},
	}
}
