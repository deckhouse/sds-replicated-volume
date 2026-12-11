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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

var _ = Describe("rvPredicates", func() {
	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := rvPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		It("returns true when Generation changes", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when only spec.maintenance changes", func() {
			// Writing or clearing a spec field bumps the generation, so both entering and leaving
			// maintenance wake the controller without a predicate of their own.
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 2,
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Maintenance: v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when DeletionTimestamp appears", func() {
			now := metav1.Now()
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					Generation:        1,
					DeletionTimestamp: &now,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when ReplicatedStorageClassLabelKey changes", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-2",
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Finalizers change", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when nil ObjectNew", func() {
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: &v1alpha1.ReplicatedVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				},
				ObjectNew: nil,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when ReplicatedStorageClassLabelKey appears", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when ReplicatedStorageClassLabelKey disappears", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when only status changes", func() {
			oldRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					ConfigurationGeneration: 1,
				},
			}
			newRV := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					ConfigurationGeneration: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRV,
				ObjectNew: newRV,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})
	})
})

var _ = Describe("rscPredicates", func() {
	DescribeTable("wakes volumes when the effective repair strategy changes", func(
		oldStrategy, newStrategy *v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy, want bool,
	) {
		oldRSC := &v1alpha1.ReplicatedStorageClass{Spec: v1alpha1.ReplicatedStorageClassSpec{EligibleNodesConflictResolutionStrategy: oldStrategy}}
		newRSC := &v1alpha1.ReplicatedStorageClass{Spec: v1alpha1.ReplicatedStorageClassSpec{EligibleNodesConflictResolutionStrategy: newStrategy}}
		for _, p := range rscPredicates() {
			Expect(p.Update(event.UpdateEvent{ObjectOld: oldRSC, ObjectNew: newRSC})).To(Equal(want))
		}
	},
		Entry("Manual to default RollingRepair",
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionManual}, nil, true),
		Entry("default RollingRepair to Manual", nil,
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionManual}, true),
		Entry("Manual to explicit RollingRepair",
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionManual},
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair}, true),
		Entry("explicit RollingRepair to Manual",
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair},
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionManual}, true),
		Entry("defaulting preserves RollingRepair", nil,
			&v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair}, false),
	)

	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := rscPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		It("returns true when ConfigurationGeneration changes", func() {
			oldRSC := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rsc-1",
				},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 1,
				},
			}
			newRSC := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rsc-1",
				},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRSC,
				ObjectNew: newRSC,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when ConfigurationGeneration is the same", func() {
			oldRSC := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rsc-1",
					Generation: 1,
				},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 1,
				},
			}
			newRSC := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rsc-1",
					Generation: 2,
				},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 1,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRSC,
				ObjectNew: newRSC,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true when type assertion fails (conservative)", func() {
			// Pass a non-RSC object.
			oldObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
			}
			newObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldObj,
				ObjectNew: newObj,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})
	})
})

var _ = Describe("rvaPredicates", func() {
	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := rvaPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		It("returns true when Attached condition status changes", func() {
			oldRVA := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rva-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status: metav1.ConditionFalse,
						},
					},
				},
			}
			newRVA := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rva-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVA,
				ObjectNew: newRVA,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when Attached condition reason changes but status is the same", func() {
			oldRVA := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rva-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status: metav1.ConditionFalse,
							Reason: "Reason1",
						},
					},
				},
			}
			newRVA := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rva-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status: metav1.ConditionFalse,
							Reason: "Reason2",
						},
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVA,
				ObjectNew: newRVA,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true when type assertion fails (conservative)", func() {
			// DRBDResourceOperation does not implement StatusConditionObject.
			oldObj := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "op-1"},
				Spec: v1alpha1.DRBDResourceOperationSpec{
					DRBDResourceName: "res-1",
					Type:             v1alpha1.DRBDResourceOperationCreateNewUUID,
				},
			}
			newObj := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "op-1"},
				Spec: v1alpha1.DRBDResourceOperationSpec{
					DRBDResourceName: "res-1",
					Type:             v1alpha1.DRBDResourceOperationCreateNewUUID,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldObj,
				ObjectNew: newObj,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})
	})
})

