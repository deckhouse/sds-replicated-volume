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
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

// newEvictionFixture starts with a formed volume and the first D's node under eviction.
// It shares the fake-client runner with evacuation tests, but needs no dead Node or RSC.
func newEvictionFixture(ftt, gmdr byte, diskful int) evacuationFixture {
	return newEvictionFixtureWithTieBreakers(ftt, gmdr, diskful, 0)
}

func newEvictionFixtureWithTieBreakers(ftt, gmdr byte, diskful, tb int) evacuationFixture {
	rv, rvrs := convergenceFixture(gmdr, diskful, tb)
	rv.Spec.Size = resource.MustParse("10Gi")
	rv.Status.Configuration.FailuresToTolerate = ftt
	rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessPreferablyLocal
	rv.Spec.ConfigurationMode = v1alpha1.ReplicatedVolumeConfigurationModeManual
	rv.Spec.ManualConfiguration = rv.Status.Configuration.DeepCopy()
	rv.Status.ConfigurationGeneration = 1
	rv.Status.ConfigurationObservedGeneration = 1
	rv.Status.DatameshRevision = 5
	rv.Status.Datamesh.Quorum = byte(diskful/2 + 1)
	rv.Status.Datamesh.QuorumMinimumRedundancy = gmdr + 1
	rv.Status.BaselineGuaranteedMinimumDataRedundancy = gmdr
	rv.Status.Datamesh.SystemNetworkNames = []string{"Internal"}
	rv.Status.Datamesh.Size = rv.Spec.Size
	rsp := newTestRSP("test-pool")
	for i, rvr := range rvrs {
		obju.AddFinalizer(rvr, v1alpha1.RVRControllerFinalizer)
		rvr.Status.DatameshRevision = 5
		rvr.Status.Quorum = new(true)
		rvr.Status.Addresses = []v1alpha1.DRBDResourceAddressStatus{{SystemNetworkName: "Internal"}}
		rv.Status.Datamesh.Members[i].Addresses = slices.Clone(rvr.Status.Addresses)
		if rvr.Spec.Type == v1alpha1.ReplicaTypeDiskful {
			rvr.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{State: v1alpha1.DiskStateUpToDate}
			rv.Status.Datamesh.Members[i].LVMVolumeGroupName = "lvg-1"
		}
		rsp.Status.EligibleNodes = append(rsp.Status.EligibleNodes, v1alpha1.ReplicatedStoragePoolEligibleNode{
			NodeName: rvr.Spec.NodeName, NodeReady: true, Evicting: i == 0,
		})
	}
	rsp.Status.EligibleNodes = append(rsp.Status.EligibleNodes, v1alpha1.ReplicatedStoragePoolEligibleNode{NodeName: fmt.Sprintf("node-%d", diskful+tb), NodeReady: true})
	return evacuationFixture{rv: rv, rvrs: rvrs, rsp: rsp}
}

// evictionRequests supplies one live request for each flagged or marked fixture node.
func (f evacuationFixture) evictionRequests() []client.Object {
	names := make(map[string]struct{})
	for _, node := range f.rsp.Status.EligibleNodes {
		if node.Evicting {
			names[node.NodeName] = struct{}{}
		}
	}
	for _, move := range f.rv.Status.EvictionMoves {
		names[move.NodeName] = struct{}{}
	}
	var requests []client.Object
	for name := range names {
		requests = append(requests, &v1alpha1.ReplicatedNodeEviction{
			ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: name},
		})
	}
	return requests
}

func (f *evacuationFixture) withRVAOnNode(name, node string) {
	rva := newTestRVAOnNode(name, node)
	rva.Spec.ReplicatedVolumeName = f.rv.Name
	f.rvas = append(f.rvas, rva)
}

func newDiskfulToAccessTransition(name, activeStep string) v1alpha1.ReplicatedVolumeDatameshTransition {
	transition := v1alpha1.ReplicatedVolumeDatameshTransition{
		Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType,
		Group:       v1alpha1.ReplicatedVolumeDatameshTransitionGroupVotingMembership,
		ReplicaName: name, PlanID: "d-to-a/v1",
		FromReplicaType: v1alpha1.ReplicaTypeDiskful, ToReplicaType: v1alpha1.ReplicaTypeAccess,
	}
	if activeStep == "D∅ → A" {
		transition.Steps = append(transition.Steps, v1alpha1.ReplicatedVolumeDatameshTransitionStep{
			Name: "D → D∅", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusCompleted,
		})
	}
	transition.Steps = append(transition.Steps, v1alpha1.ReplicatedVolumeDatameshTransitionStep{
		Name: activeStep, Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive,
		DatameshRevision: 6, StartedAt: new(metav1.Now()),
	})
	return transition
}

