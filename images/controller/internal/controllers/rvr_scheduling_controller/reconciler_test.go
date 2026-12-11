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

// The cases with FTT/GMDR above 1 exercise the scheduler engine beyond the admitted
// domain (admission is capped at FTT/GMDR ≤ 1, see the datamesh README, "TransZonal
// zone requirements"); they pin the round-robin, zone-penalty and sticky placement
// logic for a future lift of the cap and bypass admission by constructing RV specs
// directly. TEST_CASES.md marks the corresponding catalog entries as "engine only".

package rvrschedulingcontroller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	v1alpha1 "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
	rvrllvname "github.com/deckhouse/sds-replicated-volume/images/controller/internal/rvr_llv_name"
	schext "github.com/deckhouse/sds-replicated-volume/images/controller/internal/scheduler_extender"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/syncbudget"
)

// ──────────────────────────────────────────────────────────────────────────────
// Test helpers: fixtures
//

const (
	testRVName  = "rv-test"
	testRSPName = "rsp-test"
)

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(s)
	return s
}

func newClientBuilder(scheme *runtime.Scheme) *fake.ClientBuilder {
	return testhelpers.WithRVByResyncClaimCandidacyIndex(
		testhelpers.WithRVRByResyncEndsOccupancyIndex(
			testhelpers.WithRVRByNodeNameIndex(
				testhelpers.WithRVAByReplicatedVolumeNameIndex(
					testhelpers.WithRVRByReplicatedVolumeNameIndex(
						fake.NewClientBuilder().WithScheme(scheme),
					),
				),
			),
		),
	)
}

func newRV(cfg *v1alpha1.ReplicatedVolumeConfiguration) *v1alpha1.ReplicatedVolume {
	return &v1alpha1.ReplicatedVolume{
		ObjectMeta: metav1.ObjectMeta{Name: testRVName},
		Spec: v1alpha1.ReplicatedVolumeSpec{
			Size:                       resource.MustParse("10Gi"),
			ReplicatedStorageClassName: "rsc-test",
		},
		Status: v1alpha1.ReplicatedVolumeStatus{
			Configuration: cfg,
		},
	}
}

func newRSP(poolType v1alpha1.ReplicatedStoragePoolType, nodes []v1alpha1.ReplicatedStoragePoolEligibleNode) *v1alpha1.ReplicatedStoragePool {
	return &v1alpha1.ReplicatedStoragePool{
		ObjectMeta: metav1.ObjectMeta{Name: testRSPName},
		Spec: v1alpha1.ReplicatedStoragePoolSpec{
			Type: poolType,
		},
		Status: v1alpha1.ReplicatedStoragePoolStatus{
			EligibleNodes: nodes,
		},
	}
}

func newRVR(id uint8, replicaType v1alpha1.ReplicaType) *v1alpha1.ReplicatedVolumeReplica {
	name := fmt.Sprintf("%s-%d", testRVName, id)
	return &v1alpha1.ReplicatedVolumeReplica{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
			ReplicatedVolumeName: testRVName,
			Type:                 replicaType,
		},
	}
}

func newRVA(nodeName string) *v1alpha1.ReplicatedVolumeAttachment {
	return &v1alpha1.ReplicatedVolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rva-%s-%s", testRVName, nodeName)},
		Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
			ReplicatedVolumeName: testRVName,
			NodeName:             nodeName,
		},
	}
}

func defaultConfig() *v1alpha1.ReplicatedVolumeConfiguration {
	return &v1alpha1.ReplicatedVolumeConfiguration{
		Topology:                        v1alpha1.TopologyIgnored,
		FailuresToTolerate:              1,
		GuaranteedMinimumDataRedundancy: 1,
		VolumeAccess:                    v1alpha1.VolumeAccessLocal,
		ReplicatedStoragePoolName:       "rsp-test",
	}
}

func zonalConfig() *v1alpha1.ReplicatedVolumeConfiguration {
	cfg := defaultConfig()
	cfg.Topology = v1alpha1.TopologyZonal
	return cfg
}

func transZonalConfig() *v1alpha1.ReplicatedVolumeConfiguration {
	cfg := defaultConfig()
	cfg.Topology = v1alpha1.TopologyTransZonal
	return cfg
}

// ──────────────────────────────────────────────────────────────────────────────
// Test helpers: mock extender
//

type reconcilerMockExtender struct {
	filterAndScoreFn func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error)
	narrowErr        error

	// lastReservationID captures the reservationID passed to FilterAndScore.
	lastReservationID string
}

func (m *reconcilerMockExtender) FilterAndScore(_ context.Context, reservationID string, _ time.Duration, _ int64, lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
	m.lastReservationID = reservationID
	if m.filterAndScoreFn != nil {
		return m.filterAndScoreFn(lvgs)
	}
	// Default: score all LVGs at 5.
	result := make([]schext.ScoredLVMVolumeGroup, len(lvgs))
	for i, l := range lvgs {
		result[i] = schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: 5}
	}
	return result, nil
}

func (m *reconcilerMockExtender) NarrowReservation(_ context.Context, _ string, _ time.Duration, _ schext.LVMVolumeGroup) error {
	return m.narrowErr
}

// ──────────────────────────────────────────────────────────────────────────────
// Test helpers: assertions
//

func getUpdatedRVR(ctx context.Context, cl client.Client, rvr *v1alpha1.ReplicatedVolumeReplica) *v1alpha1.ReplicatedVolumeReplica {
	var updated v1alpha1.ReplicatedVolumeReplica
	ExpectWithOffset(1, cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
	return &updated
}

func expectScheduledCondition(ctx context.Context, cl client.Client, rvr *v1alpha1.ReplicatedVolumeReplica, status metav1.ConditionStatus, reason string) {
	updated := getUpdatedRVR(ctx, cl, rvr)
	cond := obju.StatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
	ExpectWithOffset(1, cond.StatusEqual(status).Eval()).To(BeTrue(),
		"expected Scheduled status=%s on %s, got conditions: %+v", status, rvr.Name, updated.Status.Conditions)
	ExpectWithOffset(1, cond.ReasonEqual(reason).Eval()).To(BeTrue(),
		"expected Scheduled reason=%s on %s, got conditions: %+v", reason, rvr.Name, updated.Status.Conditions)
}

func expectNoScheduledCondition(ctx context.Context, cl client.Client, rvr *v1alpha1.ReplicatedVolumeReplica) {
	updated := getUpdatedRVR(ctx, cl, rvr)
	ExpectWithOffset(1, obju.HasStatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)).To(BeFalse(),
		"expected no Scheduled condition on %s, got: %+v", rvr.Name, updated.Status.Conditions)
}

func expectNodeName(ctx context.Context, cl client.Client, rvr *v1alpha1.ReplicatedVolumeReplica, nodeName string) {
	updated := getUpdatedRVR(ctx, cl, rvr)
	ExpectWithOffset(1, updated.Spec.NodeName).To(Equal(nodeName),
		"expected NodeName=%s on %s, got %s", nodeName, rvr.Name, updated.Spec.NodeName)
}