var _ = Describe("drbdrOpPredicates", func() {
	Describe("CreateFunc", func() {
		var preds []func(event.TypedCreateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := drbdrOpPredicates()
			preds = make([]func(event.TypedCreateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.CreateFunc != nil {
					preds = append(preds, fp.CreateFunc)
				}
			}
		})

		It("returns true when name ends with -formation", func() {
			e := event.TypedCreateEvent[client.Object]{
				Object: &v1alpha1.DRBDResourceOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rv-1-formation",
					},
				},
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when name does not end with -formation", func() {
			e := event.TypedCreateEvent[client.Object]{
				Object: &v1alpha1.DRBDResourceOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rv-1-resize",
					},
				},
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})
	})

	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := drbdrOpPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		It("returns false when name does not end with -formation", func() {
			oldOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-resize",
					Generation: 1,
				},
			}
			newOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-resize",
					Generation: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldOp,
				ObjectNew: newOp,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true when Generation changes", func() {
			oldOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-formation",
					Generation: 1,
				},
			}
			newOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-formation",
					Generation: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldOp,
				ObjectNew: newOp,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Status.Phase changes", func() {
			oldOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
				Status: v1alpha1.DRBDResourceOperationStatus{
					Phase: v1alpha1.DRBDOperationPhasePending,
				},
			}
			newOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
				Status: v1alpha1.DRBDResourceOperationStatus{
					Phase: v1alpha1.DRBDOperationPhaseRunning,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldOp,
				ObjectNew: newOp,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when type assertion fails (conservative)", func() {
			// Pass a non-DRBDResourceOperation object with a "-formation" name.
			oldObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
			}
			newObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldObj,
				ObjectNew: newObj,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when both Status are nil and Generation is the same", func() {
			oldOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
			}
			newOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldOp,
				ObjectNew: newOp,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true when old Status is nil and new Status has Phase", func() {
			oldOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
			}
			newOp := &v1alpha1.DRBDResourceOperation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rv-1-formation",
				},
				Status: v1alpha1.DRBDResourceOperationStatus{
					Phase: v1alpha1.DRBDOperationPhasePending,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldOp,
				ObjectNew: newOp,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})
	})

	Describe("DeleteFunc", func() {
		var preds []func(event.TypedDeleteEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := drbdrOpPredicates()
			preds = make([]func(event.TypedDeleteEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.DeleteFunc != nil {
					preds = append(preds, fp.DeleteFunc)
				}
			}
		})

		It("returns true when name ends with -formation", func() {
			e := event.TypedDeleteEvent[client.Object]{
				Object: &v1alpha1.DRBDResourceOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rv-1-formation",
					},
				},
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when name does not end with -formation", func() {
			e := event.TypedDeleteEvent[client.Object]{
				Object: &v1alpha1.DRBDResourceOperation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rv-1-resize",
					},
				},
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})
	})
})

