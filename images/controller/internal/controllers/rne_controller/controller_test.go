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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

var _ = Describe("mapRVRToRNE", func() {
	It("enqueues the request named after the replica's node", func() {
		rvr := &v1alpha1.ReplicatedVolumeReplica{Spec: v1alpha1.ReplicatedVolumeReplicaSpec{NodeName: "worker-2"}}
		Expect(mapRVRToRNE(context.Background(), rvr)).
			To(Equal([]reconcile.Request{{NamespacedName: client.ObjectKey{Name: "worker-2"}}}))
	})

	It("enqueues nothing for a replica not placed yet", func() {
		Expect(mapRVRToRNE(context.Background(), &v1alpha1.ReplicatedVolumeReplica{})).To(BeEmpty())
	})
})

var _ = Describe("mapRVToRNE", func() {
	It("maps each distinct marker node in stable order", func() {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{ReplicaName: "rv-2", NodeName: "worker-3"},
				{ReplicaName: "rv-0", NodeName: "worker-2"},
				{ReplicaName: "rv-1", NodeName: "worker-2"},
			},
		}}
		Expect(mapRVToRNE(context.Background(), rv)).To(Equal([]reconcile.Request{
			{NamespacedName: client.ObjectKey{Name: "worker-2"}},
			{NamespacedName: client.ObjectKey{Name: "worker-3"}},
		}))
		Expect(mapRVToRNE(context.Background(), &v1alpha1.ReplicatedVolume{})).To(BeEmpty())
		Expect(mapRVToRNE(context.Background(), &v1alpha1.ReplicatedVolumeReplica{})).To(BeEmpty())
	})

	It("maps the union of member and marker nodes in stable order without duplicates", func() {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{NodeName: "worker-3"}, {NodeName: "worker-2"}, {NodeName: ""},
			},
		}}
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{NodeName: "worker-4"}, {NodeName: "worker-1"}, {NodeName: "worker-2"}, {NodeName: "worker-1"}, {NodeName: ""},
		}
		Expect(mapRVToRNE(context.Background(), rv)).To(Equal([]reconcile.Request{
			{NamespacedName: client.ObjectKey{Name: "worker-1"}},
			{NamespacedName: client.ObjectKey{Name: "worker-2"}},
			{NamespacedName: client.ObjectKey{Name: "worker-3"}},
			{NamespacedName: client.ObjectKey{Name: "worker-4"}},
		}))
	})

	It("enqueues both old and new nodes when markers change or disappear", func() {
		oldRV := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-0", NodeName: "worker-2"}},
		}}
		newRV := oldRV.DeepCopy()
		newRV.Status.EvictionMoves[0].NodeName = "worker-3"
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer queue.ShutDown()
		h := handler.EnqueueRequestsFromMapFunc(mapRVToRNE)
		h.Update(context.Background(), event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV}, queue)
		Expect(queue.Len()).To(Equal(2))
		var names []string
		for queue.Len() > 0 {
			req, _ := queue.Get()
			names = append(names, req.Name)
			queue.Done(req)
		}
		Expect(names).To(ConsistOf("worker-2", "worker-3"))
		h.Update(context.Background(), event.UpdateEvent{ObjectOld: oldRV, ObjectNew: &v1alpha1.ReplicatedVolume{}}, queue)
		Expect(queue.Len()).To(Equal(1))
		req, _ := queue.Get()
		Expect(req.Name).To(Equal("worker-2"))
		queue.Done(req)
	})
})

var _ = Describe("mapRSPToRNE", func() {
	It("enqueues the requests of Evicting nodes only", func() {
		rsp := &v1alpha1.ReplicatedStoragePool{Status: v1alpha1.ReplicatedStoragePoolStatus{
			EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{
				{NodeName: "worker-1"}, {NodeName: "worker-2", Evicting: true}, {NodeName: "worker-3", Evicting: true},
			},
		}}
		Expect(mapRSPToRNE(context.Background(), rsp)).To(Equal([]reconcile.Request{
			{NamespacedName: client.ObjectKey{Name: "worker-2"}},
			{NamespacedName: client.ObjectKey{Name: "worker-3"}},
		}))
	})

	It("wakes a node that lost the flag through the old object on update", func() {
		oldRSP := &v1alpha1.ReplicatedStoragePool{Status: v1alpha1.ReplicatedStoragePoolStatus{
			EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: "worker-2", Evicting: true}},
		}}
		newRSP := oldRSP.DeepCopy()
		newRSP.Status.EligibleNodes[0].Evicting = false
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer queue.ShutDown()
		handler.EnqueueRequestsFromMapFunc(mapRSPToRNE).
			Update(context.Background(), event.UpdateEvent{ObjectOld: oldRSP, ObjectNew: newRSP}, queue)
		Expect(queue.Len()).To(Equal(1))
		req, _ := queue.Get()
		Expect(req.Name).To(Equal("worker-2"))
		queue.Done(req)
	})
})

var _ = Describe("mapLLVToRNE", func() {
	It("maps a backing volume without its RVR", func(ctx SpecContext) {
		llv := &snc.LVMLogicalVolume{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1alpha1.ReplicatedVolumeLabelKey: "rv-a"}},
			Status: &snc.LVMLogicalVolumeStatus{NodeName: "worker-2"}}
		Expect(mapLLVToRNE(ctx, llv)).To(Equal([]reconcile.Request{{NamespacedName: client.ObjectKey{Name: "worker-2"}}}))
	})

	It("enqueues nothing for an unindexed LLV", func(ctx SpecContext) {
		Expect(mapLLVToRNE(ctx, &snc.LVMLogicalVolume{})).To(BeEmpty())
	})
})
