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
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/controllers/controlleroptions"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
)

// RNEControllerName is the controller name for rne_controller.
const RNEControllerName = "rne-controller"

// BuildController registers the ReplicatedNodeEviction controller with the manager.
// It reconciles ReplicatedNodeEviction objects and watches the ReplicatedVolumeReplicas whose
// placement decides eviction progress, RV move markers and blocker reports, and RSP eviction
// flags and remaining backing LLVs.
func BuildController(mgr manager.Manager) error {
	rec := NewReconciler(mgr.GetClient())
	rec.recorder = mgr.GetEventRecorder(RNEControllerName)
	rec.apiReader = mgr.GetAPIReader()

	return builder.ControllerManagedBy(mgr).
		Named(RNEControllerName).
		For(&v1alpha1.ReplicatedNodeEviction{}, builder.WithPredicates(rnePredicates()...)).
		Watches(
			&v1alpha1.ReplicatedVolumeReplica{},
			handler.EnqueueRequestsFromMapFunc(mapRVRToRNE),
			builder.WithPredicates(rvrPredicates()...),
		).
		Watches(
			&v1alpha1.ReplicatedVolume{},
			// EnqueueRequestsFromMapFunc maps both old and new objects on Update.
			handler.EnqueueRequestsFromMapFunc(mapRVToRNE),
			builder.WithPredicates(rvPredicates()...),
		).
		Watches(
			&v1alpha1.ReplicatedStoragePool{},
			// EnqueueRequestsFromMapFunc maps both old and new objects on Update.
			handler.EnqueueRequestsFromMapFunc(mapRSPToRNE),
			builder.WithPredicates(rspPredicates()...),
		).
		Watches(
			&snc.LVMLogicalVolume{},
			handler.EnqueueRequestsFromMapFunc(mapLLVToRNE),
			builder.WithPredicates(llvPredicates()...),
		).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 10,
			RateLimiter:             controlleroptions.DefaultRateLimiter(),
		}).
		Complete(rec)
}

// mapRVRToRNE maps a ReplicatedVolumeReplica event to the ReplicatedNodeEviction of its node.
// A request is named after its node, so the mapping needs no lookup: when the node has no
// request, the reconcile finds nothing and stops.
func mapRVRToRNE(_ context.Context, obj client.Object) []reconcile.Request {
	rvr, ok := obj.(*v1alpha1.ReplicatedVolumeReplica)
	if !ok || rvr == nil || rvr.Spec.NodeName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: rvr.Spec.NodeName}}}
}

// mapRVToRNE maps member and persisted move nodes to requests, including unmarked blockers
// and departing evictees. A node without an RNE is a cheap no-op reconcile.
func mapRVToRNE(_ context.Context, obj client.Object) []reconcile.Request {
	nodes := indexes.ExtractRVEvictionMoveNodeNames(obj)
	if rv, ok := obj.(*v1alpha1.ReplicatedVolume); ok && rv != nil {
		for _, member := range rv.Status.Datamesh.Members {
			if member.NodeName != "" {
				nodes = append(nodes, member.NodeName)
			}
		}
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)
	requests := make([]reconcile.Request, 0, len(nodes))
	for _, name := range nodes {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
	}
	return requests
}

// mapRSPToRNE maps a pool to the requests of its Evicting nodes. On Update both snapshots are
// mapped, so a node that lost the flag is woken too.
func mapRSPToRNE(_ context.Context, obj client.Object) []reconcile.Request {
	rsp, ok := obj.(*v1alpha1.ReplicatedStoragePool)
	if !ok || rsp == nil {
		return nil
	}
	var requests []reconcile.Request
	for _, node := range rsp.Status.EligibleNodes {
		if node.Evicting {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: node.NodeName}})
		}
	}
	return requests
}

// mapLLVToRNE wakes the node request even after the backing volume's RVR is gone.
func mapLLVToRNE(_ context.Context, obj client.Object) []reconcile.Request {
	nodes := indexes.ExtractLLVReplicatedVolumeNodeName(obj)
	if len(nodes) == 0 {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: nodes[0]}}}
}