var _ = Describe("rvrPredicates", func() {
	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := rvrPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		It("returns true when Generation changes (spec.type retype for layout convergence)", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1", Generation: 1},
				Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeDiskful},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1", Generation: 2},
				Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeTieBreaker},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when DatameshRevision changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rvr-1",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rvr-1",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 2,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when DeletionTimestamp appears", func() {
			now := metav1.Now()
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rvr-1",
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rvr-1",
					DeletionTimestamp: &now,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Finalizers change", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rvr-1",
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{"test-finalizer"},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Ready condition status changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(oldRVR, metav1.Condition{
				Type: v1alpha1.ReplicatedVolumeReplicaCondReadyType, Status: metav1.ConditionTrue, Reason: "Ready",
			})
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(newRVR, metav1.Condition{
				Type: v1alpha1.ReplicatedVolumeReplicaCondReadyType, Status: metav1.ConditionFalse, Reason: "QuorumLost",
			})
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Ready condition message changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(oldRVR, metav1.Condition{
				Type: v1alpha1.ReplicatedVolumeReplicaCondReadyType, Status: metav1.ConditionTrue, Reason: "Ready", Message: "old",
			})
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(newRVR, metav1.Condition{
				Type: v1alpha1.ReplicatedVolumeReplicaCondReadyType, Status: metav1.ConditionTrue, Reason: "Ready", Message: "new",
			})
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Attached condition status changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(oldRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
				Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonAttached,
			})
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(newRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonIOSuspended,
			})
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		// The load-bearing case for the RV AttachedReady condition: the replica
		// controller can change only the reason of Attached, leaving status.attachment
		// byte-identical. The condition list is then the ONLY channel that can wake the
		// RV, so dropping Attached from it would silently stop AttachedReady (and with
		// it Ready=AttachmentNotReady) from ever being recomputed.
		It("returns true when Attached condition reason changes while the status stays False", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(oldRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonAttachmentFailed,
			})
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(newRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonAgentNotReady,
			})
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		// A tie-breaker being promoted in place has no status.backingVolume until D∅,
		// so BackingVolumeReady is the only change that can wake the RV to admit
		// the promotion once its prepared LLV is ready.
		It("returns true when BackingVolumeReady condition status changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(oldRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondBackingVolumeReadyType,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondBackingVolumeReadyReasonProvisioning,
			})
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			obju.SetStatusCondition(newRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondBackingVolumeReadyType,
				Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondBackingVolumeReadyReasonReady,
			})
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Quorum changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Quorum: ptr.To(true),
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Attachment appears", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Attachment: &v1alpha1.ReplicatedVolumeReplicaStatusAttachment{
						DevicePath: "/dev/drbd1000",
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Attachment.InUse changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Attachment: &v1alpha1.ReplicatedVolumeReplicaStatusAttachment{
						DevicePath: "/dev/drbd1000",
						InUse:      false,
					},
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Attachment: &v1alpha1.ReplicatedVolumeReplicaStatusAttachment{
						DevicePath: "/dev/drbd1000",
						InUse:      true,
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Peers ConnectionEstablishedOn changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Peers: []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
						{Name: "rvr-2", ConnectionState: v1alpha1.ConnectionStateConnected, ConnectionEstablishedOn: []string{"net-A"}},
					},
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Peers: []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
						{Name: "rvr-2", ConnectionState: v1alpha1.ConnectionStateConnected, ConnectionEstablishedOn: []string{"net-A", "net-B"}},
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns true when Peers BackingVolumeState changes", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Peers: []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
						{Name: "rvr-2", ConnectionState: v1alpha1.ConnectionStateConnected, BackingVolumeState: v1alpha1.DiskStateInconsistent},
					},
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Peers: []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
						{Name: "rvr-2", ConnectionState: v1alpha1.ConnectionStateConnected, BackingVolumeState: v1alpha1.DiskStateUpToDate},
					},
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when no relevant fields change", func() {
			oldRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Generation: 2,
					Finalizers: []string{"test-finalizer"},
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
				},
			}
			newRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Generation: 2, // Same generation → spec-driven reaction does not fire.
					Finalizers: []string{"test-finalizer"},
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
				},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldRVR,
				ObjectNew: newRVR,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true when type assertion fails (conservative)", func() {
			// Pass a non-RVR object.
			oldObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
			}
			newObj := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
			}
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: oldObj,
				ObjectNew: newObj,
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})
	})
})