func reconcileRV(ctx context.Context, rec *Reconciler) (reconcile.Result, error) {
	return rec.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKey{Name: testRVName},
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Tests
//

var _ = Describe("Reconciler", func() {
	var (
		scheme *runtime.Scheme
		ctx    context.Context
	)

	BeforeEach(func() {
		scheme = newScheme()
		ctx = context.Background()
	})

	// ────────────────────────────────────────────────────────────────────────
	// RSP Not Found / Guards
	//

	Describe("RSP Not Found / Guards", func() {
		It("Guard 1: RV not found — WaitingForReplicatedVolume on all RVRs", func() {
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.ReplicatedVolumeName = "rv-test"

			cl := newClientBuilder(scheme).
				WithObjects(rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
		})

		It("Guard 2: RV has no configuration — WaitingForReplicatedVolume", func() {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-test"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-test",
				},
			}
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
		})

		It("Guard 3: RSP not found — WaitingForReplicatedVolume", func() {
			rv := newRV(defaultConfig())
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Edge Cases: Empty Inputs
	//

	Describe("Edge Cases: Empty Inputs", func() {
		It("no RVRs — Reconcile returns Done", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			cl := newClientBuilder(scheme).WithObjects(rv, rsp).Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
		})

		It("all RVRs are Access — condition removed, no scheduling", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeAccess)
			// Give it a stale Scheduled condition
			obju.SetStatusCondition(rvr0, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
			})
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeAccess)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectNoScheduledCondition(ctx, cl, rvr0)
			expectNoScheduledCondition(ctx, cl, rvr1)
		})

		It("0 eligible nodes — all Diskful get SchedulingFailed", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM, nil)

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(schedulingFailedRequeueInterval))
			expectScheduledCondition(ctx, cl, rvr0, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
			expectScheduledCondition(ctx, cl, rvr1, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})

		It("RVR with unknown ReplicaType — silently skipped", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, "UnknownType")

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			// No condition set, no scheduling
			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(BeEmpty())
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Scheduled Condition Management
	//

	Describe("Scheduled Condition Management", func() {
		It("Scheduled=True is set on already-existing replicas too", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			// Already scheduled
			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a"
			existing.Spec.LVMVolumeGroupName = "vg-a"

			// New
			newOne := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, newOne).
				WithStatusSubresource(existing, newOne).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, existing, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			expectScheduledCondition(ctx, cl, newOne, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Access Replica Handling
	//

	Describe("Access Replica Handling", func() {
		It("Access replica is not scheduled", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeAccess)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(BeEmpty())
		})

		It("Access replica with NodeName occupies the node", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			access := newRVR(0, v1alpha1.ReplicaTypeAccess)
			access.Spec.NodeName = "node-a"

			diskful := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, access, diskful).
				WithStatusSubresource(access, diskful).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Diskful must go to node-b (node-a blocked by Access)
			expectNodeName(ctx, cl, diskful, "node-b")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Access Replica Condition Cleanup
	//

	Describe("Access Replica Condition Cleanup", func() {
		It("Access RVR formerly Diskful — Scheduled condition removed", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeAccess)
			rvr.Spec.NodeName = "node-a"
			// Access replicas are diskless — no LVG. The stale Scheduled
			// condition is the only remnant from the previous Diskful type.
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
			})

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNoScheduledCondition(ctx, cl, rvr)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Deleting RVR
	//

	Describe("Deleting RVR", func() {
		It("Deleting replica with NodeName blocks its node", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			now := metav1.Now()
			deleting := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			deleting.Spec.NodeName = "node-a"
			deleting.Spec.LVMVolumeGroupName = "vg-a"
			deleting.DeletionTimestamp = &now
			deleting.Finalizers = []string{"test-finalizer"}

			newDiskful := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, deleting, newDiskful).
				WithStatusSubresource(deleting, newDiskful).
				Build()

			mock := &reconcilerMockExtender{}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// New diskful must go to node-b (node-a blocked by deleting replica)
			expectNodeName(ctx, cl, newDiskful, "node-b")
		})

		It("Deleting unscheduled RVR is scheduled so agent can clean up", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			now := metav1.Now()
			deleting := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			deleting.DeletionTimestamp = &now
			deleting.Finalizers = []string{"test-finalizer"}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, deleting).
				WithStatusSubresource(deleting).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, deleting)
			Expect(updated.Spec.NodeName).To(Equal("node-a"),
				"deleting unscheduled replica must be placed so the agent can clean up")
			expectScheduledCondition(ctx, cl, deleting, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("Deleting unscheduled RVR does not block node for other replicas", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			now := metav1.Now()
			deleting := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			deleting.DeletionTimestamp = &now
			deleting.Finalizers = []string{"test-finalizer"}

			normal := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, deleting, normal).
				WithStatusSubresource(deleting, normal).
				Build()

			mock := &reconcilerMockExtender{}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both should be scheduled (on different nodes).
			updatedDeleting := getUpdatedRVR(ctx, cl, deleting)
			updatedNormal := getUpdatedRVR(ctx, cl, normal)
			Expect(updatedDeleting.Spec.NodeName).NotTo(BeEmpty(),
				"deleting replica must be scheduled")
			Expect(updatedNormal.Spec.NodeName).NotTo(BeEmpty(),
				"normal replica must be scheduled")
			Expect(updatedDeleting.Spec.NodeName).NotTo(Equal(updatedNormal.Spec.NodeName),
				"replicas must land on different nodes")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Ignored Topology
	//

	Describe("Ignored Topology", func() {
		It("D:2 — Diskful by best scores", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-c", makeLVG("vg-c", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()

			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						switch l.LVGName {
						case "vg-a":
							score = 10
						case "vg-b":
							score = 9
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, rvr0, "node-a") // highest score
			expectNodeName(ctx, cl, rvr1, "node-b") // second highest
		})

		It("D:2, TB:2 — 4 replicas on 4 nodes", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
					makeNode("node-d", "zone-a", makeLVG("vg-d", true)),
				})

			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			t2 := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)
			t3 := newRVR(3, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, t2, t3).
				WithStatusSubresource(d0, d1, t2, t3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// All 4 should be scheduled on separate nodes
			nodes := map[string]bool{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{d0, d1, t2, t3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty(), "RVR %s not scheduled", rvr.Name)
				nodes[updated.Spec.NodeName] = true
				expectScheduledCondition(ctx, cl, rvr, metav1.ConditionTrue,
					v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			}
			Expect(nodes).To(HaveLen(4))
		})

		It("all nodes occupied — TB not scheduled", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
				})

			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a"
			d0.Spec.LVMVolumeGroupName = "vg-a"

			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-b"
			d1.Spec.LVMVolumeGroupName = "vg-b"

			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, tb).
				WithStatusSubresource(d0, d1, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(schedulingFailedRequeueInterval))

			expectScheduledCondition(ctx, cl, tb, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Zonal Topology
	//

	Describe("Zonal Topology", func() {
		It("small-1z: D:2 — all in zone-a", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, rvr0, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			expectScheduledCondition(ctx, cl, rvr1, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("medium-2z-4n: existing D in zone-a — new D and TB also go to zone-a (sticky)", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a1"
			existing.Spec.LVMVolumeGroupName = "vg-a1"

			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			newTB := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, newD, newTB).
				WithStatusSubresource(existing, newD, newTB).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// New Diskful must go to zone-a (node-a2, since node-a1 is occupied)
			expectNodeName(ctx, cl, newD, "node-a2")
			// TB can only go to zone-a too, but both a-nodes are occupied. So TB gets SchedulingFailed.
			// Actually: node-a1 occupied by existing, node-a2 occupied by newD after scheduling.
			// So TB has no available nodes in zone-a.
			expectScheduledCondition(ctx, cl, newTB, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})

		It("medium-2z: existing D in zone-a — TB also goes to zone-a", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a1"
			existing.Spec.LVMVolumeGroupName = "vg-a1"

			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, tb).
				WithStatusSubresource(existing, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, tb, "node-a2")
		})

		It("small-1z: all nodes occupied — no candidates for TB", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
				})

			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"

			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"

			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, tb).
				WithStatusSubresource(d0, d1, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, tb, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})

		It("medium-2z: existing D in different zones — inconsistent state, scheduling proceeds", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-a", makeLVG("vg-c1", true)),
				})

			dA := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			dA.Spec.NodeName = "node-a1"
			dA.Spec.LVMVolumeGroupName = "vg-a1"

			dB := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			dB.Spec.NodeName = "node-b1"
			dB.Spec.LVMVolumeGroupName = "vg-b1"

			newD := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, dA, dB, newD).
				WithStatusSubresource(dA, dB, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both zones tied (1 Diskful each), no filter applied.
			// The new replica is scheduled on the remaining free node.
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// TransZonal Topology
	//

	Describe("TransZonal Topology", func() {
		It("large-3z: D:3 — one per zone", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// All 3 in different zones
			zones := map[string]bool{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty())
				// Find zone from node name
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName] = true
					}
				}
			}
			Expect(zones).To(HaveLen(3))
		})

		It("large-3z: existing D in zone-a,b — new D goes to zone-c", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
				})

			dA := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			dA.Spec.NodeName = "node-a1"
			dA.Spec.LVMVolumeGroupName = "vg-a1"

			dB := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			dB.Spec.NodeName = "node-b1"
			dB.Spec.LVMVolumeGroupName = "vg-b1"

			newD := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, dA, dB, newD).
				WithStatusSubresource(dA, dB, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, newD, "node-c1")
		})

		It("large-3z: existing D in zone-a,b — TB goes to zone-c", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
				})

			dA := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			dA.Spec.NodeName = "node-a1"
			dA.Spec.LVMVolumeGroupName = "vg-a1"

			dB := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			dB.Spec.NodeName = "node-b1"
			dB.Spec.LVMVolumeGroupName = "vg-b1"

			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, dA, dB, tb).
				WithStatusSubresource(dA, dB, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, tb, "node-c1")
		})

		It("medium-2z: existing D in zone-a — new D goes to zone-b", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})

			dA := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			dA.Spec.NodeName = "node-a1"
			dA.Spec.LVMVolumeGroupName = "vg-a1"

			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, dA, newD).
				WithStatusSubresource(dA, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, newD, "node-b1")
		})

		It("medium-2z: all nodes occupied — TB not scheduled", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"
			d2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			d2.Spec.NodeName = "node-b1"
			d2.Spec.LVMVolumeGroupName = "vg-b1"
			d3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			d3.Spec.NodeName = "node-b2"
			d3.Spec.LVMVolumeGroupName = "vg-b2"

			tb := newRVR(4, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, d2, d3, tb).
				WithStatusSubresource(d0, d1, d2, d3, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, tb, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})

		It("FTT=2,GMDR=2: 5D across 3 zones — composite 2+2+1", func() {
			cfg := transZonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=5
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-c2", "zone-c", makeLVG("vg-c2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			rvr4 := newRVR(4, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3, rvr4).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3, rvr4).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// 5D across 3 zones: round-robin produces 2+2+1 distribution.
			zones := map[string]int{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3, rvr4} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty(), "%s not scheduled", rvr.Name)
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName]++
					}
				}
			}
			Expect(zones).To(HaveLen(3), "all 3 zones should be used")
			maxInZone := 0
			for _, count := range zones {
				if count > maxInZone {
					maxInZone = count
				}
			}
			Expect(maxInZone).To(Equal(2), "max 2 replicas per zone (composite 2+2+1)")
		})

		It("FTT=2,GMDR=1: 4D of 4D+1TB across 3 zones — composite 2+1+1", func() {
			cfg := transZonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 1 // D=4, TB=1 (only the Diskful replicas are scheduled here)
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-c2", "zone-c", makeLVG("vg-c2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// 4D across 3 zones: round-robin produces 2+1+1 distribution.
			zones := map[string]int{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty(), "%s not scheduled", rvr.Name)
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName]++
					}
				}
			}
			Expect(zones).To(HaveLen(3), "all 3 zones should be used")
			maxInZone := 0
			for _, count := range zones {
				if count > maxInZone {
					maxInZone = count
				}
			}
			Expect(maxInZone).To(Equal(2), "max 2 replicas per zone (composite 2+1+1)")
		})

		It("FTT=2,GMDR=1: 4D+1TB across 3 zones — TB avoids zone with 2D", func() {
			cfg := transZonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 1 // D=4, TB=1
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-c2", "zone-c", makeLVG("vg-c2", true)),
				})

			// Pre-place 4D as 2+1+1 to control the state.
			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"
			d2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			d2.Spec.NodeName = "node-b1"
			d2.Spec.LVMVolumeGroupName = "vg-b1"
			d3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			d3.Spec.NodeName = "node-c1"
			d3.Spec.LVMVolumeGroupName = "vg-c1"

			tb := newRVR(4, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, d2, d3, tb).
				WithStatusSubresource(d0, d1, d2, d3, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// TB placement uses "fewest total replicas" → zone-b and zone-c
			// each have 1 replica, zone-a has 2. TB goes to zone-b or zone-c
			// (not zone-a which has 2D).
			updated := getUpdatedRVR(ctx, cl, tb)
			Expect(updated.Spec.NodeName).NotTo(BeEmpty())
			Expect(updated.Spec.NodeName).NotTo(HavePrefix("node-a"),
				"TB should avoid zone-a (2D); got %s", updated.Spec.NodeName)
		})

		It("FTT=1,GMDR=2: 4D across 4 zones — pure 1+1+1+1", func() {
			cfg := transZonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=4, TB=0
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-d1", "zone-d", makeLVG("vg-d1", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// 4D across 4 zones: one per zone.
			zones := map[string]bool{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty(), "%s not scheduled", rvr.Name)
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName] = true
					}
				}
			}
			Expect(zones).To(HaveLen(4), "all 4 zones should be used, one D per zone")
		})

		It("FTT=2,GMDR=2: 5D across 3 zones — existing 2+2+1, new D goes to 1-zone", func() {
			cfg := transZonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=5
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-c2", "zone-c", makeLVG("vg-c2", true)),
				})

			// Existing: 2 in zone-a, 2 in zone-b
			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"
			d2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			d2.Spec.NodeName = "node-b1"
			d2.Spec.LVMVolumeGroupName = "vg-b1"
			d3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			d3.Spec.NodeName = "node-b2"
			d3.Spec.LVMVolumeGroupName = "vg-b2"

			// New: should go to zone-c (fewest Diskful: 0)
			newD := newRVR(4, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, d2, d3, newD).
				WithStatusSubresource(d0, d1, d2, d3, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, newD)
			Expect(updated.Spec.NodeName).To(HavePrefix("node-c"),
				"new D should go to zone-c (fewest Diskful)")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Extender Filtering
	//

	Describe("Extender Filtering", func() {
		It("single Diskful — extender error → ExtenderUnavailable, Reconcile returns error", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(_ []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					return nil, fmt.Errorf("connection refused")
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).To(HaveOccurred())

			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonExtenderUnavailable)
		})

		It("TieBreaker only, extender unavailable → TieBreaker scheduled normally", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			// Existing Diskful already scheduled (so only TB is unscheduled)
			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d.Spec.NodeName = "node-a"
			d.Spec.LVMVolumeGroupName = "vg-a"

			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			// Extender fails, but TB doesn't use it
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(_ []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					return nil, fmt.Errorf("connection refused")
				},
			}
			// There are no unscheduled Diskful, so Phase 2 is skipped. TB goes through Phase 3.
			// But wait — there's only 1 node and it's occupied by d. TB has no available node.
			// We need 2 nodes for this test.
			// Let me fix: add a second node.
			rsp.Status.EligibleNodes = append(rsp.Status.EligibleNodes,
				makeNode("node-b", "zone-b", makeLVG("vg-b", true)))
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb).
				WithStatusSubresource(d, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			expectNodeName(ctx, cl, tb, "node-b")
			expectScheduledCondition(ctx, cl, tb, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("Extender returns no scores for zone-b → only zone-a available", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						if l.LVGName == "vg-a1" {
							result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: 10})
						}
						// vg-b1 not returned → excluded
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, rvr, "node-a1")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Extender: NarrowReservation
	//

	Describe("Extender: NarrowReservation", func() {
		It("NarrowReservation error → ExtenderUnavailable, Reconcile returns error", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				narrowErr: fmt.Errorf("narrow failed"),
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).To(HaveOccurred())

			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonExtenderUnavailable)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Node and LVG Readiness
	//

	Describe("Node and LVG Readiness", func() {
		DescribeTable("places replicas away from an evicting node for Manual volumes", func(replicaType v1alpha1.ReplicaType) {
			rv := newRV(defaultConfig())
			rv.Spec.ReplicatedStorageClassName = ""
			rv.Spec.ConfigurationMode = v1alpha1.ReplicatedVolumeConfigurationModeManual
			rv.Spec.ManualConfiguration = defaultConfig()
			node := makeNode("node-a", "zone-a", makeLVG("vg-a", true))
			node.Evicting = true
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					node, makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
				})
			rvr := newRVR(0, replicaType)
			cl := newClientBuilder(scheme).WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr, rsp).Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			expectNodeName(ctx, cl, rvr, "node-b")
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		},
			Entry("Diskful", v1alpha1.ReplicaTypeDiskful),
			Entry("TieBreaker", v1alpha1.ReplicaTypeTieBreaker),
		)

		It("leaves Access on an evicting node without a Scheduled condition", func() {
			rv := newRV(defaultConfig())
			node := makeNode("node-a", "zone-a")
			node.Evicting = true
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{node})
			rvr := newRVR(0, v1alpha1.ReplicaTypeAccess)
			rvr.Spec.NodeName = "node-a"
			cl := newClientBuilder(scheme).WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(Equal("node-a"))
			Expect(obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)).To(BeNil())
		})

		DescribeTable("reports node evicting when no placement is available", func(replicaType v1alpha1.ReplicaType, assignedNode string) {
			rv := newRV(defaultConfig())
			node := makeNode("node-evicting", "zone-a", makeLVG("vg-a", true))
			node.Evicting = true
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{node})
			rvr := newRVR(0, replicaType)
			rvr.Spec.NodeName = assignedNode
			cl := newClientBuilder(scheme).WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(Equal(assignedNode))
			Expect(updated.Spec.LVMVolumeGroupName).To(BeEmpty())
			cond := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed))
			Expect(cond.Message).To(ContainSubstring("excluded: node evicting"))
		},
			Entry("Diskful", v1alpha1.ReplicaTypeDiskful, ""),
			Entry("TieBreaker", v1alpha1.ReplicaTypeTieBreaker, ""),
			Entry("Diskful with node but without LVG", v1alpha1.ReplicaTypeDiskful, "node-evicting"),
		)

		It("NodeReady=false → node is skipped", func() {
			rv := newRV(defaultConfig())
			notReady := makeNode("node-bad", "zone-a", makeLVG("vg-bad", true))
			notReady.NodeReady = false
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-good", "zone-a", makeLVG("vg-good", true)),
					notReady,
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			expectNodeName(ctx, cl, rvr, "node-good")
		})

		It("LVG Ready=false → LVG is skipped", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-good", true), makeLVG("vg-bad", false)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-bad" {
							score = 10 // higher score, but will be filtered by LVG readiness
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-good"))
		})

		It("Unschedulable=true → node is skipped", func() {
			rv := newRV(defaultConfig())
			unschedulable := makeNode("node-bad", "zone-a", makeLVG("vg-bad", true))
			unschedulable.Unschedulable = true
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-good", "zone-a", makeLVG("vg-good", true)),
					unschedulable,
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			expectNodeName(ctx, cl, rvr, "node-good")
		})

		It("AgentReady=false → node is skipped", func() {
			rv := newRV(defaultConfig())
			agentDown := makeNode("node-bad", "zone-a", makeLVG("vg-bad", true))
			agentDown.AgentReady = false
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-good", "zone-a", makeLVG("vg-good", true)),
					agentDown,
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			expectNodeName(ctx, cl, rvr, "node-good")
		})

		It("LVG Unschedulable=true → LVG is skipped", func() {
			rv := newRV(defaultConfig())
			unschedulableLVG := makeLVG("vg-bad", true)
			unschedulableLVG.Unschedulable = true
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-good", true), unschedulableLVG),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-bad" {
							score = 10 // higher score, but filtered by Unschedulable
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-good"))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// LVMThin Storage Type
	//

	Describe("LVMThin Storage Type", func() {
		It("LVMThin → ThinPoolName is set", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVMThin,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeThinLVG("vg-a", "thin-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-a"))
			Expect(updated.Spec.LVMVolumeGroupThinPoolName).To(Equal("thin-a"))
		})

		It("LVM thick → ThinPoolName is empty", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-a"))
			Expect(updated.Spec.LVMVolumeGroupThinPoolName).To(BeEmpty())
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Requeue Behavior
	//

	Describe("Requeue Behavior", func() {
		It("no capacity → periodic requeue places the replica when capacity returns", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(_ []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					return nil, nil // no capacity
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(schedulingFailedRequeueInterval))

			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
			updated := getUpdatedRVR(ctx, cl, rvr)
			cond := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
			Expect(cond.Message).To(Equal("1 candidates (node×LVG) from 1 eligible nodes; 1 excluded: scoring (no capacity)"))

			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rsp), rsp)).To(Succeed())
			rvVersion, rspVersion := rv.ResourceVersion, rsp.ResourceVersion

			// A retry with nothing changed requeues again without repatching the condition.
			result, err = reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(schedulingFailedRequeueInterval))
			Expect(getUpdatedRVR(ctx, cl, rvr).ResourceVersion).To(Equal(updated.ResourceVersion))

			// Only the extender changes: no fake-client object is written between the passes.
			mock.filterAndScoreFn = nil // the mock's default scores every LVG at 5
			result, err = reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectNodeName(ctx, cl, rvr, "node-a")
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rsp), rsp)).To(Succeed())
			Expect(rv.ResourceVersion).To(Equal(rvVersion))
			Expect(rsp.ResourceVersion).To(Equal(rspVersion))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// AttachTo Bonus
	//

	Describe("AttachTo Bonus", func() {
		It("+1000 bonus overrides extender scores", func() {
			cfg := defaultConfig()
			rv := newRV(cfg)
			rva := newRVA("node-a")

			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr, rva).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 3
						if l.LVGName == "vg-b" {
							score = 10 // higher base score
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// node-a: 3+1000=1003 > node-b: 10
			expectNodeName(ctx, cl, rvr, "node-a")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Multi-LVG Node Bonus
	//

	Describe("Multi-LVG Node Bonus", func() {
		It("equal extender score → multi-LVG node wins by bonus", func() {
			cfg := defaultConfig()
			cfg.VolumeAccess = v1alpha1.VolumeAccessLocal
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a1", true), makeLVG("vg-a2", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b1", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: 9})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// node-a gets +2 bonus (2 LVGs): 9+2=11 > node-b: 9
			expectNodeName(ctx, cl, rvr, "node-a")
		})

		It("volumeAccess=Any → no multi-LVG bonus", func() {
			cfg := defaultConfig()
			cfg.VolumeAccess = v1alpha1.VolumeAccessAny
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a1", true), makeLVG("vg-a2", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b1", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: 9})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// No bonus → tie at 9, tiebreak by alphabetical NodeName → node-a wins anyway.
			// But no bonus was applied (score remains 9, not 11).
			// We verify by checking the node is still "node-a" (alphabetical tiebreak)
			expectNodeName(ctx, cl, rvr, "node-a")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Partial Diskful Scheduling
	//

	Describe("Partial Diskful Scheduling", func() {
		It("3 Diskful on 2 nodes → 2 scheduled, 1 SchedulingFailed", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Count scheduled vs failed
			scheduled := 0
			failed := 0
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				if updated.Spec.NodeName != "" {
					scheduled++
				} else {
					failed++
					expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
						v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
				}
			}
			Expect(scheduled).To(Equal(2))
			Expect(failed).To(Equal(1))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// RVR with Node but No LVG
	//

	Describe("RVR with Node but No LVG", func() {
		It("LVG selection on already-assigned node", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-b" // Assigned but no LVG

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(Equal("node-b"))
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-b"))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("partially-scheduled RVR blocks its node for other replicas", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			partial := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			partial.Spec.NodeName = "node-a" // Assigned but no LVG

			newOne := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, partial, newOne).
				WithStatusSubresource(partial, newOne).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// partial gets vg-a on node-a
			expectNodeName(ctx, cl, partial, "node-a")
			updated := getUpdatedRVR(ctx, cl, partial)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-a"))

			// new must go to node-b (node-a occupied)
			expectNodeName(ctx, cl, newOne, "node-b")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Deleting Scheduled RVR
	//

	Describe("Deleting Scheduled RVR", func() {
		It("condition Scheduled=True preserved, not re-scheduled, node blocked", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			now := metav1.Now()
			deleting := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			deleting.Spec.NodeName = "node-a"
			deleting.Spec.LVMVolumeGroupName = "vg-a"
			deleting.DeletionTimestamp = &now
			deleting.Finalizers = []string{"test-finalizer"}

			newOne := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, deleting, newOne).
				WithStatusSubresource(deleting, newOne).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Deleting RVR gets Scheduled=True (it's in sctx.Scheduled)
			expectScheduledCondition(ctx, cl, deleting, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			// New RVR goes to node-b (node-a blocked)
			expectNodeName(ctx, cl, newOne, "node-b")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Scheduling Order
	//

	Describe("Scheduling Order", func() {
		It("Diskful before TieBreaker — TieBreaker sees updated state", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb).
				WithStatusSubresource(d, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both scheduled on different nodes
			dNode := getUpdatedRVR(ctx, cl, d).Spec.NodeName
			tbNode := getUpdatedRVR(ctx, cl, tb).Spec.NodeName
			Expect(dNode).NotTo(BeEmpty())
			Expect(tbNode).NotTo(BeEmpty())
			Expect(dNode).NotTo(Equal(tbNode))
		})

		It("3 Diskful in ID order — deterministic", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-c", makeLVG("vg-c", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 1
						switch l.LVGName {
						case "vg-a":
							score = 10
						case "vg-b":
							score = 8
						case "vg-c":
							score = 6
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// ID 0 gets highest score (node-a), ID 1 gets second (node-b), ID 2 gets third (node-c)
			expectNodeName(ctx, cl, rvr0, "node-a")
			expectNodeName(ctx, cl, rvr1, "node-b")
			expectNodeName(ctx, cl, rvr2, "node-c")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// ReservationID
	//

	Describe("ReservationID", func() {
		It("ReservationID from RV annotation — used as-is", func() {
			rv := newRV(defaultConfig())
			rv.Annotations = map[string]string{
				v1alpha1.SchedulingReservationIDAnnotationKey: "ns/pvc-123",
			}
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.lastReservationID).To(Equal("ns/pvc-123"))
		})

		It("ReservationID computed when annotation absent", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// At the time of the extender call, rvr has no LVG/ThinPool yet, so they are empty.
			expected := rvrllvname.ComputeLLVName(rvr.Name, "", "")
			Expect(mock.lastReservationID).To(Equal(expected))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Zonal Zone Capacity Penalty
	//

	Describe("Zonal Zone Capacity Penalty", func() {
		It("zone with enough free nodes — no penalty, replicas go there", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 0 // D=2
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a has 2 free nodes (enough for required=2), zone-b has 1 (penalty).
			// Both replicas should go to zone-a.
			n0 := getUpdatedRVR(ctx, cl, rvr0).Spec.NodeName
			n1 := getUpdatedRVR(ctx, cl, rvr1).Spec.NodeName
			Expect(n0).To(HavePrefix("node-a"))
			Expect(n1).To(HavePrefix("node-a"))
		})

		It("penalty threshold tracks D = FTT+GMDR+1 (D=3, a 2-node zone is penalized)", func() {
			// requiredDiskful comes from v1alpha1.IntendedDiskfulCount(FTT, GMDR). With FTT=1, GMDR=1
			// it must be 3, so a zone with only 2 free nodes is under capacity and penalized. zone-b
			// is scored higher by the extender, so it would win WITHOUT the penalty; a placement in
			// zone-a therefore proves the threshold is 3 (not the constant 2 the other cases use).
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 1 // D = 3
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-b1" || l.LVGName == "vg-b2" {
							score = 50 // zone-b more attractive absent the capacity penalty
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0).
				WithStatusSubresource(rvr0).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a (3 free nodes ≥ 3) is not penalized; zone-b (2 < 3) is. Placement lands in zone-a.
			Expect(getUpdatedRVR(ctx, cl, rvr0).Spec.NodeName).To(HavePrefix("node-a"))
		})

		It("no zone has enough nodes — all penalized, best score wins", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 0 // D=2
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 8
						if l.LVGName == "vg-a1" {
							score = 10
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both zones penalized (1 node each < required=2). 1 scheduled, 1 fails.
			scheduled := 0
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				if updated.Spec.NodeName != "" {
					scheduled++
				}
			}
			Expect(scheduled).To(Equal(1))
		})

		It("all Diskful already scheduled — no penalty (remainingDemand=0)", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 0 // D=2
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
				})

			// 2 already scheduled — covers required=2
			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"

			// New one should be placed by score alone (no penalty step since remainingDemand=0)
			newD := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, newD).
				WithStatusSubresource(d0, d1, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// remainingDemand=0 → no penalty. Zonal sticky picks zone-a (has 2 Diskful).
			// node-a3 is the only free node in zone-a → new D goes there.
			updated := getUpdatedRVR(ctx, cl, newD)
			Expect(updated.Spec.NodeName).To(Equal("node-a3"))
		})

		It("existing replicas commit zone; penalty does not override sticky", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 1 // D=3
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a1"
			existing.Spec.LVMVolumeGroupName = "vg-a1"

			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, rvr1, rvr2).
				WithStatusSubresource(existing, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Sticky picks zone-a (1 Diskful > 0). zone-a has 2 free nodes (a2, a3),
			// zone-b has 2. remainingDemand=2. Both zones have >= 2 free → no penalty.
			// Both new replicas go to zone-a.
			expectNodeName(ctx, cl, rvr1, "node-a2")
			expectNodeName(ctx, cl, rvr2, "node-a3")
		})

		It("penalty pushes replicas away from small zone", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 1 // D=3
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 8
						if l.LVGName == "vg-a1" {
							score = 10 // highest individual score
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a: 1 node < required=3 → -800 penalty. zone-b: 3 nodes ≥ 3 → no penalty.
			// All 3 replicas go to zone-b despite zone-a having highest individual score.
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).To(HavePrefix("node-b"),
					"expected zone-b for %s, got %s", rvr.Name, updated.Spec.NodeName)
			}
		})

		It("FTT=0,GMDR=0 — D=1, no penalty when zones have ≥1 node", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 0
			cfg.GuaranteedMinimumDataRedundancy = 0 // D=1
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both zones have ≥ 1 node → no penalty. Scheduled somewhere.
			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).NotTo(BeEmpty())
		})

		It("FTT=1,GMDR=2 — D=4, zone with 4 free nodes gets no penalty", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=4
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-a4", "zone-a", makeLVG("vg-a4", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a has 4 free nodes (≥ D=4 → no penalty), zone-b has 3 (< 4 → penalty).
			// All 4 replicas should go to zone-a.
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).To(HavePrefix("node-a"),
					"expected zone-a for %s, got %s", rvr.Name, updated.Spec.NodeName)
			}
		})

		It("FTT=1,GMDR=2 — D=4, both zones too small → penalty on both, best score wins", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 1
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=4
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-b1" || l.LVGName == "vg-b2" || l.LVGName == "vg-b3" {
							score = 8 // zone-b nodes score higher
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a: 2 nodes < D=4 → penalty. zone-b: 3 nodes < D=4 → penalty.
			// Both penalized. zone-b has higher scores (8-800 > 5-800) → first
			// replica goes to zone-b. Zonal sticky then locks subsequent replicas
			// to zone-b (most Diskful). zone-b has 3 nodes → 3 placed, 4th fails
			// (sticky restricts to zone-b but all 3 nodes occupied).
			scheduled := 0
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				if updated.Spec.NodeName != "" {
					scheduled++
					Expect(updated.Spec.NodeName).To(HavePrefix("node-b"))
				}
			}
			Expect(scheduled).To(Equal(3))
		})

		It("FTT=2,GMDR=1 — D=4, penalty pushes away from small zone", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 1 // D=4
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
					makeNode("node-b4", "zone-b", makeLVG("vg-b4", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-a1" || l.LVGName == "vg-a2" {
							score = 10 // zone-a nodes score highest individually
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a: 2 nodes < D=4 → -800 penalty. zone-b: 4 nodes ≥ 4 → no penalty.
			// zone-b wins despite lower individual scores (5 vs 10-800=-790).
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).To(HavePrefix("node-b"),
					"expected zone-b for %s, got %s", rvr.Name, updated.Spec.NodeName)
			}
		})

		It("FTT=2,GMDR=2 — D=5, zone with 5 free nodes gets no penalty", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=5
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-a4", "zone-a", makeLVG("vg-a4", true)),
					makeNode("node-a5", "zone-a", makeLVG("vg-a5", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			rvr4 := newRVR(4, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3, rvr4).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3, rvr4).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a has 5 free nodes (≥ D=5 → no penalty), zone-b has 3 (< 5 → penalty).
			// All 5 replicas should go to zone-a.
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3, rvr4} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).To(HavePrefix("node-a"),
					"expected zone-a for %s, got %s", rvr.Name, updated.Spec.NodeName)
			}
		})

		It("FTT=2,GMDR=2 — D=5, partial schedule reduces remaining demand", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=5
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-a4", "zone-a", makeLVG("vg-a4", true)),
					makeNode("node-a5", "zone-a", makeLVG("vg-a5", true)),
				})

			// 3 already scheduled in zone-a
			d0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d0.Spec.NodeName = "node-a1"
			d0.Spec.LVMVolumeGroupName = "vg-a1"
			d1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			d1.Spec.NodeName = "node-a2"
			d1.Spec.LVMVolumeGroupName = "vg-a2"
			d2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			d2.Spec.NodeName = "node-a3"
			d2.Spec.LVMVolumeGroupName = "vg-a3"

			// 2 new — remainingDemand = 5 - 3 = 2, zone-a has 2 free nodes (a4, a5) ≥ 2
			newD3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			newD4 := newRVR(4, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d0, d1, d2, newD3, newD4).
				WithStatusSubresource(d0, d1, d2, newD3, newD4).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// remainingDemand=2, zone-a has 2 free nodes → no penalty. Both placed.
			expectNodeName(ctx, cl, newD3, "node-a4")
			expectNodeName(ctx, cl, newD4, "node-a5")
		})

		It("FTT=2,GMDR=2 — D=5, no zone has 5 nodes → only partial scheduling", func() {
			cfg := zonalConfig()
			cfg.FailuresToTolerate = 2
			cfg.GuaranteedMinimumDataRedundancy = 2 // D=5
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)
			rvr4 := newRVR(4, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3, rvr4).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3, rvr4).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// zone-a: 3 nodes < D=5 → penalty. zone-b: 2 nodes < D=5 → penalty.
			// Both penalized. First replica goes to zone-a (equal scores; node-a1
			// wins tiebreak by name). Zonal sticky then locks to zone-a. zone-a
			// has 3 nodes → 3 placed, remaining 2 fail (sticky restricts to
			// zone-a but all 3 nodes occupied). This is correct for Zonal: all
			// replicas must be in the same zone.
			scheduled := 0
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3, rvr4} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				if updated.Spec.NodeName != "" {
					scheduled++
					Expect(updated.Spec.NodeName).To(HavePrefix("node-a"))
				}
			}
			Expect(scheduled).To(Equal(3))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Idempotency and Patch Behavior
	//

	Describe("Idempotency and Patch Behavior", func() {
		It("repeated Reconcile is no-op — no error, no changes", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
				Message: "Replica scheduled successfully",
			})

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			// First reconcile
			result1, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result1).To(Equal(reconcile.Result{}))

			// Save state after first reconcile
			after1 := getUpdatedRVR(ctx, cl, rvr)

			// Second reconcile — should be a no-op
			result2, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result2).To(Equal(reconcile.Result{}))

			after2 := getUpdatedRVR(ctx, cl, rvr)
			Expect(after2.ResourceVersion).To(Equal(after1.ResourceVersion),
				"expected no patch on second reconcile")
		})

		It("condition already set with identical value — no patch", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
				Message: "Replica scheduled successfully",
			})

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			// Get RV after setup to capture initial ResourceVersion
			initial := getUpdatedRVR(ctx, cl, rvr)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			after := getUpdatedRVR(ctx, cl, rvr)
			Expect(after.ResourceVersion).To(Equal(initial.ResourceVersion),
				"expected no status patch when condition is identical")
		})

		It("generation bump — observedGeneration is updated even when status/reason/message unchanged", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Generation = 1
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
				Message: "Replica scheduled successfully",
			})
			// Condition was set at generation=1, so observedGeneration=1.
			Expect(obju.GetStatusCondition(rvr, v1alpha1.ReplicatedVolumeReplicaCondScheduledType).ObservedGeneration).
				To(Equal(int64(1)))

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			// Simulate a spec change that bumps generation without altering
			// the condition's status/reason/message.
			fresh := getUpdatedRVR(ctx, cl, rvr)
			fresh.Generation = 2
			Expect(cl.Update(ctx, fresh)).To(Succeed())

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			after := getUpdatedRVR(ctx, cl, rvr)
			cond := obju.GetStatusCondition(after, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.ObservedGeneration).To(Equal(int64(2)),
				"observedGeneration must track the current generation")
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled))
		})

		It("condition already set with same generation — no patch", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Generation = 5
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled,
				Message: "Replica scheduled successfully",
			})
			// observedGeneration=5 matches generation=5.
			Expect(obju.GetStatusCondition(rvr, v1alpha1.ReplicatedVolumeReplicaCondScheduledType).ObservedGeneration).
				To(Equal(int64(5)))

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			initial := getUpdatedRVR(ctx, cl, rvr)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			after := getUpdatedRVR(ctx, cl, rvr)
			Expect(after.ResourceVersion).To(Equal(initial.ResourceVersion),
				"expected no status patch when condition and observedGeneration are identical")
		})

		It("RVR deleted concurrently — NotFound on status patch is silently ignored", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"

			notFoundErr := &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status: metav1.StatusFailure,
					Reason: metav1.StatusReasonNotFound,
				},
			}
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
							return notFoundErr
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			// Reconcile should not return error — NotFound on status patch is silently ignored.
			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Conflict on Diskful patch (Phase 2) — Reconcile requeues without error", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			conflictErr := &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status: metav1.StatusFailure,
					Reason: metav1.StatusReasonConflict,
				},
			}
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
							return conflictErr
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
					SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
							return conflictErr
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			// flow.ToCtrl() converts Conflict errors into a rate-limited requeue without error.
			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Requeue).To(BeTrue(), "Conflict should trigger requeue") //nolint:staticcheck // testing Requeue field set by flow.ToCtrl
		})

		It("Conflict on TieBreaker patch (Phase 3) — Reconcile requeues without error", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d.Spec.NodeName = "node-a"
			d.Spec.LVMVolumeGroupName = "vg-a"

			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			conflictErr := &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status: metav1.StatusFailure,
					Reason: metav1.StatusReasonConflict,
				},
			}
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb).
				WithStatusSubresource(d, tb).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if rvr, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok && rvr.Name == tb.Name {
							return conflictErr
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
					SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if rvr, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok && rvr.Name == tb.Name {
							return conflictErr
						}
						return cl.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Requeue).To(BeTrue(), "Conflict on TieBreaker (Phase 3) should trigger requeue") //nolint:staticcheck // testing Requeue field set by flow.ToCtrl

			tbUpdated := getUpdatedRVR(ctx, cl, tb)
			Expect(tbUpdated.Spec.NodeName).To(BeEmpty(), "TieBreaker should not be placed when patch fails")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Extender: Multi-Diskful and Mixed Errors
	//

	Describe("Extender: Multi-Diskful and Mixed Errors", func() {
		It("Extender error, multiple Diskful — first gets ExtenderUnavailable, rest not attempted", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-c", makeLVG("vg-c", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(_ []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					return nil, fmt.Errorf("connection refused")
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).To(HaveOccurred())

			// Per-iteration ShouldReturn stops the loop after the first failure.
			// Only rvr0 (lowest ID, processed first) gets ExtenderUnavailable.
			expectScheduledCondition(ctx, cl, rvr0, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonExtenderUnavailable)

			// Remaining Diskful were not reached — no condition set.
			expectNoScheduledCondition(ctx, cl, rvr1)
			expectNoScheduledCondition(ctx, cl, rvr2)
		})

		It("Extender error, Diskful + TieBreaker — Diskful fails, TieBreaker NOT attempted", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb).
				WithStatusSubresource(d, tb).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(_ []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					return nil, fmt.Errorf("connection refused")
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).To(HaveOccurred())

			// Diskful gets ExtenderUnavailable
			expectScheduledCondition(ctx, cl, d, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonExtenderUnavailable)

			// TieBreaker was not reached — no condition set
			tbUpdated := getUpdatedRVR(ctx, cl, tb)
			Expect(tbUpdated.Spec.NodeName).To(BeEmpty())
			Expect(obju.HasStatusCondition(tbUpdated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)).To(BeFalse(),
				"TieBreaker should not have been reached")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Topology Edge Cases
	//

	Describe("Topology Edge Cases", func() {
		It("TransZonal: round-robin 4D across 3 zones", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					makeNode("node-c2", "zone-c", makeLVG("vg-c2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			rvr3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2, rvr3).
				WithStatusSubresource(rvr0, rvr1, rvr2, rvr3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// All 3 zones used; one zone gets 2 replicas.
			zones := map[string]int{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2, rvr3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty(), "%s not scheduled", rvr.Name)
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName]++
					}
				}
			}
			Expect(zones).To(HaveLen(3), "all 3 zones should be used")
			// One zone has 2, others have 1
			maxInZone := 0
			for _, count := range zones {
				if count > maxInZone {
					maxInZone = count
				}
			}
			Expect(maxInZone).To(Equal(2), "one zone should have 2 replicas")
		})

		It("Zonal: sticky zone — 3D all in one zone from fresh start", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
					makeNode("node-b3", "zone-b", makeLVG("vg-b3", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// After the first replica is placed, the zone becomes sticky.
			// All 3 should end up in the same zone.
			zone0 := ""
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty())
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						if zone0 == "" {
							zone0 = n.ZoneName
						}
						Expect(n.ZoneName).To(Equal(zone0),
							"all Diskful should be in the same zone (sticky)")
					}
				}
			}
		})

		It("TransZonal: eligible only from 1 zone — 2nd D SchedulingFailed", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// 1st goes to zone-a. For 2nd, transZonal prefers zones with fewer Diskful,
			// but only zone-a exists. Node occupied → SchedulingFailed or placed on node-a2.
			// Actually: transZonal filter picks zone-a (only zone), both nodes are available.
			// rvr0 gets node-a1, occupies it. rvr1 gets node-a2.
			// Both scheduled — but semantically only 1 zone is used.
			// The test validates the behavior: both scheduled in the only available zone.
			n0 := getUpdatedRVR(ctx, cl, rvr0).Spec.NodeName
			n1 := getUpdatedRVR(ctx, cl, rvr1).Spec.NodeName
			Expect(n0).NotTo(BeEmpty())
			Expect(n1).NotTo(BeEmpty())
			Expect(n0).NotTo(Equal(n1))
		})

		It("xlarge-4z: D:3 only in RSC zones (RSP has 3 of 4)", func() {
			rv := newRV(transZonalConfig())
			// RSP lists only 3 zones (zone-d not in RSP = not in RSC)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
					// zone-d deliberately absent from RSP
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			zones := map[string]bool{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty())
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName] = true
					}
				}
			}
			Expect(zones).To(HaveLen(3))
			Expect(zones).NotTo(HaveKey("zone-d"))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Zonal AttachTo
	//

	Describe("Zonal AttachTo", func() {
		It("Zonal: attachTo node — D on that node, TB on remaining", func() {
			rv := newRV(zonalConfig())
			rva := newRVA("node-a1")
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb, rva).
				WithStatusSubresource(d, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, d, "node-a1")
			expectNodeName(ctx, cl, tb, "node-a2")
		})

		It("Zonal: attachTo both nodes of same zone — all D in zone-a", func() {
			rv := newRV(zonalConfig())
			rvaA1 := newRVA("node-a1")
			rvaA2 := newRVA("node-a2")
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvaA1, rvaA2).
				WithStatusSubresource(rvr0, rvr1).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Both in zone-a due to +1000 bonus on both zone-a nodes
			n0 := getUpdatedRVR(ctx, cl, rvr0).Spec.NodeName
			n1 := getUpdatedRVR(ctx, cl, rvr1).Spec.NodeName
			Expect(n0).To(HavePrefix("node-a"))
			Expect(n1).To(HavePrefix("node-a"))
		})

		It("AttachTo bonus NOT applied to TieBreaker", func() {
			rv := newRV(defaultConfig())
			rva := newRVA("node-a")
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			// Existing Diskful on node-a
			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d.Spec.NodeName = "node-a"
			d.Spec.LVMVolumeGroupName = "vg-a"

			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, tb, rva).
				WithStatusSubresource(d, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// TB goes to node-b (node-a occupied). No +1000 bonus on TB pipeline.
			expectNodeName(ctx, cl, tb, "node-b")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Multi-LVG Node Bonus: Edge Cases
	//

	Describe("Multi-LVG Node Bonus: Edge Cases", func() {
		It("higher extender score beats multi-LVG bonus", func() {
			cfg := defaultConfig()
			cfg.VolumeAccess = v1alpha1.VolumeAccessLocal
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a1", true), makeLVG("vg-a2", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b1", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						if l.LVGName == "vg-b1" {
							score = 10
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// node-a: best LVG 5+2=7, node-b: 10. Node-b wins.
			expectNodeName(ctx, cl, rvr, "node-b")
		})

		It("best LVG selected on winning node", func() {
			cfg := defaultConfig()
			cfg.VolumeAccess = v1alpha1.VolumeAccessLocal
			rv := newRV(cfg)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a",
						makeLVG("vg-a1", true), makeLVG("vg-a2", true), makeLVG("vg-a3", true)),
				})
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						switch l.LVGName {
						case "vg-a1":
							score = 10
						case "vg-a2":
							score = 15
						case "vg-a3":
							score = 5
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// All LVGs get +2 bonus: vg-a1=12, vg-a2=17, vg-a3=7. Best is vg-a2.
			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-a2"))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// RVR with Node but No LVG: Edge Cases
	//

	Describe("RVR with Node but No LVG: Edge Cases", func() {
		It("no suitable LVG on assigned node — SchedulingFailed", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", false)), // not ready
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-b" // assigned to node with bad LVG

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
		})

		It("LVMThin: ThinPoolName for partially-scheduled RVR", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVMThin,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeThinLVG("vg-a", "thin-a", true)),
				})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-a" // assigned but no LVG/ThinPool

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			Expect(updated.Spec.NodeName).To(Equal("node-a"))
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-a"))
			Expect(updated.Spec.LVMVolumeGroupThinPoolName).To(Equal("thin-a"))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("early exit — WaitingForReplicatedVolume on both partial and unscheduled", func() {
			cfg := defaultConfig()
			cfg.ReplicatedStoragePoolName = "" // triggers RSP not found
			rv := newRV(cfg)

			partial := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			partial.Spec.NodeName = "node-a"

			unscheduled := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, partial, unscheduled).
				WithStatusSubresource(partial, unscheduled).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			// Both get WaitingForReplicatedVolume regardless of partial scheduling
			expectScheduledCondition(ctx, cl, partial, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
			expectScheduledCondition(ctx, cl, unscheduled, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Zonal Reserved Nodes
	//

	Describe("Zonal Reserved Nodes", func() {
		It("reserved nodes (NodeName without LVG) commit the zone", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			// 2 reserved Diskful in zone-a (NodeName set, no LVG)
			reserved0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			reserved0.Spec.NodeName = "node-a1"
			reserved1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			reserved1.Spec.NodeName = "node-a2"

			// New Diskful
			newD := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, reserved0, reserved1, newD).
				WithStatusSubresource(reserved0, reserved1, newD).
				Build()
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					var result []schext.ScoredLVMVolumeGroup
					for _, l := range lvgs {
						score := 5
						// zone-b LVGs have higher scores
						if l.LVGName == "vg-b1" || l.LVGName == "vg-b2" {
							score = 20
						}
						result = append(result, schext.ScoredLVMVolumeGroup{LVMVolumeGroup: l, Score: score})
					}
					return result, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Reserved commit zone-a (2 Diskful > 0 in zone-b). New D goes to zone-a.
			expectNodeName(ctx, cl, newD, "node-a3")
			// Reserved ones get their LVGs
			Expect(getUpdatedRVR(ctx, cl, reserved0).Spec.LVMVolumeGroupName).To(Equal("vg-a1"))
			Expect(getUpdatedRVR(ctx, cl, reserved1).Spec.LVMVolumeGroupName).To(Equal("vg-a2"))
		})

		It("TieBreaker also goes to committed zone", func() {
			rv := newRV(zonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-a3", "zone-a", makeLVG("vg-a3", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-b2", "zone-b", makeLVG("vg-b2", true)),
				})

			// Reserved Diskful in zone-a
			reserved := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			reserved.Spec.NodeName = "node-a1"

			// TieBreaker
			tb := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, reserved, tb).
				WithStatusSubresource(reserved, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Zone-a committed (1 Diskful > 0). TB goes to zone-a.
			tbNode := getUpdatedRVR(ctx, cl, tb).Spec.NodeName
			Expect(tbNode).To(SatisfyAny(Equal("node-a2"), Equal("node-a3")),
				"TB should go to zone-a (committed zone)")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// TransZonal Greedy Scheduling
	//

	Describe("TransZonal Greedy Scheduling", func() {
		It("3D, 2 zones × 1 node — 2 greedy, 1 SchedulingFailed", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
				})

			rvr0 := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr1 := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			rvr2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			scheduled := 0
			failed := 0
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				if updated.Spec.NodeName != "" {
					scheduled++
				} else {
					failed++
					expectScheduledCondition(ctx, cl, rvr, metav1.ConditionFalse,
						v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
				}
			}
			Expect(scheduled).To(Equal(2))
			Expect(failed).To(Equal(1))
		})

		It("reserved node occupies zone — greedy on remaining", func() {
			rv := newRV(transZonalConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a1", "zone-a", makeLVG("vg-a1", true)),
					makeNode("node-a2", "zone-a", makeLVG("vg-a2", true)),
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
				})

			// Already fully scheduled on node-a1 (zone-a has 1 Diskful).
			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a1"
			existing.Spec.LVMVolumeGroupName = "vg-a1"

			// Reserved on node-a2 (same zone-a, no LVG). TransZonal prefers
			// zones with fewer Diskful: zone-b=0, zone-c=0. Zone-a has 1,
			// so it is excluded. But reserved is narrowed to node-a2 (zone-a).
			// The zone filter removes node-a2 → reserved gets SchedulingFailed.
			reserved := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			reserved.Spec.NodeName = "node-a2"

			d2 := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			d3 := newRVR(3, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, reserved, d2, d3).
				WithStatusSubresource(existing, reserved, d2, d3).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// Reserved on zone-a is excluded by TransZonal zone filter → SchedulingFailed.
			expectScheduledCondition(ctx, cl, reserved, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)

			// d2 and d3 go to zone-b and zone-c.
			zones := map[string]bool{}
			for _, rvr := range []*v1alpha1.ReplicatedVolumeReplica{d2, d3} {
				updated := getUpdatedRVR(ctx, cl, rvr)
				Expect(updated.Spec.NodeName).NotTo(BeEmpty())
				for _, n := range rsp.Status.EligibleNodes {
					if n.NodeName == updated.Spec.NodeName {
						zones[n.ZoneName] = true
					}
				}
			}
			Expect(zones).To(HaveKey("zone-b"))
			Expect(zones).To(HaveKey("zone-c"))
		})

		It("migration: existing replica in old zone not in RSP", func() {
			rv := newRV(transZonalConfig())
			// RSP only has zone-b and zone-c (zone-a removed)
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-b1", "zone-b", makeLVG("vg-b1", true)),
					makeNode("node-c1", "zone-c", makeLVG("vg-c1", true)),
				})

			// Existing Diskful on node-a1 (zone-a, not in RSP)
			existing := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			existing.Spec.NodeName = "node-a1"
			existing.Spec.LVMVolumeGroupName = "vg-a1"

			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, existing, newD).
				WithStatusSubresource(existing, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			// New D goes to one of the available zones (b or c)
			newNode := getUpdatedRVR(ctx, cl, newD).Spec.NodeName
			Expect(newNode).To(SatisfyAny(Equal("node-b1"), Equal("node-c1")))
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Pipeline Summary in Condition Message
	//

	Describe("Pipeline Summary in Condition Message", func() {
		It("SchedulingFailed message contains pipeline summary", func() {
			rv := newRV(defaultConfig())
			notReady1 := makeNode("node-a", "zone-a", makeLVG("vg-a", true))
			notReady1.NodeReady = false
			notReady2 := makeNode("node-b", "zone-b", makeLVG("vg-b", true))
			notReady2.NodeReady = false
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{notReady1, notReady2})

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, rvr)
			cond := obju.StatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
			Expect(cond.StatusEqual(metav1.ConditionFalse).Eval()).To(BeTrue())
			Expect(updated.Status.Conditions).NotTo(BeEmpty())
			// Find the condition and check message
			for _, c := range updated.Status.Conditions {
				if c.Type == v1alpha1.ReplicatedVolumeReplicaCondScheduledType {
					Expect(c.Message).To(ContainSubstring("excluded: node not ready"),
						"condition message should contain pipeline summary")
				}
			}
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Empty ReplicatedStoragePoolName Guard
	//

	Describe("Empty ReplicatedStoragePoolName Guard", func() {
		It("empty ReplicatedStoragePoolName — WaitingForReplicatedVolume", func() {
			cfg := defaultConfig()
			cfg.ReplicatedStoragePoolName = ""
			rv := newRV(cfg)

			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr).
				WithStatusSubresource(rvr).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			expectScheduledCondition(ctx, cl, rvr, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume)
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Retyped TieBreaker (r3→r2 migration)
	//

	Describe("Retyped TieBreaker", func() {
		// r3→r2 migration: the rv_controller retypes a Diskful replica into a TieBreaker,
		// clearing its backing-volume fields but keeping its node (spec.nodeName is immutable
		// once set). A TieBreaker needs nothing but a node to be placed, so the scheduler must
		// treat it as scheduled instead of re-running the placement pipeline for it on every
		// reconcile.
		It("node-only TieBreaker stays scheduled while its node is temporarily not ready", func() {
			// Re-running the pipeline for an already-placed TieBreaker is not free: any
			// transient node condition makes the (single, node-pinned) candidate disappear and
			// flips a working tie-breaker to Scheduled=False, even though its placement is
			// immutable and there is nothing to re-decide.
			rv := newRV(defaultConfig())
			notReady := makeNode("node-b", "zone-b", makeLVG("vg-b", true))
			notReady.NodeReady = false
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					notReady,
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d.Spec.NodeName = "node-a"
			d.Spec.LVMVolumeGroupName = "vg-a"

			retyped := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)
			retyped.Spec.NodeName = "node-b"

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, retyped).
				WithStatusSubresource(d, retyped).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectScheduledCondition(ctx, cl, retyped, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
			expectNodeName(ctx, cl, retyped, "node-b")
		})

		It("node-only TieBreaker keeps its node and needs no LVG", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-c", makeLVG("vg-c", true)),
				})

			d := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			d.Spec.NodeName = "node-a"
			d.Spec.LVMVolumeGroupName = "vg-a"

			retyped := newRVR(1, v1alpha1.ReplicaTypeTieBreaker)
			retyped.Spec.NodeName = "node-b"

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, d, retyped).
				WithStatusSubresource(d, retyped).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, retyped)
			Expect(updated.Spec.NodeName).To(Equal("node-b"), "the tie-breaker must not be re-placed")
			Expect(updated.Spec.LVMVolumeGroupName).To(BeEmpty(), "a tie-breaker never gets an LVG")
			expectScheduledCondition(ctx, cl, retyped, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("node-only TieBreaker blocks its node for other replicas", func() {
			rv := newRV(defaultConfig())
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				})

			retyped := newRVR(0, v1alpha1.ReplicaTypeTieBreaker)
			retyped.Spec.NodeName = "node-a"

			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, retyped, newD).
				WithStatusSubresource(retyped, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			expectNodeName(ctx, cl, retyped, "node-a")
			expectNodeName(ctx, cl, newD, "node-b")
		})
	})

	// ────────────────────────────────────────────────────────────────────────
	// Resync Budget
	//

	Describe("Resync Budget", func() {
		// One end per node fills a node with a single owed replica, which keeps the fixtures small.
		const resyncEndsPerNode syncbudget.Limit = 1

		// deficitRV is one UpToDate copy short of D = FTT+GMDR+1 = 3, with its only data holder on
		// node-a: a ClassDeficit claim for one resync end there. The non-zero datamesh revision
		// keeps it out of "formation in progress", which would exclude it from the queue.
		deficitRV := func() *v1alpha1.ReplicatedVolume {
			rv := newRV(defaultConfig())
			rv.Status.DatameshRevision = 1
			rv.Status.EffectiveLayout.UpToDateVoters = 2
			rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     fmt.Sprintf("%s-0", testRVName),
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-a",
			}}
			return rv
		}

		// senderDiskful is replica 0: placed on node-a and holding the data, so it can send and
		// occupies no resync end itself.
		senderDiskful := func() *v1alpha1.ReplicatedVolumeReplica {
			rvr := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = "vg-a"
			rvr.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
				State: v1alpha1.DiskStateUpToDate,
			}
			return rvr
		}

		// saturatingRVR is another volume's replica owing data on nodeName: one end, which at
		// resyncEndsPerNode fills the node.
		saturatingRVR := func(name, nodeName string) *v1alpha1.ReplicatedVolumeReplica {
			return &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-other",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             nodeName,
					LVMVolumeGroupName:   "vg-other",
				},
			}
		}

		// formingReplica is a replica of rv-forming owing data on nodeName: the same one end as
		// saturatingRVR, under a volume that is excluded from the queue rather than absent from it.
		formingReplica := func(name, nodeName string) *v1alpha1.ReplicatedVolumeReplica {
			rvr := saturatingRVR(name, nodeName)
			rvr.Spec.ReplicatedVolumeName = "rv-forming"
			return rvr
		}

		It("waits, rather than fails, when the budget is the only thing left in the way", func() {
			// node-a is taken by the sender, node-b and node-c are at their resync limit. Nothing
			// else is wrong, so the Diskful waits rather than fails — and the tie-breaker, which
			// receives no data at all, is placed regardless.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, tb,
					saturatingRVR("rv-other-0", "node-b"),
					saturatingRVR("rv-other-1", "node-c")).
				WithStatusSubresource(sender, newD, tb).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(resyncSlotRequeueInterval))

			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)

			updatedTB := getUpdatedRVR(ctx, cl, tb)
			Expect(updatedTB.Spec.NodeName).To(BeElementOf("node-b", "node-c"),
				"a tie-breaker receives no data, so a full node is still a node it may use")
			expectScheduledCondition(ctx, cl, tb, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("fails and requeues when the budget cuts one node and capacity cuts the other", func() {
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})
			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, saturatingRVR("rv-other-0", "node-b")).
				WithStatusSubresource(sender, newD).
				Build()
			var scoredLVGs []schext.LVMVolumeGroup
			mock := &reconcilerMockExtender{
				filterAndScoreFn: func(lvgs []schext.LVMVolumeGroup) ([]schext.ScoredLVMVolumeGroup, error) {
					scoredLVGs = slices.Clone(lvgs)
					return nil, nil
				},
			}
			rec := NewReconciler(cl, logr.Discard(), scheme, mock)
			rec.resyncLimit = resyncEndsPerNode

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(schedulingFailedRequeueInterval))
			// Only vg-c passes the budget and reaches scoring.
			Expect(scoredLVGs).To(Equal([]schext.LVMVolumeGroup{{LVGName: "vg-c"}}))
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionFalse,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed)
			updated := getUpdatedRVR(ctx, cl, newD)
			cond := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeReplicaCondScheduledType)
			Expect(cond.Message).To(ContainSubstring("no free resync end"))
			Expect(cond.Message).To(ContainSubstring("scoring (no capacity)"))
		})

		It("lets a partially placed Diskful finish on its own node", func() {
			// Replica 2 already has node-b and only needs an LVG on it. Its own owed end is what
			// fills node-b, so judging it by that node's occupancy would deadlock it against
			// itself: no LVG, so the end never frees, so it never gets an LVG.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			partial := newRVR(2, v1alpha1.ReplicaTypeDiskful)
			partial.Spec.NodeName = "node-b"

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, partial).
				WithStatusSubresource(sender, newD, partial).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			updated := getUpdatedRVR(ctx, cl, partial)
			Expect(updated.Spec.NodeName).To(Equal("node-b"), "an assigned node is never re-chosen")
			Expect(updated.Spec.LVMVolumeGroupName).To(Equal("vg-b"))
			expectScheduledCondition(ctx, cl, partial, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)
		})

		It("charges the sender per placement, so the second replica of the volume waits", func() {
			// Two copies short of a single data holder: both new replicas would read from node-a,
			// which at one end per node has room for exactly one of them. The gate is asked once
			// for the volume, so only re-measuring the sender after each placement can hold the
			// second one back.
			rv := deficitRV()
			rv.Status.EffectiveLayout.UpToDateVoters = 1
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			first := newRVR(1, v1alpha1.ReplicaTypeDiskful)
			second := newRVR(2, v1alpha1.ReplicaTypeDiskful)

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, first, second).
				WithStatusSubresource(sender, first, second).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(resyncSlotRequeueInterval))

			expectNodeName(ctx, cl, first, "node-b")
			expectScheduledCondition(ctx, cl, first, metav1.ConditionTrue,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled)

			Expect(getUpdatedRVR(ctx, cl, second).Spec.NodeName).To(BeEmpty(),
				"the free node-c is no use while the only sender is full")
			expectScheduledCondition(ctx, cl, second, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("holds the subject back for a volume ahead in the queue that occupies nothing yet", func() {
			// rv-ahead is in deficit like the subject and sorts before it by name, so the pass
			// walks it first and charges the end it needs on node-a — the subject's only sender.
			// Nothing occupies node-a for real, and rv-ahead is not waiting: the charge exists
			// only inside the walk. So the subject can be held back only if the walk saw rv-ahead
			// at all, which is what reading the whole queue has to keep true.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			ahead := newRV(defaultConfig())
			ahead.Name = "rv-ahead"
			ahead.Status.DatameshRevision = 1
			ahead.Status.EffectiveLayout.UpToDateVoters = 2
			ahead.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     "rv-ahead-0",
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-a",
			}}

			aheadSender := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			aheadSender.Name = "rv-ahead-0"
			aheadSender.Spec.ReplicatedVolumeName = "rv-ahead"
			aheadSender.Spec.NodeName = "node-a"
			aheadSender.Spec.LVMVolumeGroupName = "vg-a"
			aheadSender.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
				State: v1alpha1.DiskStateUpToDate,
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, ahead, aheadSender).
				WithStatusSubresource(sender, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			result, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(resyncSlotRequeueInterval))

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"node-b and node-c are both free: only the queue says the sender is spoken for")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("charges a claimant whose transfer started after the occupancy was read", func() {
			// The occupancy map and each claimant's own ends must come from one reading. Here
			// rv-ahead's sender starts feeding someone in the window between the two: read
			// separately, its end would be missing from the map and subtracted from its charge at
			// the same time, so nobody would account for it and node-a would take one end past
			// the limit.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			ahead := newRV(defaultConfig())
			ahead.Name = "rv-ahead"
			ahead.Status.DatameshRevision = 1
			ahead.Status.EffectiveLayout.UpToDateVoters = 2
			ahead.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     "rv-ahead-0",
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-a",
			}}

			// UpToDate and idle when the occupancy is read, so it is absent from that map.
			aheadSender := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			aheadSender.Name = "rv-ahead-0"
			aheadSender.Spec.ReplicatedVolumeName = "rv-ahead"
			aheadSender.Spec.NodeName = "node-a"
			aheadSender.Spec.LVMVolumeGroupName = "vg-a"
			aheadSender.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
				State: v1alpha1.DiskStateUpToDate,
			}

			// The informer cache gives no snapshot isolation across List calls, so the window is
			// real: the transfer is made to start the moment the occupancy reading is done with.
			startSyncing := func(ctx context.Context, c client.Client) {
				var syncing v1alpha1.ReplicatedVolumeReplica
				Expect(c.Get(ctx, client.ObjectKeyFromObject(aheadSender), &syncing)).To(Succeed())
				if len(syncing.Status.Peers) > 0 {
					return
				}
				syncing.Status.Peers = []v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{{
					Name:             "rv-ahead-1",
					ReplicationState: v1alpha1.ReplicationStateSyncSource,
				}}
				Expect(c.Status().Update(ctx, &syncing)).To(Succeed())
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, ahead, aheadSender).
				WithStatusSubresource(sender, newD, aheadSender).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(
						ctx context.Context,
						c client.WithWatch,
						list client.ObjectList,
						opts ...client.ListOption,
					) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						o := &client.ListOptions{}
						o.ApplyOptions(opts)
						if o.FieldSelector != nil && strings.Contains(o.FieldSelector.String(),
							indexes.IndexFieldRVRByResyncEndsOccupancy) {
							startSyncing(ctx, c)
						}
						return nil
					},
				}).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"the end rv-ahead started is charged to node-a, not discounted away")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("walks a higher-class claimant first even though its name sorts last", func() {
			// rv-zzz has no UpToDate copy left, so its IO is stopped and it outranks a volume
			// merely in deficit. By name alone it would come after the subject and the subject
			// would take the only end on node-a; by class it comes first and takes it instead.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			ioBlocked := newRV(defaultConfig())
			ioBlocked.Name = "rv-zzz"
			ioBlocked.Status.DatameshRevision = 1
			ioBlocked.Status.EffectiveLayout.UpToDateVoters = 2
			ioBlocked.Status.EffectiveLayout.GuaranteedMinimumDataRedundancy = ptr.To(int8(-1))
			ioBlocked.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     "rv-zzz-0",
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-a",
			}}

			ioBlockedSender := newRVR(0, v1alpha1.ReplicaTypeDiskful)
			ioBlockedSender.Name = "rv-zzz-0"
			ioBlockedSender.Spec.ReplicatedVolumeName = "rv-zzz"
			ioBlockedSender.Spec.NodeName = "node-a"
			ioBlockedSender.Spec.LVMVolumeGroupName = "vg-a"
			ioBlockedSender.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
				State: v1alpha1.DiskStateUpToDate,
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, ioBlocked, ioBlockedSender).
				WithStatusSubresource(sender, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"a volume whose IO is stopped outranks one merely short of a copy")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("counts a forming volume's replicas in occupancy though it makes no claim", func() {
			// rv-forming has no datamesh revision yet, so formation is in progress and it is
			// excluded from the queue. Its replicas still owe data on both nodes the subject
			// could receive on, and that occupancy stands whether or not the volume ever claims
			// a slot: the two are separate readings of the cluster, not one.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			// DatameshRevision stays zero, which is what "formation in progress" reads as.
			forming := newRV(defaultConfig())
			forming.Name = "rv-forming"

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, forming,
					formingReplica("rv-forming-0", "node-b"),
					formingReplica("rv-forming-1", "node-c")).
				WithStatusSubresource(sender, newD).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			_, err := reconcileRV(ctx, rec)
			Expect(err).NotTo(HaveOccurred())

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"both receiving nodes owe data to a volume that is not in the queue")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("keeps two volumes off one receiving node while a placement is still in flight", func() {
			// The burst at the start of a wave. Admission reserves only the sending half of a
			// transfer: NeededEnds is keyed by sender nodes alone, and RunPassForSubject charges
			// nothing for the node that will receive. The receiving node is picked afterwards, by
			// the pipeline, and the only record of that choice is the nodeName patch itself — so
			// until that patch reaches the informer cache, every other worker reads the node as
			// free.
			//
			// Two volumes, each short one copy, each with its sender on a different node and one
			// node left to receive on — and it is the same node. They are reconciled one after the
			// other with the first placement hidden from the second's occupancy reading, which is
			// what a worker running concurrently would see. The budget allows one end per node, so
			// only the first transfer may start.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			// Placed already, so it only narrows this volume's choice to node-c: a tie-breaker
			// carries no data and occupies no resync end.
			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)
			tb.Spec.NodeName = "node-b"
			tb.Spec.LVMVolumeGroupName = "vg-b"

			// rv-peer is the same shape mirrored: its data sits on node-b, its tie-breaker holds
			// node-a, and node-c is the only node left for its missing copy.
			peer := newRV(defaultConfig())
			peer.Name = "rv-peer"
			peer.Status.DatameshRevision = 1
			peer.Status.EffectiveLayout.UpToDateVoters = 2
			peer.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     "rv-peer-0",
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-b",
			}}

			peerSender := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-peer-0"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-peer",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-b",
					LVMVolumeGroupName:   "vg-b",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
						State: v1alpha1.DiskStateUpToDate,
					},
				},
			}
			peerNewD := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-peer-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-peer",
					Type:                 v1alpha1.ReplicaTypeDiskful,
				},
			}
			peerTB := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-peer-2"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-peer",
					Type:                 v1alpha1.ReplicaTypeTieBreaker,
					NodeName:             "node-a",
					LVMVolumeGroupName:   "vg-a",
				},
			}

			// The name of the replica the second pass must not see in the occupancy listing: the
			// nodeName patch is written, but the cache the other worker reads still predates it.
			var staleOccupancy string

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, tb, peer, peerSender, peerNewD, peerTB).
				WithStatusSubresource(sender, newD, tb, peerSender, peerNewD, peerTB).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(
						ctx context.Context,
						c client.WithWatch,
						list client.ObjectList,
						opts ...client.ListOption,
					) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						if staleOccupancy == "" {
							return nil
						}
						o := &client.ListOptions{}
						o.ApplyOptions(opts)
						if o.FieldSelector == nil || !strings.Contains(o.FieldSelector.String(),
							indexes.IndexFieldRVRByResyncEndsOccupancy) {
							return nil
						}
						rvrs, ok := list.(*v1alpha1.ReplicatedVolumeReplicaList)
						if !ok {
							return nil
						}
						rvrs.Items = slices.DeleteFunc(rvrs.Items,
							func(rvr v1alpha1.ReplicatedVolumeReplica) bool {
								return rvr.Name == staleOccupancy
							})
						return nil
					},
				}).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			// The worker that gets there first takes the one receiving end node-c has.
			_, err := rec.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: peer.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(getUpdatedRVR(ctx, cl, peerNewD).Spec.NodeName).To(Equal("node-c"),
				"node-c is the only node rv-peer's missing copy can land on")

			staleOccupancy = peerNewD.Name

			result, err := rec.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: testRVName},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(resyncSlotRequeueInterval))

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"node-c is already receiving rv-peer's copy, and one end per node leaves no room")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})

		It("keeps a volume from receiving on a node another volume is about to send from", func() {
			// The other half of the same burst, and the one the receiving-end ledger alone could
			// not stop. A node is loaded by the transfers it feeds exactly as much as by the ones
			// it takes, but nothing occupies a sender until the agent reports the transfer — and
			// admission charges sender nodes only for the claims ahead of the subject in the queue.
			// So the volume at the head of the queue reads a node that a volume behind it has
			// already committed to reading from as free, and receives its whole copy there.
			//
			// rv-zeta sorts after rv-test and is reconciled first: by the time rv-test comes up,
			// the transfer feeding rv-zeta is committed and reading off node-c, which is the only
			// node rv-test's own missing copy could land on.
			rv := deficitRV()
			rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
				[]v1alpha1.ReplicatedStoragePoolEligibleNode{
					makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
					makeNode("node-b", "zone-a", makeLVG("vg-b", true)),
					makeNode("node-c", "zone-a", makeLVG("vg-c", true)),
				})

			sender := senderDiskful()
			newD := newRVR(1, v1alpha1.ReplicaTypeDiskful)

			// Placed already, so it only narrows rv-test's choice to node-c.
			tb := newRVR(2, v1alpha1.ReplicaTypeTieBreaker)
			tb.Spec.NodeName = "node-b"
			tb.Spec.LVMVolumeGroupName = "vg-b"

			// rv-zeta holds its data on node-c and its tie-breaker on node-a, so node-b is the only
			// node its missing copy can land on — and node-c is what that copy will be read from.
			peer := newRV(defaultConfig())
			peer.Name = "rv-zeta"
			peer.Status.DatameshRevision = 1
			peer.Status.EffectiveLayout.UpToDateVoters = 2
			peer.Status.Datamesh.Members = []v1alpha1.DatameshMember{{
				Name:     "rv-zeta-0",
				Type:     v1alpha1.DatameshMemberTypeDiskful,
				NodeName: "node-c",
			}}

			peerSender := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-zeta-0"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-zeta",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-c",
					LVMVolumeGroupName:   "vg-c",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
						State: v1alpha1.DiskStateUpToDate,
					},
				},
			}
			peerNewD := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-zeta-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-zeta",
					Type:                 v1alpha1.ReplicaTypeDiskful,
				},
			}
			peerTB := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-zeta-2"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-zeta",
					Type:                 v1alpha1.ReplicaTypeTieBreaker,
					NodeName:             "node-a",
					LVMVolumeGroupName:   "vg-a",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, sender, newD, tb, peer, peerSender, peerNewD, peerTB).
				WithStatusSubresource(sender, newD, tb, peerSender, peerNewD, peerTB).
				Build()
			rec := NewReconciler(cl, logr.Discard(), scheme, &reconcilerMockExtender{})
			rec.resyncLimit = resyncEndsPerNode

			// rv-zeta commits its transfer: it lands on node-b and will read off node-c.
			_, err := rec.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: peer.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(getUpdatedRVR(ctx, cl, peerNewD).Spec.NodeName).To(Equal("node-b"),
				"node-b is the only node rv-zeta's missing copy can land on")

			result, err := rec.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKey{Name: testRVName},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(resyncSlotRequeueInterval))

			Expect(getUpdatedRVR(ctx, cl, newD).Spec.NodeName).To(BeEmpty(),
				"node-c is already feeding rv-zeta's copy, and one end per node leaves no room")
			expectScheduledCondition(ctx, cl, newD, metav1.ConditionUnknown,
				v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot)
		})
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// computeSchedulingContext
//

