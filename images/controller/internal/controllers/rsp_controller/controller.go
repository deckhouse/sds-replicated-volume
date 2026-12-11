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
	"context"
	"slices"
	"strings"

	sdn "github.com/deckhouse/sdn/api/network.deckhouse.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/controllers/controlleroptions"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/env"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/sdnavailability"
)

const RSPControllerName = "rsp-controller"

// BuildController registers the RSP controller with the manager.
// It sets up watches on ReplicatedStoragePool, Node, LVMVolumeGroup, agent Pod, and ReplicatedNodeEviction resources.
// SDN integration additionally watches NodeNetworkStatus and SystemNetwork when both Kinds are available.
func BuildController(mgr manager.Manager) error {
	cfg, err := env.GetConfig()
	if err != nil {
		return err
	}
	agentPodNamespace := cfg.PodNamespace()

	cl := mgr.GetClient()

	rec := NewReconciler(cl, mgr.GetLogger().WithName(RSPControllerName), agentPodNamespace, cfg.DataNodeSelector())
	rec.recorder = mgr.GetEventRecorder(RSPControllerName)
	rec.sdnEnabled, err = sdnavailability.Enabled(cfg.SDNEnabled(), mgr.GetRESTMapper(), mgr.GetLogger())
	if err != nil {
		return err
	}

	b := builder.ControllerManagedBy(mgr).
		Named(RSPControllerName).
		For(&v1alpha1.ReplicatedStoragePool{}, builder.WithPredicates(rspPredicates()...)).
		Watches(
			&v1alpha1.ReplicatedNodeEviction{},
			handler.EnqueueRequestsFromMapFunc(mapRNEToRSP(cl)),
			builder.WithPredicates(rnePredicates()...),
		).
		Watches(
			&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(mapNodeToRSP(cl)),
			builder.WithPredicates(nodePredicates()...),
		).
		Watches(
			&snc.LVMVolumeGroup{},
			handler.EnqueueRequestsFromMapFunc(mapLVGToRSP(cl)),
			builder.WithPredicates(lvgPredicates()...),
		).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(mapAgentPodToRSP(cl, agentPodNamespace)),
			builder.WithPredicates(agentPodPredicates(agentPodNamespace)...),
		)
	// Register neither informer when either required CRD is absent at startup.
	if rec.sdnEnabled {
		b = b.Watches(&sdn.NodeNetworkStatus{}, handler.EnqueueRequestsFromMapFunc(mapSDNToRSP(cl)), builder.WithPredicates(nodeNetworkStatusPredicates()...)).
			Watches(&sdn.SystemNetwork{}, handler.EnqueueRequestsFromMapFunc(mapSDNToRSP(cl)), builder.WithPredicates(systemNetworkPredicates()...))
	}
	return b.WithOptions(controller.Options{
		MaxConcurrentReconciles: 10,
		RateLimiter:             controlleroptions.DefaultRateLimiter(),
	}).
		Complete(rec)
}

// mapNodeToRSP maps a Node to ReplicatedStoragePool resources that are affected.
// This includes RSPs where:
// 1. Node is already in EligibleNodes (for updates/removals)
// 2. Node matches RSP's NodeLabelSelector and Zones (for potential additions)
func mapNodeToRSP(cl client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		node, ok := obj.(*corev1.Node)
		if !ok || node == nil {
			return nil
		}

		// 1. Find RSPs where this node is already in EligibleNodes (for update/removal).
		var byIndex v1alpha1.ReplicatedStoragePoolList
		if err := cl.List(ctx, &byIndex,
			client.MatchingFields{indexes.IndexFieldRSPByEligibleNodeName: node.Name},
			client.UnsafeDisableDeepCopy,
		); err != nil {
			log.FromContext(ctx).Error(err, "mapNodeToRSP: failed to list RSPs by eligible node", "node", node.Name)
			return nil
		}

		// 2. Find all RSPs to check if node could be added.
		var all v1alpha1.ReplicatedStoragePoolList
		if err := cl.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
			log.FromContext(ctx).Error(err, "mapNodeToRSP: failed to list all RSPs", "node", node.Name)
			return nil
		}

		// Collect unique RSP names that need reconciliation.
		seen := make(map[string]struct{}, len(byIndex.Items)+len(all.Items))

		// Add RSPs where node is already tracked.
		for i := range byIndex.Items {
			name := byIndex.Items[i].Name
			seen[name] = struct{}{}
		}

		// Add RSPs where node matches selector/zones (potential addition).
		nodeLabels := labels.Set(node.Labels)
		nodeZone := node.Labels[corev1.LabelTopologyZone]
		for i := range all.Items {
			rsp := &all.Items[i]
			if _, exists := seen[rsp.Name]; exists {
				continue // Already included.
			}
			if nodeMatchesRSP(rsp, nodeLabels, nodeZone) {
				seen[rsp.Name] = struct{}{}
			}
		}

		// Build requests.
		requests := make([]reconcile.Request, 0, len(seen))
		for name := range seen {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: name},
			})
		}
		return requests
	}
}