var _ = Describe("rspPredicates", func() {
	Describe("UpdateFunc", func() {
		var preds []func(event.TypedUpdateEvent[client.Object]) bool

		BeforeEach(func() {
			predicates := rspPredicates()
			preds = make([]func(event.TypedUpdateEvent[client.Object]) bool, 0)
			for _, p := range predicates {
				if fp, ok := p.(predicate.TypedFuncs[client.Object]); ok && fp.UpdateFunc != nil {
					preds = append(preds, fp.UpdateFunc)
				}
			}
		})

		newRSP := func(revision int64, zones []string) *v1alpha1.ReplicatedStoragePool {
			return &v1alpha1.ReplicatedStoragePool{
				ObjectMeta: metav1.ObjectMeta{Name: "rsp-1"},
				Spec:       v1alpha1.ReplicatedStoragePoolSpec{Zones: zones},
				Status: v1alpha1.ReplicatedStoragePoolStatus{
					EligibleNodesRevision: revision,
				},
			}
		}

		It("returns true when EligibleNodesRevision changes", func() {
			// The revision moves on the eligible node set AND on the zone of any of them, which
			// is the only way a node changing zones reaches this controller: no replica
			// condition looks at zones, so nothing else would wake it.
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: newRSP(1, []string{"zone-a"}),
				ObjectNew: newRSP(2, []string{"zone-a"}),
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})

		It("returns false when the revision is unchanged", func() {
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: newRSP(7, []string{"zone-a", "zone-b"}),
				ObjectNew: newRSP(7, []string{"zone-a", "zone-b"}),
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeFalse())
			}
		})

		It("returns true for a non-RSP object", func() {
			// Conservative: an object this predicate cannot read is not one it may filter out.
			e := event.TypedUpdateEvent[client.Object]{
				ObjectOld: &v1alpha1.ReplicatedVolume{},
				ObjectNew: &v1alpha1.ReplicatedVolume{},
			}

			for _, pred := range preds {
				Expect(pred(e)).To(BeTrue())
			}
		})
	})
})

var _ = Describe("rspPredicates DeleteFunc", func() {
	It("does not wake volumes when the pool is deleted", func() {
		// A deleted pool has no eligible nodes to recompute placement from, and the pass could
		// not read it anyway: getRSP treats a missing pool as an error, so every woken volume
		// would only log a failure and back off.
		for _, p := range rspPredicates() {
			fp, ok := p.(predicate.TypedFuncs[client.Object])
			if !ok || fp.DeleteFunc == nil {
				continue
			}
			Expect(fp.DeleteFunc(event.TypedDeleteEvent[client.Object]{
				Object: &v1alpha1.ReplicatedStoragePool{
					ObjectMeta: metav1.ObjectMeta{Name: "rsp-1"},
				},
			})).To(BeFalse())
		}
	})
})

var _ = Describe("rnePredicates", func() {
	It("wakes creation, cancellation and deletion, but ignores request status and metadata updates", func() {
		pred := predicate.And(rnePredicates()...)
		live := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}}
		deleting := live.DeepCopy()
		deleting.DeletionTimestamp = new(metav1.Now())
		Expect(pred.Create(event.CreateEvent{Object: live})).To(BeTrue())
		Expect(pred.Delete(event.DeleteEvent{Object: live})).To(BeTrue())
		Expect(pred.Delete(event.DeleteEvent{Object: deleting})).To(BeTrue())
		Expect(pred.Update(event.UpdateEvent{ObjectOld: live, ObjectNew: deleting})).To(BeTrue())
		changed := live.DeepCopy()
		changed.Status.Reason = "HandedOffToEvacuation"
		obju.AddFinalizer(changed, v1alpha1.RNEControllerFinalizer)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: live, ObjectNew: changed})).To(BeFalse())
		Expect(pred.Update(event.UpdateEvent{ObjectOld: deleting, ObjectNew: deleting.DeepCopy()})).To(BeFalse())
		Expect(pred.Generic(event.GenericEvent{Object: live})).To(BeFalse())
	})
})

var _ = Describe("rvPredicates eviction marker updates", func() {
	It("wakes a late marker write even after the RNE deletion event", func() {
		pred := predicate.And(rvPredicates()...)
		oldRV := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-1"}}
		marked := oldRV.DeepCopy()
		marked.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldRV, ObjectNew: marked})).To(BeTrue())
		Expect(pred.Update(event.UpdateEvent{ObjectOld: marked, ObjectNew: oldRV})).To(BeTrue())
		bound := marked.DeepCopy()
		bound.Status.EvictionMoves[0].ReplacementName = "rv-1-1"
		Expect(pred.Update(event.UpdateEvent{ObjectOld: marked, ObjectNew: bound})).To(BeTrue())
		Expect(pred.Update(event.UpdateEvent{ObjectOld: bound, ObjectNew: bound.DeepCopy()})).To(BeFalse())
	})
})