var _ = Describe("Root Reconcile eviction", func() {
	DescribeTable("retains volume blockers for marked evictees outside the action candidates", func(ctx SpecContext, scenario string) {
		f := newEvictionFixture(0, 1, 2)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		f.rvrs[0].DeletionTimestamp = new(metav1.Now())
		if scenario == "demoted" {
			f = newEvictionFixture(0, 1, 4)
			f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:3]
			f.rv.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeAccess
			f.rv.Status.Datamesh.Members[0].LVMVolumeGroupName = ""
			f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
			f.withRVAOnNode("rva-0", "node-0")
			f.rvrs[3].Spec.NodeName = ""
			f.rvrs[3].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
			obju.SetStatusCondition(f.rvrs[3], metav1.Condition{Type: "Scheduled", Status: metav1.ConditionFalse, Reason: "SchedulingFailed", Message: "no space"})
			f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"}}
		}
		if scenario == "mixed" {
			f.rsp.Status.EligibleNodes[1].Evicting = true
			f.rv.Status.EvictionMoves = append(f.rv.Status.EvictionMoves, v1alpha1.ReplicatedVolumeEvictionMove{ReplicaName: "rv-1-1", NodeName: "node-1"})
			slices.Reverse(f.rv.Status.EvictionMoves)
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionBlocked))
		want := []v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: "rv-1-0", Reason: v1alpha1.EvictionBlockReasonGuardBlocked, Message: v1alpha1.TruncateEvictionMessage(condition.Message),
		}}
		if scenario == "mixed" {
			want = append(want, v1alpha1.ReplicatedVolumeEvictionBlocker{
				ReplicaName: "rv-1-1", Reason: v1alpha1.EvictionBlockReasonGuardBlocked, Message: v1alpha1.TruncateEvictionMessage(condition.Message),
			})
		}
		Expect(updated.Status.EvictionBlockers).To(Equal(want))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(len(f.rvrs)))
	},
		Entry("deleting at the intended count", "deleting"),
		Entry("demoted with backing storage and a failed replacement", "demoted"),
		Entry("retained and actual evictees without duplicate entries", "mixed"),
	)

	DescribeTable("publishes only the bound replacement's current scheduler blocker", func(ctx SpecContext, tieBreaker bool, status metav1.ConditionStatus, reason, message string, stale bool, wantReason v1alpha1.EvictionBlockReason) {
		f := newEvictionFixture(0, 1, 3)
		evictee, replacement := 0, 2
		if tieBreaker {
			f = newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
			f.rsp.Status.EligibleNodes[0].Evicting = false
			f.rsp.Status.EligibleNodes[2].Evicting = true
			evictee, replacement = 2, 3
		}
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:replacement]
		f.rvrs[replacement].Spec.NodeName = ""
		f.rvrs[replacement].Generation = 2
		f.rvrs[replacement].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		obju.SetStatusCondition(f.rvrs[replacement], metav1.Condition{
			Type: v1alpha1.ReplicatedVolumeReplicaCondScheduledType, Status: status, Reason: reason, Message: message,
		})
		if stale {
			f.rvrs[replacement].Generation++
		}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: f.rvrs[evictee].Name, NodeName: f.rvrs[evictee].Spec.NodeName, ReplacementName: f.rvrs[replacement].Name}}
		f.rv.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: f.rvrs[evictee].Name, Reason: "GuardBlocked", Message: "previous blocker"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		cond := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		if wantReason == "" {
			Expect(cond.Reason).To(Equal("EvictionInProgress"))
			Expect(updated.Status.EvictionBlockers).To(BeEmpty())
			return
		}
		Expect(cond.Reason).To(Equal("EvictionBlocked"))
		if message == "" {
			message = reason
		}
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: f.rvrs[evictee].Name, Reason: wantReason, Message: f.rvrs[replacement].Name + ": " + message,
		}}))
	},
		Entry("Diskful scheduling failure", false, metav1.ConditionFalse, "SchedulingFailed", "0/3 nodes: no space", false, v1alpha1.EvictionBlockReasonNoEligibleNode),
		Entry("TieBreaker scheduling failure", true, metav1.ConditionFalse, "SchedulingFailed", "0/3 nodes: occupied", false, v1alpha1.EvictionBlockReasonNoEligibleNode),
		Entry("scheduler reason fallback", false, metav1.ConditionFalse, "SchedulingFailed", "", false, v1alpha1.EvictionBlockReasonNoEligibleNode),
		Entry("resync limiter", false, metav1.ConditionUnknown, "WaitingForResyncSlot", "resync limit reached", false, v1alpha1.EvictionBlockReasonWaitingForResyncSlot),
		Entry("stale failure", false, metav1.ConditionFalse, "SchedulingFailed", "old failure", true, v1alpha1.EvictionBlockReason("")),
		Entry("stale limiter", false, metav1.ConditionUnknown, "WaitingForResyncSlot", "old queue", true, v1alpha1.EvictionBlockReason("")),
	)

	It("keeps scheduler blockers attached to their own evictees on different nodes", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 4)
		f.rsp.Status.EligibleNodes[1].Evicting = true
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-1", NodeName: "node-1", ReplacementName: "rv-1-3"},
			{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"},
		}
		for _, i := range []int{2, 3} {
			f.rvrs[i].Spec.NodeName = ""
			f.rvrs[i].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		}
		obju.SetStatusCondition(f.rvrs[2], metav1.Condition{Type: "Scheduled", Status: metav1.ConditionFalse, Reason: "SchedulingFailed", Message: "no space"})
		obju.SetStatusCondition(f.rvrs[3], metav1.Condition{Type: "Scheduled", Status: metav1.ConditionUnknown, Reason: "WaitingForResyncSlot", Message: "queued"})
		updated, _ := f.run(ctx, f.start())
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{
			{ReplicaName: "rv-1-0", Reason: "NoEligibleNode", Message: "rv-1-2: no space"},
			{ReplicaName: "rv-1-1", Reason: "WaitingForResyncSlot", Message: "rv-1-3: queued"},
		}))
	})

	It("reports a Local wait and a distinct guard refusal for two evictees", func(ctx SpecContext) {
		f := newEvictionFixture(1, 1, 5)
		f.rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		f.rv.Spec.ManualConfiguration.Topology = v1alpha1.TopologyTransZonal
		f.rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessLocal
		f.rv.Spec.ManualConfiguration.VolumeAccess = v1alpha1.VolumeAccessLocal
		f.rsp.Status.EligibleNodes[1].Evicting = true
		for i, zone := range []string{"a", "b", "c", "c", "c"} {
			f.rv.Status.Datamesh.Members[i].Zone = zone
			f.rsp.Status.EligibleNodes[i].ZoneName = zone
		}
		f.withRVAOnNode("rva-0", "node-0")
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-1", NodeName: "node-1", ReplacementName: "rv-1-4"},
			{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"},
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionBlockers).To(HaveLen(2))
		Expect(updated.Status.EvictionBlockers[0]).To(Equal(v1alpha1.ReplicatedVolumeEvictionBlocker{
			ReplicaName: "rv-1-0", Reason: "WaitingForPodToLeave", Message: "rv-1-0: attached with volumeAccess=Local; the replica stays on node node-0 until the pod leaves",
		}))
		guard := updated.Status.EvictionBlockers[1]
		Expect(guard.ReplicaName).To(Equal("rv-1-1"))
		Expect(guard.Reason).To(Equal(v1alpha1.EvictionBlockReasonGuardBlocked))
		Expect(guard.Message).To(HavePrefix("rv-1-1: "))
		Expect(guard.Message).To(ContainSubstring("zone GMDR"))
		Expect(guard.Message).NotTo(ContainSubstring("rv-1-0: attached"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Message).To(ContainSubstring(guard.Message))
	})

	It("bounds each scheduler blocker to 1024 UTF-8 bytes", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rvrs[2].Spec.NodeName = ""
		obju.SetStatusCondition(f.rvrs[2], metav1.Condition{Type: "Scheduled", Status: metav1.ConditionFalse, Reason: "SchedulingFailed", Message: strings.Repeat("中", 1024)})
		updated, _ := f.run(ctx, f.start())
		Expect(updated.Status.EvictionBlockers).To(HaveLen(1))
		message := updated.Status.EvictionBlockers[0].Message
		Expect(message).To(Equal("rv-1-2: " + strings.Repeat("中", 337) + "..."))
		Expect(utf8.ValidString(message)).To(BeTrue())
		Expect(message).To(HavePrefix("rv-1-2: "))
		Expect(message).To(HaveSuffix("中..."))
	})

	It("demotes an attached diskful evictee to Access in the same RVR", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rvrs[0].UID = "evictee-uid"
		f.rvrs[0].Spec.LVMVolumeGroupName = "lvg-1"
		f.rvrs[0].Spec.LVMVolumeGroupThinPoolName = "thin-1"
		f.withRVAOnNode("rva-0", "node-0")
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.Spec.Type).To(Equal(v1alpha1.ReplicaTypeAccess))
		Expect(string(evictee.UID)).To(Equal("evictee-uid"))
		Expect(evictee.Spec.LVMVolumeGroupName).To(BeEmpty())
		Expect(evictee.Spec.LVMVolumeGroupThinPoolName).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Status).To(Equal(metav1.ConditionFalse))
		Expect(placement.Reason).To(Equal("EvictionInProgress"))
	})

	It("keeps a Local attached evictee until the pod leaves then deletes only the evictee", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessLocal
		f.rv.Spec.ManualConfiguration.VolumeAccess = v1alpha1.VolumeAccessLocal
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.withRVAOnNode("rva-0", "node-0")
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
			Expect(replica.DeletionTimestamp).To(BeNil())
		}
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Reason).To(Equal("EvictionBlocked"))
		Expect(placement.Message).To(ContainSubstring("rv-1-0: attached with volumeAccess=Local; the replica stays on node node-0 until the pod leaves"))
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: "rv-1-0", Reason: v1alpha1.EvictionBlockReasonWaitingForPodToLeave,
			Message: "rv-1-0: attached with volumeAccess=Local; the replica stays on node node-0 until the pod leaves",
		}}))
		Expect(rec.cl.Delete(ctx, f.rvas[0])).To(Succeed())
		updated.Status.Datamesh.FindMemberByName("rv-1-0").Attached = false
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionBlockers).To(BeEmpty())
		var evictee, replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &replacement)).To(Succeed())
		Expect(replacement.DeletionTimestamp).To(BeNil())
		Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
	})

	DescribeTable("reports an evictee demotion to Access as in progress", func(ctx SpecContext, memberType v1alpha1.DatameshMemberType, active bool) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rv.Status.Datamesh.Members[0].Type = memberType
		f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
		f.withRVAOnNode("rva-0", "node-0")
		if active {
			f.rv.Status.DatameshRevision = 6
			f.rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{newDiskfulToAccessTransition("rv-1-0", "D → D∅")}
		}
		rec := f.start()
		for range 2 {
			updated, _ := f.run(ctx, rec)
			placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(placement.Reason).To(Equal("EvictionInProgress"))
			if active {
				Expect(updated.Status.DatameshTransitions).To(HaveLen(1))
				transition := updated.Status.DatameshTransitions[0]
				Expect(transition.ReplicaName).To(Equal("rv-1-0"))
				Expect(transition.ToReplicaType).To(Equal(v1alpha1.ReplicaTypeAccess))
				Expect(transition.Steps).To(HaveLen(1))
				Expect(transition.Steps[0].Status).To(Equal(v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive))
			} else {
				Expect(placement.Message).To(ContainSubstring("demotion of rv-1-0 to Access requested; waiting for the datamesh to start it"))
				Expect(updated.Status.DatameshTransitions).To(BeEmpty())
			}
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(3))
			for _, replica := range replicas.Items {
				Expect(replica.DeletionTimestamp).To(BeNil())
			}
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		}
	},
		Entry("requested for Diskful", v1alpha1.DatameshMemberTypeDiskful, false),
		Entry("requested for liminal Diskful", v1alpha1.DatameshMemberTypeLiminalDiskful, false),
		Entry("active ChangeReplicaType", v1alpha1.DatameshMemberTypeLiminalDiskful, true),
	)

	It("clears a demoted evictee marker only after its backing volume is gone", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rv.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeAccess
		f.rv.Status.Datamesh.Members[0].LVMVolumeGroupName = ""
		f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
		f.withRVAOnNode("rva-0", "node-0")
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Reason).To(Equal("EvictionInProgress"))
		Expect(placement.Message).To(ContainSubstring("waiting to remove evictee RVRs and their backing resources"))
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		evictee.Status.BackingVolume = nil
		Expect(rec.cl.Status().Update(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Status).To(Equal(metav1.ConditionTrue))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converged"))
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).To(BeNil())
		Expect(evictee.Spec.Type).To(Equal(v1alpha1.ReplicaTypeAccess))
	})

	It("retains a requested Access replica while its Diskful member awaits demotion without an RVA", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
		rec := f.start()
		f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).To(BeNil())
	})

	DescribeTable("deletes an unused Access replica only after its type change finishes", func(ctx SpecContext, active bool) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeAccess
		f.rv.Status.Datamesh.Members[0].LVMVolumeGroupName = ""
		f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
		f.rvrs[0].Status.BackingVolume = nil
		if active {
			f.rv.Status.DatameshRevision = 6
			f.rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{newDiskfulToAccessTransition("rv-1-0", "D∅ → A")}
		}
		rec := f.start()
		f.run(ctx, rec)
		var access v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &access)).To(Succeed())
		if active {
			Expect(access.DeletionTimestamp).To(BeNil())
		} else {
			Expect(access.DeletionTimestamp).NotTo(BeNil())
		}
	},
		Entry("active ChangeReplicaType without RVA", true),
		Entry("no transition and no RVA", false),
	)

	DescribeTable("adopts only the evictee class before and after membership departure", func(ctx SpecContext, tieBreaker, departed bool) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 3, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		// Two unclaimed creations of different types; neither is a member yet.
		f.rv.Status.Datamesh.Members = slices.DeleteFunc(f.rv.Status.Datamesh.Members, func(m v1alpha1.DatameshMember) bool {
			return m.Name == "rv-1-2" || m.Name == "rv-1-4"
		})
		for _, i := range []int{2, 4} {
			f.rvrs[i].Spec.NodeName = ""
			f.rvrs[i].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		}
		evictee, replacement := 0, "rv-1-2"
		if tieBreaker {
			evictee, replacement = 3, "rv-1-4"
		}
		move := v1alpha1.ReplicatedVolumeEvictionMove{ReplicaName: f.rvrs[evictee].Name, NodeName: f.rvrs[evictee].Spec.NodeName}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{move}
		if departed {
			f.rvrs[evictee].DeletionTimestamp = new(metav1.Now())
			f.rv.Status.Datamesh.Members = slices.DeleteFunc(f.rv.Status.Datamesh.Members, func(m v1alpha1.DatameshMember) bool {
				return m.Name == move.ReplicaName
			})
		} else {
			// Membership, rather than spec, defines the class while the evictee is present.
			if tieBreaker {
				f.rvrs[evictee].Spec.Type = v1alpha1.ReplicaTypeDiskful
			} else {
				f.rvrs[evictee].Spec.Type = v1alpha1.ReplicaTypeTieBreaker
			}
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		move.ReplacementName = replacement
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{move}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(5))
	},
		Entry("D member wins over TB spec", false, false),
		Entry("TB member wins over D spec", true, false),
		Entry("departed D uses its spec", false, true),
		Entry("departed TB uses its spec", true, true),
	)

	It("demotes an attached tie-breaker evictee to Access after its replacement is operational", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"}}
		obju.SetStatusCondition(f.rvrs[3], metav1.Condition{Type: v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredType,
			Status: metav1.ConditionTrue, Reason: "Configured", ObservedGeneration: f.rvrs[3].Generation})
		f.rvrs[3].Status.Peers = []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
			{Name: "rv-1-0", ConnectionState: v1alpha1.ConnectionStateConnected},
			{Name: "rv-1-1", ConnectionState: v1alpha1.ConnectionStateConnected},
		}
		f.rvrs[2].UID = "tb-uid"
		f.rv.Status.Datamesh.Members[2].Attached = true
		f.withRVAOnNode("rva-tb", "node-2")
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &evictee)).To(Succeed())
		Expect(evictee.Spec.Type).To(Equal(v1alpha1.ReplicaTypeAccess))
		Expect(string(evictee.UID)).To(Equal("tb-uid"))
		Expect(evictee.Spec.LVMVolumeGroupName).To(BeEmpty())
		Expect(evictee.Spec.LVMVolumeGroupThinPoolName).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil())
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
		updated, _ = f.run(ctx, rec)
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Message).To(ContainSubstring("demotion of rv-1-2 to Access requested; waiting for the datamesh to start it"))
	})

	It("waits for an attached TB evictee without removing its non-operational replacement", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"}}
		f.rvrs[2].Status.Quorum = new(false)
		f.withRVAOnNode("rva-tb", "node-2")
		rec := f.start()
		for range 2 {
			updated, _ := f.run(ctx, rec)
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(4))
			for _, replica := range replicas.Items {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
				Expect(replica.Spec.Type).NotTo(Equal(v1alpha1.ReplicaTypeAccess), replica.Name)
			}
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
			Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
			placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(placement.Reason).To(Equal("EvictionInProgress"))
			Expect(placement.Message).To(ContainSubstring("waiting for all other tie-breaker members to be operational: rv-1-3"))
		}
	})

	It("keeps a prepared promotion on an evicting TB instead of cancelling committed storage", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 1, 2, 1)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rvrs[2].Spec.Type = v1alpha1.ReplicaTypeDiskful
		f.rvrs[2].Spec.LVMVolumeGroupName = "prepared-lvg"
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var tb v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &tb)).To(Succeed())
		Expect(tb.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(tb.Spec.LVMVolumeGroupName).To(Equal("prepared-lvg"))
		Expect(tb.DeletionTimestamp).To(BeNil())
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Message).To(ContainSubstring("preparing in-place tie-breaker promotion"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionBlocked"))
	})

	It("keeps an already marked TB move waiting while a D evictee still needs a replacement", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-0", NodeName: "node-0"},
			{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"},
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-4"},
			{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"},
		}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(5))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			if replica.Name == "rv-1-4" {
				Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
			}
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
	})

	DescribeTable("reports TB creation waits without creating or deleting another replica", func(ctx SpecContext, marked, schedulingFailed bool) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:3]
		f.rvrs[3].Spec.NodeName = ""
		f.rvrs[3].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		if marked {
			f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"}}
		}
		if schedulingFailed {
			obju.SetStatusCondition(f.rvrs[3], metav1.Condition{
				Type: v1alpha1.ReplicatedVolumeReplicaCondScheduledType, Status: metav1.ConditionFalse,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
				Message: "no eligible node for TB", ObservedGeneration: f.rvrs[3].Generation,
			})
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		layoutReason, evictionReason := "Converging", "EvictionInProgress"
		if !marked || schedulingFailed {
			evictionReason = "EvictionBlocked"
		}
		if schedulingFailed {
			layoutReason = "CannotConverge"
			Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Message).To(ContainSubstring("no eligible node for TB"))
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal(layoutReason))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal(evictionReason))
	},
		Entry("own replacement is progress", true, false),
		Entry("unrelated creation blocks the move", false, false),
		Entry("scheduler failure blocks the move", true, true),
	)

	It("adopts an in-flight TB for a TB marker whose former replacement is Diskful", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 3, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[3].Evicting = true
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:4]
		f.rvrs[4].Spec.NodeName = ""
		f.rvrs[4].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-3", NodeName: "node-3", ReplacementName: "rv-1-2"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-3", NodeName: "node-3", ReplacementName: "rv-1-4"}}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(5))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
	})

	It("creates a TB replacement after P1 demotes a marked D evictee and keeps its former D replacement", func(ctx SpecContext) {
		f := newEvictionFixture(1, 0, 4)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		// Model D→TB completion. The old replacement remains an ordinary data copy.
		updated.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeTieBreaker
		updated.Status.Datamesh.Members[0].LVMVolumeGroupName = ""
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-4"}}))
		var replacement, former v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-4"}, &replacement)).To(Succeed())
		Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &former)).To(Succeed())
		Expect(former.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(former.DeletionTimestamp).To(BeNil())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
	})

	It("removes a surplus TB evictee without creating a replacement when intendedTB is zero", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 1, 3, 1)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[3].Evicting = true
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-3", NodeName: "node-3"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			if replica.Name == "rv-1-3" {
				Expect(replica.DeletionTimestamp).NotTo(BeNil())
			} else {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
	})

	It("waits for an attached diskful evictee before P1 retype", func(ctx SpecContext) {
		f := newEvictionFixture(1, 0, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.withRVAOnNode("rva-0", "node-0")
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful), replica.Name)
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		layout := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(layout).NotTo(BeNil())
		Expect(layout.Status).To(Equal(metav1.ConditionFalse))
		Expect(layout.Reason).To(Equal("Converging"))
		Expect(layout.Message).To(ContainSubstring("waiting to retype evictee rv-1-0 to tie-breaker: all diskful replicas are attached"))
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: "rv-1-0", Reason: v1alpha1.EvictionBlockReasonGuardBlocked,
			Message: "waiting to retype evictee rv-1-0 to tie-breaker: all diskful replicas are attached",
		}}))
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement).NotTo(BeNil())
		Expect(placement.Status).To(Equal(metav1.ConditionFalse))
		Expect(placement.Reason).To(Equal("EvictionBlocked"))
	})

	It("prefers an admissible diskful evictee for P1 retype", func(ctx SpecContext) {
		f := newEvictionFixture(1, 0, 3)
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			if replica.Name == "rv-1-0" {
				Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
			} else {
				Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
			}
		}
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionBlocked"))
	})

	It("cancels an unstarted promotion reservation on a TB evictee before adding a new Diskful", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 1, 2, 1)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rvrs[2].Spec.Type = v1alpha1.ReplicaTypeDiskful
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var tb v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &tb)).To(Succeed())
		Expect(tb.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		Expect(tb.DeletionTimestamp).To(BeNil())
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionBlocked"))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		updated, _ = f.run(ctx, rec)
		var grown v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &grown)).To(Succeed())
		Expect(grown.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
	})

	It("grows r2 to r3 with a new Diskful instead of reserving the TB evictee", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 1)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		f.rv.Spec.ManualConfiguration.GuaranteedMinimumDataRedundancy = 1
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var grown, tb v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &grown)).To(Succeed())
		Expect(grown.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(grown.Spec.NodeName).To(BeEmpty())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &tb)).To(Succeed())
		Expect(tb.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		Expect(tb.DeletionTimestamp).To(BeNil())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionBlocked"))
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
	})

	It("leaves a running shadow-diskful add alone and starts eviction after it becomes Diskful", func(ctx SpecContext) {
		f := newEvictionFixture(1, 1, 3)
		f.rv.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeShadowDiskful
		f.rvrs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		f.rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			Group:       v1alpha1.ReplicatedVolumeDatameshTransitionGroupVotingMembership,
			ReplicaName: "rv-1-0", ReplicaType: v1alpha1.ReplicaTypeDiskful, PlanID: "diskful-via-sd/v1",
			Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
				{Name: "✦ → sD∅", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusCompleted},
				{Name: "sD∅ → sD", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, DatameshRevision: 6, StartedAt: new(metav1.Now())},
				{Name: "sD → D", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusPending},
			},
		}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		// Model the running plan completing. It owns sD until this point.
		updated.Status.DatameshTransitions = nil
		updated.Status.Datamesh.Members[0].Type = v1alpha1.DatameshMemberTypeDiskful
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
	})

	It("finishes diskful eviction before starting a tie-breaker move on another evicting node", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 1)
		f.rsp.Status.EligibleNodes[2].Evicting = true
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}))
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Reason).To(Equal("EvictionInProgress"))
		Expect(placement.Message).To(ContainSubstring("UpToDate voters 2/3"))
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"}}))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &replacement)).To(Succeed())
		Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}

		// Model the completed D move; the TB has not been changed at any earlier pass.
		replacement.Spec.NodeName = "node-3"
		Expect(rec.cl.Update(ctx, &replacement)).To(Succeed())
		replacement.Status = f.rvrs[0].Status
		Expect(rec.cl.Status().Update(ctx, &replacement)).To(Succeed())
		updated.Status.Datamesh.Members[0].Name = replacement.Name
		updated.Status.Datamesh.Members[0].NodeName = replacement.Spec.NodeName
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		obju.RemoveFinalizer(&evictee, v1alpha1.RVControllerFinalizer)
		obju.RemoveFinalizer(&evictee, v1alpha1.RVRControllerFinalizer)
		Expect(rec.cl.Update(ctx, &evictee)).To(Succeed())
		Expect(rec.cl.Delete(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2"}}))
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		placement = obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Reason).To(Equal("EvictionInProgress"))
		Expect(placement.Message).To(ContainSubstring("UpToDate voters 2/2"))
	})

	It("moves a tie-breaker only after its replacement is operational and clears the completed marker", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 1)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[2].Evicting = true
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2"}}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).To(Equal("Converging"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))

		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-2", NodeName: "node-2", ReplacementName: "rv-1-3"}}))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &replacement)).To(Succeed())
		Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		Expect(replacement.Spec.NodeName).To(BeEmpty())
		updated, _ = f.run(ctx, rec)
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}

		// Model AddReplica completion before the new TB establishes its connections.
		replacement.Spec.NodeName = "node-3"
		Expect(rec.cl.Update(ctx, &replacement)).To(Succeed())
		replacement.Status.DatameshRevision = updated.Status.DatameshRevision
		Expect(rec.cl.Status().Update(ctx, &replacement)).To(Succeed())
		updated.Status.Datamesh.Members = append(updated.Status.Datamesh.Members, v1alpha1.DatameshMember{
			Name: replacement.Name, NodeName: "node-3", Type: v1alpha1.DatameshMemberTypeTieBreaker,
		})
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Reason).To(Equal("EvictionInProgress"))
		Expect(placement.Message).To(ContainSubstring("rv-1-3"))
		Expect(placement.Message).To(ContainSubstring("operational"))

		obju.SetStatusCondition(&replacement, metav1.Condition{
			Type: v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredType, Status: metav1.ConditionTrue,
			Reason: "Configured", ObservedGeneration: replacement.Generation,
		})
		replacement.Status.DatameshRevision = updated.Status.DatameshRevision
		replacement.Status.Peers = []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
			{Name: "rv-1-0", ConnectionState: v1alpha1.ConnectionStateConnected},
			{Name: "rv-1-1", ConnectionState: v1alpha1.ConnectionStateConnected},
		}
		Expect(rec.cl.Status().Update(ctx, &replacement)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			if replica.Name != evictee.Name {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
		Expect(updated.Status.EvictionMoves).To(HaveLen(1))

		// Model membership departure, then replica-controller resource teardown.
		updated.Status.Datamesh.Members = slices.DeleteFunc(updated.Status.Datamesh.Members, func(m v1alpha1.DatameshMember) bool { return m.Name == evictee.Name })
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(HaveLen(1))
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: evictee.Name}, &evictee)).To(Succeed())
		obju.RemoveFinalizer(&evictee, v1alpha1.RVRControllerFinalizer)
		obju.RemoveFinalizer(&evictee, v1alpha1.RVControllerFinalizer)
		Expect(rec.cl.Update(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Status).To(Equal(metav1.ConditionTrue))
	})

	It("persists the move before creating one replacement and never duplicates it", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 2)
		rec := f.start()
		updated, result := f.run(ctx, rec)
		Expect(result).To(Requeue())
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(2))
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		Expect(condition.Message).To(ContainSubstring("node-0"))

		updated, result = f.run(ctx, rec)
		Expect(result).To(Requeue())
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &replacement)).To(Succeed())
		Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(replacement.Spec.NodeName).To(BeEmpty())
		Expect(replacement.Spec.LVMVolumeGroupName).To(BeEmpty())
		Expect(replacement.Spec.LVMVolumeGroupThinPoolName).To(BeEmpty())
		Expect(replacement.Annotations).To(HaveKeyWithValue(v1alpha1.EvictionReplacementNodeAnnotationKey, "node-0"))

		updated, _ = f.run(ctx, rec)
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		Expect(updated.Status.EvictionMoves[0].ReplacementName).To(Equal("rv-1-2"))
		condition = obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-2"))
	})
	It("adopts a Diskful replacement already in flight", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rvrs[2].Spec.NodeName = ""
		f.rvrs[2].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
	})

	It("waits for the replacement to be UpToDate even with three other data copies", func(ctx SpecContext) {
		f := newEvictionFixture(1, 1, 4)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"}}
		f.rvrs[3].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		Expect(condition.Message).To(ContainSubstring("node-0"))
		Expect(condition.Message).To(ContainSubstring("rv-1-3"))
		Expect(condition.Message).To(ContainSubstring("UpToDate"))
	})

	It("deletes exactly the evictee after every other diskful member is UpToDate", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			if replica.Name != evictee.Name {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
	})

	It("clears a completed move only after the evictee and its RVR are gone", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[1:]
		f.rvrs[0].DeletionTimestamp = new(metav1.Now())
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		// Model the replica controller finishing backing-resource teardown.
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		obju.RemoveFinalizer(&evictee, v1alpha1.RVRControllerFinalizer)
		obju.RemoveFinalizer(&evictee, v1alpha1.RVControllerFinalizer)
		Expect(rec.cl.Update(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("moves r1 through marker, replacement transition, sync and evictee departure", func(ctx SpecContext) {
		f := newEvictionFixture(0, 0, 1)
		rec := f.start()
		expectProgress := func(rv *v1alpha1.ReplicatedVolume) {
			GinkgoHelper()
			cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("EvictionInProgress"))
			Expect(cond.Message).To(ContainSubstring("rv-1-0"))
			Expect(cond.Message).To(ContainSubstring("node-0"))
		}
		updated, _ := f.run(ctx, rec)
		expectProgress(updated)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}))
		updated, _ = f.run(ctx, rec)
		expectProgress(updated)
		Expect(updated.Status.EvictionMoves[0].ReplacementName).To(Equal("rv-1-1"))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-1"}, &replacement)).To(Succeed())
		replacement.Spec.NodeName = "node-1"
		Expect(rec.cl.Update(ctx, &replacement)).To(Succeed())
		replacement.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{State: v1alpha1.DiskStateInconsistent}
		Expect(rec.cl.Status().Update(ctx, &replacement)).To(Succeed())
		// Model the add plan's first membership change, awaiting agent acknowledgement.
		updated.Status.Datamesh.Members = append(updated.Status.Datamesh.Members, v1alpha1.DatameshMember{
			Name: replacement.Name, NodeName: "node-1", Type: v1alpha1.DatameshMemberTypeLiminalDiskful,
		})
		updated.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			Group:       v1alpha1.ReplicatedVolumeDatameshTransitionGroupVotingMembership,
			ReplicaName: replacement.Name, ReplicaType: v1alpha1.ReplicaTypeDiskful, PlanID: "diskful/v1",
			Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
				{Name: "✦ → D∅", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, DatameshRevision: 6, StartedAt: new(metav1.Now())},
				{Name: "D∅ → D", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusPending},
			},
		}}
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		expectProgress(updated)
		Expect(updated.Status.DatameshTransitions).NotTo(BeEmpty())
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		Expect(condition.Message).To(ContainSubstring("rv-1-1"))
		Expect(condition.Message).To(ContainSubstring("transition"))

		// Model completion of the add transition; the new data copy still needs resync.
		updated.Status.DatameshTransitions = nil
		updated.Status.Datamesh.Members[1].Type = v1alpha1.DatameshMemberTypeDiskful
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		expectProgress(updated)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).To(BeNil())
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Message).To(ContainSubstring("UpToDate"))

		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: replacement.Name}, &replacement)).To(Succeed())
		replacement.Status.BackingVolume.State = v1alpha1.DiskStateUpToDate
		Expect(rec.cl.Status().Update(ctx, &replacement)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		expectProgress(updated)
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: evictee.Name}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: replacement.Name}, &replacement)).To(Succeed())
		Expect(replacement.DeletionTimestamp).To(BeNil())
		Expect(updated.Status.EvictionMoves).To(HaveLen(1))

		// Model Leave and backing-resource teardown; the surviving copy is the replacement.
		updated.Status.Datamesh.Members = updated.Status.Datamesh.Members[1:]
		updated.Status.DatameshTransitions = nil
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		obju.RemoveFinalizer(&evictee, v1alpha1.RVControllerFinalizer)
		obju.RemoveFinalizer(&evictee, v1alpha1.RVRControllerFinalizer)
		Expect(rec.cl.Update(ctx, &evictee)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Status).To(Equal(metav1.ConditionTrue))
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(updated.Status.Datamesh.Members).To(HaveLen(1))
		Expect(updated.Status.Datamesh.Members[0].Name).To(Equal("rv-1-1"))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Status).To(Equal(metav1.ConditionTrue))
	})

	It("waits for diskful resync before demoting an attached evictee without touching the third copy", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		// Attach has not published member.Attached yet; its RVA already protects the copy.
		f.rvrs[0].Status.Quorum = new(false)
		f.rvrs[2].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		f.withRVAOnNode("rva-0", "node-0")
		rec := f.start()
		for range 2 {
			updated, _ := f.run(ctx, rec)
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(3))
			for _, replica := range replicas.Items {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
				Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful), replica.Name)
			}
			condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
			Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
			Expect(condition.Message).To(ContainSubstring("waiting for all other diskful members to be UpToDate: rv-1-2"))
			placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			Expect(placement.Status).To(Equal(metav1.ConditionFalse))
			Expect(placement.Reason).To(Equal("EvictionInProgress"))
			Expect(placement.Message).To(ContainSubstring("waiting for all other diskful members to be UpToDate: rv-1-2"))
			Expect(condition.Message).To(ContainSubstring("rv-1-0"))
			Expect(condition.Message).To(ContainSubstring("rv-1-2"))
		}
	})

	DescribeTable("waits on the evictee guard without changing another admissible copy", func(ctx SpecContext, attached, requested bool) {
		f := newEvictionFixture(1, 1, 4)
		f.rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		f.rv.Spec.ManualConfiguration.Topology = v1alpha1.TopologyTransZonal
		for i, zone := range []string{"a", "b", "b", "c"} {
			f.rv.Status.Datamesh.Members[i].Zone = zone
			f.rsp.Status.EligibleNodes[i].ZoneName = zone
		}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		if attached {
			f.rv.Status.Datamesh.Members[0].Attached = true
			f.withRVAOnNode("rva-0", "node-0")
		}
		if requested {
			f.rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
			f.rvrs[0].Status.DatameshRequest = &v1alpha1.DatameshMembershipRequest{
				Operation: v1alpha1.DatameshMembershipRequestOperationChangeRole, Type: v1alpha1.ReplicaTypeAccess,
			}
		}
		rec := f.start()
		for range 2 {
			updated, _ := f.run(ctx, rec)
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(4))
			for _, replica := range replicas.Items {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
				if requested && replica.Name == "rv-1-0" {
					Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeAccess))
				} else {
					Expect(replica.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful), replica.Name)
				}
			}
			condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
			Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
			Expect(condition.Message).To(ContainSubstring("zone GMDR"))
			placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
			if requested {
				Expect(placement.Reason).To(Equal("EvictionInProgress"))
				Expect(placement.Message).To(ContainSubstring("demotion of rv-1-0 to Access requested; waiting for the datamesh to start it"))
				Expect(updated.Status.DatameshTransitions).To(BeEmpty())
			} else {
				Expect(placement.Reason).To(Equal("EvictionBlocked"))
			}
			Expect(placement.Message).To(ContainSubstring("zone GMDR"))
			Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		}
	},
		Entry("unattached removal", false, false),
		Entry("attached D to Access", true, false),
		Entry("requested demotion retains the datamesh guard message", true, true),
	)

	It("heals a real diskful deficit before starting an eviction move", func(ctx SpecContext) {
		f := newEvictionFixture(1, 1, 2)
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var healing v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &healing)).To(Succeed())
		Expect(healing.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(healing.Spec.NodeName).To(BeEmpty())
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		Expect(condition.Message).To(ContainSubstring("creation pending"))
		Expect(updated.Status.EvictionBlockers).To(Equal([]v1alpha1.ReplicatedVolumeEvictionBlocker{{
			ReplicaName: "rv-1-0", Reason: "GuardBlocked",
			Message: obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Message,
		}}))
	})

	It("uses the evictee as the surplus when intended diskful count is reduced", func(ctx SpecContext) {
		f := newEvictionFixture(1, 1, 3)
		f.rv.Spec.ManualConfiguration.FailuresToTolerate = 0
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.Configuration.FailuresToTolerate).To(BeZero())
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			if replica.Name != evictee.Name {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
	})

	It("keeps choosing the marked evictee after its Evicting flag disappears", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		var evictee, replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &replacement)).To(Succeed())
		Expect(replacement.DeletionTimestamp).To(BeNil())
	})

	It("waits for an unrelated layout transition before marking or deleting an evictee", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Datamesh.Members[2].Type = v1alpha1.DatameshMemberTypeLiminalDiskful
		f.rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			Group:       v1alpha1.ReplicatedVolumeDatameshTransitionGroupVotingMembership,
			ReplicaName: "rv-1-2", ReplicaType: v1alpha1.ReplicaTypeDiskful, PlanID: "diskful/v1",
			Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
				{Name: "✦ → D∅", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, DatameshRevision: 6, StartedAt: new(metav1.Now())},
				{Name: "D∅ → D", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusPending},
			},
		}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring("transition"))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
	})

	It("does not adopt a departed evictee named by another marker as a replacement", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 4)
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rvrs[2].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		f.rvrs[3].Spec.NodeName = ""
		f.rvrs[3].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-2", NodeName: "node-2"},
			{ReplicaName: "rv-1-0", NodeName: "node-0"},
		}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-3"},
			{ReplicaName: "rv-1-2", NodeName: "node-2"},
		}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
	})

	DescribeTable("reports pending replacement scheduling without creating a second replica", func(ctx SpecContext, status metav1.ConditionStatus, reason, message, wantReason string) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rvrs[2].Spec.NodeName = ""
		f.rvrs[2].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		f.rvrs[2].Generation = 7
		obju.SetStatusCondition(f.rvrs[2], metav1.Condition{Type: v1alpha1.ReplicatedVolumeReplicaCondScheduledType, Status: status, Reason: reason, Message: message, ObservedGeneration: 7})
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(wantReason))
		Expect(condition.Message).To(ContainSubstring("rv-1-0"))
		Expect(condition.Message).To(ContainSubstring("node-0"))
		Expect(condition.Message).To(ContainSubstring("rv-1-2"))
		Expect(condition.Message).To(ContainSubstring(message))
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Status).To(Equal(metav1.ConditionFalse))
		Expect(placement.Reason).To(Equal("EvictionBlocked"))
		Expect(placement.Message).To(ContainSubstring(message))
	},
		Entry("no eligible node", metav1.ConditionFalse, v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed, "no eligible node", v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge),
		Entry("waiting for limiter", metav1.ConditionUnknown, v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot, "waiting for a free resync slot", v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging),
	)

	DescribeTable("recovers the replacement binding after a partial create pass", func(ctx SpecContext, alreadyExists bool) {
		f := newEvictionFixture(0, 1, 2)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		rec := f.start()
		failed := false
		failure := errors.New("injected status patch failure")
		rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := cl.Create(ctx, obj, opts...); err != nil {
					return err
				}
				if alreadyExists && obj.GetName() == "rv-1-2" {
					return apierrors.NewAlreadyExists(v1alpha1.SchemeGroupVersion.WithResource("replicatedvolumereplicas").GroupResource(), obj.GetName())
				}
				return nil
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if rv, ok := obj.(*v1alpha1.ReplicatedVolume); ok && !alreadyExists && !failed && rv.Status.EvictionMoves[0].ReplacementName != "" {
					failed = true
					return failure
				}
				return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := rec.Reconcile(ctx, RequestFor(f.rv))
		if alreadyExists {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(errors.Is(err, failure)).To(BeTrue())
		}
		var persisted v1alpha1.ReplicatedVolume
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: f.rv.Name}, &persisted)).To(Succeed())
		Expect(persisted.Status.EvictionMoves[0].ReplacementName).To(BeEmpty())
		// A new reconciler resumes exclusively from API state.
		rec = NewReconciler(rec.cl, rec.scheme)
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves[0].ReplacementName).To(Equal("rv-1-2"))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
	}, Entry("failed root status patch", false), Entry("AlreadyExists race", true))

	DescribeTable("waits for Diskful state before eviction removal", func(ctx SpecContext, evicteeLiminal bool) {
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		index, message := 2, "UpToDate"
		if evicteeLiminal {
			index, message = 0, "both be Diskful"
		}
		// An old UpToDate disk report does not make a liminal member a data copy.
		f.rv.Status.Datamesh.Members[index].Type = v1alpha1.DatameshMemberTypeLiminalDiskful
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(condition.Message).To(ContainSubstring(message))
	}, Entry("liminal evictee", true), Entry("liminal replacement", false))

	DescribeTable("keeps a replacement binding until its RVR disappears", func(ctx SpecContext, deleting bool) {
		f := newEvictionFixture(0, 1, 2)
		replacementName := "rv-1-9"
		if deleting {
			f = newEvictionFixture(0, 1, 3)
			f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
			f.rvrs[2].DeletionTimestamp = new(metav1.Now())
			replacementName = "rv-1-2"
		}
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: replacementName}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &replacement)).To(Succeed())
		if deleting {
			Expect(replacement.DeletionTimestamp).NotTo(BeNil())
		} else {
			Expect(replacement.DeletionTimestamp).To(BeNil())
			Expect(replacement.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
			Expect(replacement.Spec.NodeName).To(BeEmpty())
		}
	}, Entry("gone replacement is recreated and rebound", false), Entry("deleting replacement still exists", true))

	DescribeTable("settles a tie-breaker deficit before starting eviction", func(ctx SpecContext, diskful int) {
		f := newEvictionFixture(1, 0, diskful)
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		var tiebreaker v1alpha1.ReplicatedVolumeReplica
		name := "rv-1-2"
		if diskful == 3 {
			name = "rv-1-0" // P1 prefers the admissible evictee.
		}
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: name}, &tiebreaker)).To(Succeed())
		Expect(tiebreaker.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(3))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).Reason).
			To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	}, Entry("P2 creates the TB", 2), Entry("P1 retypes a surplus D", 3))

	It("grows the layout ahead of a move whose replacement already joined, then removes the evictee", func(ctx SpecContext) {
		// 2D mid-move: the replacement rv-1-2 has joined, so the evictee is the only surplus.
		// An upsize to 3D now needs a copy the move does not own.
		f := newEvictionFixture(0, 1, 3)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"}}
		f.rv.Spec.ManualConfiguration.FailuresToTolerate = 1
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.Configuration.FailuresToTolerate).To(Equal(byte(1)))
		Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves))
		var grown v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-3"}, &grown)).To(Succeed())
		Expect(grown.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		Expect(grown.Annotations).NotTo(HaveKey(v1alpha1.EvictionReplacementNodeAnnotationKey), "layout growth is not a replacement")
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
		}
		placement := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(placement.Status).To(Equal(metav1.ConditionFalse))
		Expect(placement.Reason).To(Equal("EvictionBlocked"))
		Expect(placement.Message).To(ContainSubstring("rv-1-0"))

		// The grown copy waits to join: still blocked, no second creation, no removal.
		updated, _ = f.run(ctx, rec)
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionBlocked"))

		// Model the grown copy joining and syncing; the evictee is the surplus again.
		grown.Spec.NodeName = "node-3"
		Expect(rec.cl.Update(ctx, &grown)).To(Succeed())
		grown.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{State: v1alpha1.DiskStateUpToDate}
		grown.Status.DatameshRevision = updated.Status.DatameshRevision
		grown.Status.Quorum = new(true)
		grown.Status.Addresses = []v1alpha1.DRBDResourceAddressStatus{{SystemNetworkName: "Internal"}}
		Expect(rec.cl.Status().Update(ctx, &grown)).To(Succeed())
		updated.Status.Datamesh.Members = append(updated.Status.Datamesh.Members, v1alpha1.DatameshMember{
			Name: grown.Name, NodeName: "node-3", Type: v1alpha1.DatameshMemberTypeDiskful,
			LVMVolumeGroupName: "lvg-1", Addresses: slices.Clone(grown.Status.Addresses),
		})
		Expect(rec.cl.Status().Update(ctx, updated)).To(Succeed())
		updated, _ = f.run(ctx, rec)
		var evictee v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &evictee)).To(Succeed())
		Expect(evictee.DeletionTimestamp).NotTo(BeNil())
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(4))
		for _, replica := range replicas.Items {
			if replica.Name != evictee.Name {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
		Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType).Reason).To(Equal("EvictionInProgress"))
	})
})
