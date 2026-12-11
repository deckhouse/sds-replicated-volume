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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

var _ = Describe("rvrPredicates", func() {
	update := func(oldRVR, newRVR *v1alpha1.ReplicatedVolumeReplica) bool {
		return rvrPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRVR, ObjectNew: newRVR})
	}
	base := func() *v1alpha1.ReplicatedVolumeReplica {
		return &v1alpha1.ReplicatedVolumeReplica{
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{NodeName: "worker-2", Type: v1alpha1.ReplicaTypeDiskful},
		}
	}

	It("reacts when the replica is placed on a node", func() {
		oldRVR, newRVR := base(), base()
		oldRVR.Spec.NodeName = ""
		Expect(update(oldRVR, newRVR)).To(BeTrue())
	})

	It("reacts when the replica type changes to Access", func() {
		newRVR := base()
		newRVR.Spec.Type = v1alpha1.ReplicaTypeAccess
		Expect(update(base(), newRVR)).To(BeTrue())
	})

	It("reacts when a demoted replica's backing volume goes away", func() {
		oldRVR, newRVR := base(), base()
		oldRVR.Spec.Type = v1alpha1.ReplicaTypeAccess
		oldRVR.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{LVMVolumeGroupName: "vg-1"}
		newRVR.Spec.Type = v1alpha1.ReplicaTypeAccess
		Expect(update(oldRVR, newRVR)).To(BeTrue())
	})

	It("ignores backing volume content and unrelated status changes", func() {
		oldRVR, newRVR := base(), base()
		oldRVR.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{LVMVolumeGroupName: "vg-1"}
		newRVR.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{LVMVolumeGroupName: "vg-1", State: "UpToDate"}
		newRVR.Status.Message = "syncing"
		Expect(update(oldRVR, newRVR)).To(BeFalse())
	})

	It("reacts to a type change even when the replica stays counted", func() {
		newRVR := base()
		newRVR.Spec.Type = v1alpha1.ReplicaTypeTieBreaker
		Expect(update(base(), newRVR)).To(BeTrue())
	})

	It("reacts to backing volume presence changes for any replica type", func() {
		for _, replicaType := range []v1alpha1.ReplicaType{v1alpha1.ReplicaTypeDiskful, v1alpha1.ReplicaTypeTieBreaker, v1alpha1.ReplicaTypeAccess} {
			oldRVR, newRVR := base(), base()
			oldRVR.Spec.Type = replicaType
			newRVR.Spec.Type = replicaType
			newRVR.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{}
			Expect(update(oldRVR, newRVR)).To(BeTrue())
			Expect(update(newRVR, oldRVR)).To(BeTrue())
		}
	})

	It("accepts missing and unrecognized update objects", func() {
		Expect(update(nil, base())).To(BeTrue())
		Expect(update(base(), nil)).To(BeTrue())
		Expect(rvrPredicates()[0].Update(event.UpdateEvent{})).To(BeTrue())
		Expect(rvrPredicates()[0].Update(event.UpdateEvent{ObjectOld: base(), ObjectNew: &v1alpha1.ReplicatedVolume{}})).To(BeTrue())
	})
})

var _ = Describe("rnePredicates", func() {
	It("reacts to deletion without a generation change", func() {
		oldRNE := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
		newRNE := oldRNE.DeepCopy()
		newRNE.DeletionTimestamp = new(metav1.Now())
		Expect(rnePredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRNE, ObjectNew: newRNE})).To(BeTrue())
		Expect(rnePredicates()[0].Update(event.UpdateEvent{ObjectOld: newRNE, ObjectNew: newRNE.DeepCopy()})).To(BeFalse())
	})
	It("reacts to generation changes and ignores metadata-only patches", func() {
		oldRNE := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
		newRNE := oldRNE.DeepCopy()
		newRNE.Generation++
		Expect(rnePredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRNE, ObjectNew: newRNE})).To(BeTrue())
		newRNE.Generation = 1
		newRNE.Finalizers = []string{v1alpha1.RNEControllerFinalizer}
		Expect(rnePredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRNE, ObjectNew: newRNE})).To(BeFalse())
	})
	It("ignores the controller's own status writes", func() {
		oldRNE := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "worker-2", Generation: 1}}
		newRNE := oldRNE.DeepCopy()
		newRNE.Status.Phase = v1alpha1.ReplicatedNodeEvictionPhaseInProgress
		Expect(rnePredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRNE, ObjectNew: newRNE})).To(BeFalse())
	})
})

