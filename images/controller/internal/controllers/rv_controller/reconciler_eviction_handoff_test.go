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

package rvcontroller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

// newEvictionHandoffFixture has one dead evictee (the last member), a joined
// replacement (the first member), and no Evicting flag after pool exclusion.
func newEvictionHandoffFixture(ftt, gmdr byte, diskful int) evacuationFixture {
	f := newEvacuationFixture(diskful, 1)
	f.rv.Status.Configuration.FailuresToTolerate = ftt
	f.rv.Status.Configuration.GuaranteedMinimumDataRedundancy = gmdr
	f.rv.Status.BaselineGuaranteedMinimumDataRedundancy = gmdr
	f.rv.Status.Datamesh.QuorumMinimumRedundancy = gmdr + 1
	f.rsc.Status.Configuration = f.rv.Status.Configuration.DeepCopy()
	f.rsc.Spec.EligibleNodesConflictResolutionStrategy = &v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair}
	evictee := f.rvrs[diskful-1]
	f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{
		ReplicaName: evictee.Name, NodeName: evictee.Spec.NodeName, ReplacementName: f.rvrs[0].Name,
	}}
	return f
}

var _ = Describe("Root Reconcile eviction handoff", func() {
	DescribeTable("publishes every actual evacuee without an eviction request", func(ctx SpecContext, missingNode bool) {
		f := newEvacuationFixture(3, 2)
		f.rsc.Spec.EligibleNodesConflictResolutionStrategy = &v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair}
		if missingNode {
			f.nodes = f.nodes[:1]
		}
		updated, _ := f.run(ctx, f.start())
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(condition).NotTo(BeNil())
		Expect(updated.Status.Datamesh.Members).To(HaveLen(3), "the evacuation guard still blocks removal")
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var want []v1alpha1.ReplicatedVolumeEvictionBlocker
		for _, id := range []int{1, 2} {
			cause := fmt.Sprintf("node node-%d has been NotReady longer than the 1m0s grace period", id)
			if missingNode {
				cause = fmt.Sprintf("Node node-%d does not exist", id)
			}
			want = append(want, v1alpha1.ReplicatedVolumeEvictionBlocker{
				ReplicaName: fmt.Sprintf("rv-1-%d", id), Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation,
				Message: "handed off to evacuation: " + cause + "; " + condition.Message,
			})
		}
		Expect(updated.Status.EvictionBlockers).To(Equal(want))
	}, Entry("missing Node", true), Entry("NotReady beyond grace", false))

	DescribeTable("keeps the handoff while an evacuated replica still has an RVR", func(ctx SpecContext, missingNode, recovered bool) {
		f := newEvacuationFixture(3, 1)
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rv.Status.EvacuatedReplicas = []string{"rv-1-2"}
		cause := "handed off to evacuation: node node-2 has been NotReady longer than the 1m0s grace period"
		if missingNode {
			f.nodes = f.nodes[:2]
			cause = "handed off to evacuation: Node node-2 does not exist"
		}
		if recovered {
			f.nodes[2].Status.Conditions[0].Status = corev1.ConditionTrue
			f.rsc.Spec.EligibleNodesConflictResolutionStrategy = &v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionManual}
			cause = "replica rv-1-2 was already removed from datamesh by evacuation from node node-2; waiting for RVR cleanup"
		}
		rec := f.start()
		// Settle the initial RVR cleanup and metadata writes before reading the RV report.
		f.run(ctx, rec)
		for range 2 {
			updated, _ := f.run(ctx, rec)
			Expect(updated.Status.EvacuatedReplicas).To(ContainElement("rv-1-2"))
			Expect(updated.Status.Datamesh.FindMemberByName("rv-1-2")).To(BeNil())
			condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(condition).NotTo(BeNil())
			Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
				ReplicaName: "rv-1-2", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation,
				Message: cause + "; " + condition.Message,
			}}))
		}
		var old v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &old)).To(Succeed())
		obju.RemoveFinalizer(&old, v1alpha1.RVRControllerFinalizer)
		Expect(rec.cl.Update(ctx, &old)).To(Succeed())
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionBlockers).To(BeEmpty(), "a departed RVR no longer needs a handoff entry")
	}, Entry("missing Node", true, false), Entry("NotReady beyond grace", false, false), Entry("recovered Node and Manual after evacuation", false, true))

	It("publishes a handoff even when the resulting placement is satisfied", func(ctx SpecContext) {
		f := newEvictionHandoffFixture(1, 1, 4)
		f.rv.Status.EvictionMoves = nil
		updated, _ := f.run(ctx, f.start())
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: "rv-1-3", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation,
			Message: "handed off to evacuation: node node-3 has been NotReady longer than the 1m0s grace period; " + condition.Message,
		}}))
	})

	expectRemovalTransitionsOnlyFor := func(rv *v1alpha1.ReplicatedVolume, names ...string) {
		GinkgoHelper()
		for _, transition := range rv.Status.DatameshTransitions {
			switch transition.Type {
			case v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica, v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica:
				Expect(transition.ReplicaName).To(BeElementOf(names))
			}
		}
	}

	expectRVRNotDeleting := func(ctx context.Context, cl client.Client, name string) *v1alpha1.ReplicatedVolumeReplica {
		GinkgoHelper()
		var replica v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKey{Name: name}, &replica)).To(Succeed())
		Expect(replica.DeletionTimestamp).To(BeNil(), name)
		return &replica
	}

	It("evacuates the marked evictee and counts the retained replacement in the final 3D layout", func(ctx SpecContext) {
		f := newEvictionHandoffFixture(1, 1, 4)
		rec := f.start()
		var deleted []string
		rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			Expect(obj.GetName()).To(Equal("rv-1-3"), "only the evictee may be deleted on any pass")
			deleted = append(deleted, obj.GetName())
			return cl.Delete(ctx, obj, opts...)
		}})
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.Datamesh.FindMemberByName("rv-1-3")).To(BeNil())
		Expect(updated.Status.EvacuatedReplicas).To(ContainElement("rv-1-3"))
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		Expect(updated.Status.EvictionBlockers).To(ConsistOf(And(
			HaveField("ReplicaName", "rv-1-3"), HaveField("Reason", v1alpha1.EvictionBlockReasonHandedOffToEvacuation),
		)))
		Expect(updated.Status.DatameshTransitions).To(ContainElement(HaveField("Type", v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica)))
		for range 6 {
			for _, original := range f.rvrs[:3] {
				var replica v1alpha1.ReplicatedVolumeReplica
				Expect(rec.cl.Get(ctx, client.ObjectKeyFromObject(original), &replica)).To(Succeed())
				replica.Status.DatameshRevision = updated.Status.DatameshRevision
				Expect(rec.cl.Status().Update(ctx, &replica)).To(Succeed())
			}
			updated, _ = f.run(ctx, rec)
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves), "the evictee RVR still exists")
			Expect(updated.Status.Datamesh.Members).To(HaveLen(3))
			Expect(updated.Status.Datamesh.FindMemberByName("rv-1-0")).NotTo(BeNil())
		}
		Expect(deleted).NotTo(BeEmpty())
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(evictee.Status.Evacuated).To(Equal(new(true)))
		// Model completion of the RVR controller's child cleanup.
		obju.RemoveFinalizer(&evictee, v1alpha1.RVRControllerFinalizer)
		Expect(rec.cl.Update(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(updated.Status.Datamesh.Members).To(HaveLen(3))
		Expect(updated.Status.EffectiveLayout.UpToDateVoters).To(BeEquivalentTo(3))
		layout := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(layout).NotTo(BeNil())
		Expect(layout.Status).To(Equal(metav1.ConditionTrue))
		Expect(updated.Status.DatameshTransitions).To(BeEmpty())
	})
	It("keeps the unfinished r1 replacement while evacuation lacks a live UpToDate copy", func(ctx SpecContext) {
		f := newEvictionHandoffFixture(0, 0, 2)
		f.rvrs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		rec := f.start()
		for range 3 {
			updated, _ := f.run(ctx, rec)
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
			Expect(updated.Status.Datamesh.Members).To(HaveLen(2))
			Expect(updated.Status.EvacuatedReplicas).To(BeEmpty())
			expectRemovalTransitionsOnlyFor(updated)
			for _, replica := range f.rvrs {
				expectRVRNotDeleting(ctx, rec.cl, replica.Name)
			}
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(2))
			condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonConflictResolutionBlocked))
			Expect(condition.Message).To(ContainSubstring("no live UpToDate diskful replica would remain"))
		}
	})

	It("never falls back to the replacement or third copy while the dead evictee is within grace", func(ctx SpecContext) {
		f := newEvictionHandoffFixture(0, 0, 3)
		f.nodes[2].Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now())
		for _, rvr := range f.rvrs[:2] {
			rvr.Status.Peers = []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{{Name: "rv-1-2", ConnectionState: "Connecting"}}
		}
		f.rsp.Spec.EligibleNodesPolicy.NotReadyGracePeriod.Duration = time.Hour
		f.rsp.Status.EligibleNodes = append(f.rsp.Status.EligibleNodes, v1alpha1.ReplicatedStoragePoolEligibleNode{
			NodeName: "node-2", Evicting: true, NodeReady: false, AgentReady: false,
		})
		rec := f.start()
		for range 3 {
			updated, _ := f.run(ctx, rec)
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
			Expect(updated.Status.EvacuatedReplicas).To(BeEmpty())
			expectRemovalTransitionsOnlyFor(updated, "rv-1-2")
			for _, replica := range f.rvrs[:2] {
				expectRVRNotDeleting(ctx, rec.cl, replica.Name)
			}
			var evictee v1alpha1.ReplicatedVolumeReplica
			Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &evictee)).To(Succeed())
			Expect(evictee.DeletionTimestamp).NotTo(BeNil(), "DiskfulRemovalReadiness permits deletion despite the stale agent")
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(3))
			condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionInProgress))
		}
	})

	It("cancels a handoff by trimming the unfinished replacement and retaining the only UpToDate r1 copy", func(ctx SpecContext) {
		f := newEvictionHandoffFixture(0, 0, 2)
		f.rvrs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		// The RNE finalizer already removed the marker; the node remains outside the pool.
		f.rv.Status.EvictionMoves = nil
		rec := f.start()
		for range 3 {
			updated, _ := f.run(ctx, rec)
			Expect(updated.Status.EvictionMoves).To(BeEmpty())
			Expect(updated.Status.EvacuatedReplicas).To(BeEmpty())
			expectRemovalTransitionsOnlyFor(updated, "rv-1-0")
			Expect(updated.Status.DatameshTransitions).NotTo(ContainElement(HaveField("Type", v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica)))
			var replacement v1alpha1.ReplicatedVolumeReplica
			Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &replacement)).To(Succeed())
			Expect(replacement.DeletionTimestamp).NotTo(BeNil())
			original := expectRVRNotDeleting(ctx, rec.cl, "rv-1-1")
			Expect(original.Status.BackingVolume.State).To(Equal(v1alpha1.DiskStateUpToDate))
			Expect(updated.Status.Datamesh.FindMemberByName(original.Name)).NotTo(BeNil())
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(2), "cancellation does not start another replacement")
		}
	})
})