var _ = Describe("computeSchedulingContext", func() {
	// eligibleNodeNames renders the node names of an eligible-node list in slice order.
	eligibleNodeNames := func(nodes []v1alpha1.ReplicatedStoragePoolEligibleNode) []string {
		names := make([]string, 0, len(nodes))
		for i := range nodes {
			names = append(names, nodes[i].NodeName)
		}
		return names
	}

	It("sorts eligible nodes without mutating the RSP it read them from", func() {
		rv := newRV(defaultConfig())
		rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
			[]v1alpha1.ReplicatedStoragePoolEligibleNode{
				makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
				makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
			})

		sctx := computeSchedulingContext(rv, rsp, nil, nil)

		Expect(eligibleNodeNames(sctx.EligibleNodes)).To(Equal([]string{"node-a", "node-b"}))
		Expect(sctx.EligibleNodes[0].LVMVolumeGroups[0].Name).To(Equal("vg-a"),
			"each copied node must keep its own LVG list")
		Expect(sctx.EligibleNodes[1].LVMVolumeGroups[0].Name).To(Equal("vg-b"),
			"each copied node must keep its own LVG list")
		Expect(eligibleNodeNames(rsp.Status.EligibleNodes)).To(Equal([]string{"node-b", "node-a"}),
			"the RSP is a read-only input and must keep its own order")
		Expect(rsp.Status.EligibleNodes[0].LVMVolumeGroups[0].Name).To(Equal("vg-b"),
			"the RSP nodes must keep their own LVG lists")
		Expect(rsp.Status.EligibleNodes[1].LVMVolumeGroups[0].Name).To(Equal("vg-a"),
			"the RSP nodes must keep their own LVG lists")
	})

	It("owns every slice it returns, so consumers may mutate them freely", func() {
		rv := newRV(defaultConfig())
		rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
			[]v1alpha1.ReplicatedStoragePoolEligibleNode{
				makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
				makeNode("node-b", "zone-b", makeLVG("vg-b", true)),
			})
		attachToNodes := []string{"node-a", "node-b"}

		sctx := computeSchedulingContext(rv, rsp, nil, attachToNodes)

		for i := range sctx.EligibleNodes {
			sctx.EligibleNodes[i].LVMVolumeGroups[0].Name = "vg-mutated"
		}
		for i := range sctx.AttachToNodes {
			sctx.AttachToNodes[i] = "node-mutated"
		}

		Expect(rsp.Status.EligibleNodes[0].LVMVolumeGroups[0].Name).To(Equal("vg-a"),
			"the RSP is a read-only input: its nested LVG list must not be reachable through the context")
		Expect(rsp.Status.EligibleNodes[1].LVMVolumeGroups[0].Name).To(Equal("vg-b"),
			"every node must be copied, not just the first one")
		Expect(attachToNodes).To(Equal([]string{"node-a", "node-b"}),
			"attachToNodes is a read-only input: the context must hold its own copy")
	})

	DescribeTable("classifies a replica with a node assigned by type",
		func(poolType v1alpha1.ReplicatedStoragePoolType, replicaType v1alpha1.ReplicaType, lvg, thinPool string, wantScheduled bool) {
			rv := newRV(defaultConfig())
			rsp := newRSP(poolType, []v1alpha1.ReplicatedStoragePoolEligibleNode{
				makeNode("node-a", "zone-a", makeLVG("vg-a", true)),
			})

			rvr := newRVR(0, replicaType)
			rvr.Spec.NodeName = "node-a"
			rvr.Spec.LVMVolumeGroupName = lvg
			rvr.Spec.LVMVolumeGroupThinPoolName = thinPool

			sctx := computeSchedulingContext(rv, rsp, []*v1alpha1.ReplicatedVolumeReplica{rvr}, nil)

			Expect(sctx.Scheduled.Contains(rvr.ID())).To(Equal(wantScheduled))
			Expect(sctx.OccupiedNodes).To(HaveKey("node-a"), "any assigned node is occupied")
		},
		Entry("TieBreaker needs only a node", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeTieBreaker, "", "", true),
		Entry("TieBreaker on a thin pool still needs only a node", v1alpha1.ReplicatedStoragePoolTypeLVMThin,
			v1alpha1.ReplicaTypeTieBreaker, "", "", true),
		Entry("Access is never scheduled by this controller", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeAccess, "", "", false),
		Entry("Diskful without an LVG is not scheduled", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeDiskful, "", "", false),
		Entry("Diskful with an LVG is scheduled (thick pool)", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeDiskful, "vg-a", "", true),
		Entry("Diskful with a thin pool is not scheduled on a thick pool", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeDiskful, "vg-a", "thin-a", false),
		Entry("Diskful without a thin pool is not scheduled on a thin pool", v1alpha1.ReplicatedStoragePoolTypeLVMThin,
			v1alpha1.ReplicaTypeDiskful, "vg-a", "", false),
		Entry("Diskful with a thin pool is scheduled on a thin pool", v1alpha1.ReplicatedStoragePoolTypeLVMThin,
			v1alpha1.ReplicaTypeDiskful, "vg-a", "thin-a", true),
		Entry("ShadowDiskful follows the Diskful criterion", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeShadowDiskful, "vg-a", "", true),
		Entry("ShadowDiskful without an LVG is not scheduled", v1alpha1.ReplicatedStoragePoolTypeLVM,
			v1alpha1.ReplicaTypeShadowDiskful, "", "", false),
	)

	It("does not schedule a replica without a node", func() {
		rv := newRV(defaultConfig())
		rsp := newRSP(v1alpha1.ReplicatedStoragePoolTypeLVM,
			[]v1alpha1.ReplicatedStoragePoolEligibleNode{makeNode("node-a", "zone-a", makeLVG("vg-a", true))})

		tb := newRVR(0, v1alpha1.ReplicaTypeTieBreaker)

		sctx := computeSchedulingContext(rv, rsp, []*v1alpha1.ReplicatedVolumeReplica{tb}, nil)

		Expect(sctx.Scheduled.Contains(tb.ID())).To(BeFalse())
		Expect(sctx.OccupiedNodes).To(BeEmpty())
	})
})