var _ = Describe("rvPredicates", func() {
	It("reacts to eviction blocker changes independently of the condition and markers", func() {
		oldRV := &v1alpha1.ReplicatedVolume{}
		newRV := oldRV.DeepCopy()
		newRV.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: "rv-0", Reason: "GuardBlocked", Message: "guard"}}
		p := rvPredicates()[0]
		Expect(p.Create(event.CreateEvent{Object: newRV})).To(BeTrue())
		Expect(p.Delete(event.DeleteEvent{Object: newRV})).To(BeTrue())
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		Expect(p.Update(event.UpdateEvent{ObjectOld: newRV, ObjectNew: oldRV})).To(BeTrue())
		oldRV = newRV.DeepCopy()
		newRV.Status.EvictionBlockers[0].Message = "different guard"
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		oldRV = newRV.DeepCopy()
		newRV.Status.EvictionBlockers[0].Reason = "NoEligibleNode"
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		oldRV = newRV.DeepCopy()
		newRV.Status.EvictionBlockers[0].ReplicaName = "rv-1"
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		Expect(p.Update(event.UpdateEvent{ObjectOld: newRV, ObjectNew: newRV.DeepCopy()})).To(BeFalse())
	})

	It("reacts to maintenance changes without move markers", func() {
		oldRV := &v1alpha1.ReplicatedVolume{}
		newRV := oldRV.DeepCopy()
		newRV.Spec.Maintenance = "NoResourceReconciliation"
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: newRV, ObjectNew: oldRV})).To(BeTrue())
	})

	DescribeTable("filters RV condition updates by eviction or evacuation reason and message",
		func(oldReason, newReason, oldMessage, newMessage string, expected bool) {
			oldRV, newRV := &v1alpha1.ReplicatedVolume{}, &v1alpha1.ReplicatedVolume{}
			if oldReason != "" {
				obju.SetStatusCondition(oldRV, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse, Reason: oldReason, Message: oldMessage})
			}
			if newReason != "" {
				obju.SetStatusCondition(newRV, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse, Reason: newReason, Message: newMessage})
			}
			Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(Equal(expected))
		},
		Entry("blocked appears", "", "EvictionBlocked", "", "guard blocked", true),
		Entry("blocked clears", "EvictionBlocked", "Satisfied", "guard blocked", "eligible", true),
		Entry("blocked disappears", "EvictionBlocked", "", "guard blocked", "", true),
		Entry("blocker message changes", "EvictionBlocked", "EvictionBlocked", "waiting for slot", "attached", true),
		Entry("move starts", "EvictionBlocked", "EvictionInProgress", "blocked", "joining", true),
		Entry("move message changes", "EvictionInProgress", "EvictionInProgress", "joining", "removing", true),
		Entry("same verdict", "EvictionBlocked", "EvictionBlocked", "blocked", "blocked", false),
		Entry("evacuation blocker appears", "", "ConflictResolutionBlocked", "", "blocked", true),
		Entry("evacuation progress message changes", "ConflictResolutionInProgress", "ConflictResolutionInProgress", "removing", "replacing", true),
		Entry("same evacuation blocker", "ConflictResolutionBlocked", "ConflictResolutionBlocked", "blocked", "blocked", false),
		Entry("unrelated reason changes", "Satisfied", "OutOfEligibleNodes", "eligible", "not eligible", false),
		Entry("unrelated message changes", "Satisfied", "Satisfied", "old", "new", false),
	)

	It("reacts to marker changes and ignores unrelated generation changes", func() {
		oldRV := &v1alpha1.ReplicatedVolume{}
		newRV := oldRV.DeepCopy()
		newRV.Generation = 2
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeFalse())
		newRV.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-0", NodeName: "worker-2"}}
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: newRV, ObjectNew: oldRV})).To(BeTrue())
		oldRV = newRV.DeepCopy()
		newRV.Status.EvictionMoves[0].ReplacementName = "rv-1"
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		oldRV = newRV.DeepCopy()
		newRV.Status.EvictionMoves[0].NodeName = "worker-3"
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: newRV})).To(BeTrue())
		Expect(rvPredicates()[0].Update(event.UpdateEvent{ObjectOld: newRV, ObjectNew: newRV.DeepCopy()})).To(BeFalse())
	})

	It("accepts RV create and delete with eviction or evacuation reasons but no markers", func() {
		for _, reason := range []string{"EvictionBlocked", "EvictionInProgress", "ConflictResolutionBlocked", "ConflictResolutionInProgress"} {
			rv := &v1alpha1.ReplicatedVolume{}
			obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse, Reason: reason})
			Expect(rvPredicates()[0].Create(event.CreateEvent{Object: rv})).To(BeTrue())
			Expect(rvPredicates()[0].Delete(event.DeleteEvent{Object: rv})).To(BeTrue())
		}
	})

	It("accepts create and delete only with markers and conservatively accepts unknown objects", func() {
		for _, marked := range []bool{false, true} {
			rv := &v1alpha1.ReplicatedVolume{}
			if marked {
				rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-0", NodeName: "worker-2"}}
			}
			Expect(rvPredicates()[0].Create(event.CreateEvent{Object: rv})).To(Equal(marked))
			Expect(rvPredicates()[0].Delete(event.DeleteEvent{Object: rv})).To(Equal(marked))
		}
		Expect(rvPredicates()[0].Update(event.UpdateEvent{})).To(BeTrue())
		Expect(rvPredicates()[0].Create(event.CreateEvent{})).To(BeTrue())
		Expect(rvPredicates()[0].Delete(event.DeleteEvent{})).To(BeTrue())
	})
})