// nodeMatchesRSP checks if a node could potentially be added to RSP's EligibleNodes.
// This is a quick check based on NodeLabelSelector and Zones.
func nodeMatchesRSP(rsp *v1alpha1.ReplicatedStoragePool, nodeLabels labels.Set, nodeZone string) bool {
	// Check zones filter.
	if len(rsp.Spec.Zones) > 0 && !slices.Contains(rsp.Spec.Zones, nodeZone) {
		return false
	}

	// Check NodeLabelSelector.
	if rsp.Spec.NodeLabelSelector == nil {
		return true
	}

	selector, err := metav1.LabelSelectorAsSelector(rsp.Spec.NodeLabelSelector)
	if err != nil {
		return true // Be conservative: if we can't parse, trigger reconciliation.
	}

	return selector.Matches(nodeLabels)
}

// mapLVGToRSP maps an LVMVolumeGroup to all ReplicatedStoragePool resources that reference it.
func mapLVGToRSP(cl client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		lvg, ok := obj.(*snc.LVMVolumeGroup)
		if !ok || lvg == nil {
			return nil
		}

		// Find all RSPs that reference this LVG (using index).
		var rspList v1alpha1.ReplicatedStoragePoolList
		if err := cl.List(ctx, &rspList, client.MatchingFields{
			indexes.IndexFieldRSPByLVMVolumeGroupName: lvg.Name,
		}); err != nil {
			log.FromContext(ctx).Error(err, "mapLVGToRSP: failed to list RSPs", "lvg", lvg.Name)
			return nil
		}

		requests := make([]reconcile.Request, 0, len(rspList.Items))
		for i := range rspList.Items {
			requests = append(requests, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&rspList.Items[i]),
			})
		}
		return requests
	}
}

// mapSDNToRSP conservatively includes excluded nodes so that address additions restore eligibility.
// SystemNetwork events are scoped by reference; node address events enqueue all SDN-backed pools.
func mapSDNToRSP(cl client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		network, isNetwork := obj.(*sdn.SystemNetwork)
		if !isNetwork {
			if _, ok := obj.(*sdn.NodeNetworkStatus); !ok {
				return nil
			}
		}
		var pools v1alpha1.ReplicatedStoragePoolList
		if err := cl.List(ctx, &pools); err != nil {
			log.FromContext(ctx).Error(err, "mapping SDN event to RSPs")
			return nil
		}
		var requests []reconcile.Request
		for i := range pools.Items {
			pool := &pools.Items[i]
			if !hasSDNNetworks(pool) || (isNetwork && !slices.Contains(pool.Spec.SystemNetworkNames, network.Name)) {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
		}
		slices.SortFunc(requests, func(a, b reconcile.Request) int { return strings.Compare(a.Name, b.Name) })
		return requests
	}
}

// mapAgentPodToRSP maps an agent pod to ReplicatedStoragePool resources
// where the pod's node is in EligibleNodes.
func mapAgentPodToRSP(cl client.Client, podNamespace string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod == nil {
			return nil
		}

		// Only handle pods in the agent namespace with the agent label.
		if pod.Namespace != podNamespace {
			return nil
		}
		if pod.Labels["app"] != "agent" {
			return nil
		}

		nodeName := pod.Spec.NodeName
		if nodeName == "" {
			return nil // Pod not yet scheduled.
		}

		// Only reconcile RSPs where this node is in EligibleNodes.
		return requestsForRSPsWithEligibleNode(ctx, cl, nodeName, "mapAgentPodToRSP")
	}
}

// mapRNEToRSP maps an eviction request to pools already containing its node.
func mapRNEToRSP(cl client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		rne, ok := obj.(*v1alpha1.ReplicatedNodeEviction)
		if !ok || rne == nil {
			return nil
		}
		return requestsForRSPsWithEligibleNode(ctx, cl, rne.Spec.NodeName, "mapRNEToRSP")
	}
}

// requestsForRSPsWithEligibleNode returns requests for the RSPs whose EligibleNodes contain nodeName.
// caller names the map function in the error log.
func requestsForRSPsWithEligibleNode(ctx context.Context, cl client.Client, nodeName, caller string) []reconcile.Request {
	var rspList v1alpha1.ReplicatedStoragePoolList
	if err := cl.List(ctx, &rspList,
		client.MatchingFields{indexes.IndexFieldRSPByEligibleNodeName: nodeName},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		log.FromContext(ctx).Error(err, caller+": failed to list RSPs", "node", nodeName)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(rspList.Items))
	for i := range rspList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&rspList.Items[i]),
		})
	}
	return requests
}