var _ = Describe("rspPredicates", func() {
	It("reacts to eligible node revision changes only", func() {
		oldRSP := &v1alpha1.ReplicatedStoragePool{Status: v1alpha1.ReplicatedStoragePoolStatus{EligibleNodesRevision: 1}}
		newRSP := oldRSP.DeepCopy()
		newRSP.Generation++
		p := rspPredicates()[0]
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRSP, ObjectNew: newRSP})).To(BeFalse())
		newRSP.Status.EligibleNodesRevision++
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldRSP, ObjectNew: newRSP})).To(BeTrue())
	})

	It("accepts create and delete only for pools with Evicting nodes", func() {
		p := rspPredicates()[0]
		for _, evicting := range []bool{false, true} {
			rsp := &v1alpha1.ReplicatedStoragePool{Status: v1alpha1.ReplicatedStoragePoolStatus{
				EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: "worker-2", Evicting: evicting}},
			}}
			Expect(p.Create(event.CreateEvent{Object: rsp})).To(Equal(evicting))
			Expect(p.Delete(event.DeleteEvent{Object: rsp})).To(Equal(evicting))
			Expect(p.Generic(event.GenericEvent{Object: rsp})).To(BeFalse())
		}
	})
})

var _ = Describe("llvPredicates", func() {
	DescribeTable("reacts to indexed node changes", func(mutate func(*snc.LVMLogicalVolume), wantUpdate, wantIndexed bool) {
		oldLLV := &snc.LVMLogicalVolume{Status: &snc.LVMLogicalVolumeStatus{NodeName: "worker-2"}}
		obju.SetLabel(oldLLV, v1alpha1.ReplicatedVolumeLabelKey, "rv-a")
		newLLV := oldLLV.DeepCopy()
		mutate(newLLV)
		p := llvPredicates()[0]
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldLLV, ObjectNew: newLLV})).To(Equal(wantUpdate))
		Expect(p.Update(event.UpdateEvent{ObjectOld: newLLV, ObjectNew: oldLLV})).To(Equal(wantUpdate))
		Expect(p.Create(event.CreateEvent{Object: newLLV})).To(Equal(wantIndexed))
		Expect(p.Delete(event.DeleteEvent{Object: newLLV})).To(Equal(wantIndexed))
	},
		Entry("node changes", func(llv *snc.LVMLogicalVolume) { llv.Status.NodeName = "worker-3" }, true, true),
		Entry("label added or removed", func(llv *snc.LVMLogicalVolume) {
			obju.RemoveLabel(llv, v1alpha1.ReplicatedVolumeLabelKey)
		}, true, false),
		Entry("label value and cleanup do not change the indexed node", func(llv *snc.LVMLogicalVolume) {
			obju.SetLabel(llv, v1alpha1.ReplicatedVolumeLabelKey, "rv-b")
			llv.Status.Phase = "Cleaning"
			llv.DeletionTimestamp = new(metav1.Now())
		}, false, true),
		Entry("unchanged", func(*snc.LVMLogicalVolume) {}, false, true),
	)
	It("conservatively accepts updates of unknown objects", func() {
		Expect(llvPredicates()[0].Update(event.UpdateEvent{})).To(BeTrue())
	})
})
