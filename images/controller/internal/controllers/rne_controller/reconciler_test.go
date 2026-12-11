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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
)

func TestRNEController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "rne_controller Reconciler Suite")
}

var _ = Describe("Reconciler", func() {
	const node = "worker-2"

	var (
		ctx   context.Context
		cl    client.WithWatch
		rec   *Reconciler
		clock time.Time
	)

	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	rvr := func(name, rvName, nodeName string, typ v1alpha1.ReplicaType) *v1alpha1.ReplicatedVolumeReplica {
		return &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: rvName,
				NodeName:             nodeName,
				Type:                 typ,
			},
		}
	}

	blockedRV := func(name, msg string, reasons ...v1alpha1.EvictionBlockReason) *v1alpha1.ReplicatedVolume {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
		obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse, Reason: "EvictionBlocked", Message: msg})
		reason := v1alpha1.EvictionBlockReasonGuardBlocked
		if len(reasons) > 0 {
			reason = reasons[0]
		}
		rv.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: name + "-0", Reason: reason, Message: msg}}
		return rv
	}

	drainEvents := func(recorder *events.FakeRecorder) []string {
		got := []string{}
		for {
			select {
			case event := <-recorder.Events:
				got = append(got, event)
			default:
				return got
			}
		}
	}

	setup := func(objs ...client.Object) {
		scheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(snc.AddToScheme(scheme)).To(Succeed())
		objs = append(objs, &v1alpha1.ReplicatedNodeEviction{
			ObjectMeta: metav1.ObjectMeta{Name: node},
			Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: node},
		})
		cl = testhelpers.WithPodByNodeNameIndex(testhelpers.WithLLVByReplicatedVolumeNodeNameIndex(testhelpers.WithRVAByReplicatedVolumeNameIndex(testhelpers.WithRVRByReplicatedVolumeNameIndex(testhelpers.WithRVRByNodeNameIndex(
			fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(&v1alpha1.ReplicatedNodeEviction{}, &v1alpha1.ReplicatedVolume{}),
		))))).Build()
		rec = NewReconciler(cl)
		rec.now = func() time.Time { return clock }
	}

	reconcileRNE := func() *v1alpha1.ReplicatedNodeEviction {
		GinkgoHelper()
		result, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		var got v1alpha1.ReplicatedNodeEviction
		Expect(cl.Get(ctx, client.ObjectKey{Name: node}, &got)).To(Succeed())
		return &got
	}

	completedCond := func(rne *v1alpha1.ReplicatedNodeEviction) *metav1.Condition {
		return obju.GetStatusCondition(rne, v1alpha1.ReplicatedNodeEvictionCondCompletedType)
	}

	blockedCond := func(rne *v1alpha1.ReplicatedNodeEviction) *metav1.Condition {
		GinkgoHelper()
		cond := obju.GetStatusCondition(rne, v1alpha1.ReplicatedNodeEvictionCondBlockedType)
		Expect(cond).NotTo(BeNil())
		return cond
	}

	BeforeEach(func() {
		ctx = context.Background()
		clock = t0
	})

	DescribeTable("blocks an excluded node without a matching RV handoff", func(conditionMessage string, otherReplicaHandoff bool) {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"}}
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: "pool-a"}
		if conditionMessage != "" {
			obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse,
				Reason: "InConflictWithEligibleNodes", Message: conditionMessage})
		}
		if otherReplicaHandoff {
			rv.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{{
				ReplicaName: "rv-a-1", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation, Message: "another node is missing",
			}}
		}
		setup(rv, rvr("rv-a-0", rv.Name, node, v1alpha1.ReplicaTypeDiskful),
			&v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}})
		got := reconcileRNE()
		message := "node worker-2 is not among eligible nodes of pool pool-a; RV has not handed this replica off to evacuation; automatic evacuation cannot take over with Manual strategy, without an RSC, or while the node is Ready or within the NotReady grace period; return the node to the pool or resolve the conflict manually"
		if conditionMessage != "" {
			message += "; " + conditionMessage
		}
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
			Volume: "rv-a", Replica: "rv-a-0", Reason: v1alpha1.EvictionBlockReasonGuardBlocked, Message: message,
		}}))
		Expect(blockedCond(got).Status).To(Equal(metav1.ConditionTrue))
		Expect(blockedCond(got).Reason).To(Equal("GuardBlocked"))
		Expect(got.Status.Reason).To(BeEmpty())
	}, Entry("with placement details", "node worker-2 no longer matches pool selectors", false),
		Entry("without placement details", "", false), Entry("handoff belongs to another replica", "", true))

	It("copies an RV handoff even after the node returns to the pool", func() {
		rv := blockedRV("rv-a", "handed off to evacuation: Node worker-2 does not exist", v1alpha1.EvictionBlockReasonHandedOffToEvacuation)
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: "pool-a"}
		obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionTrue,
			Reason: "SatisfyEligibleNodes", Message: "All members are on eligible nodes"})
		setup(rv, rvr("rv-a-0", rv.Name, node, v1alpha1.ReplicaTypeDiskful), &v1alpha1.ReplicatedStoragePool{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
			Status:     v1alpha1.ReplicatedStoragePoolStatus{EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: node}}},
		})
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
			Volume: "rv-a", Replica: "rv-a-0", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation,
			Message: rv.Status.EvictionBlockers[0].Message,
		}}))
		Expect(blockedCond(got).Status).To(Equal(metav1.ConditionFalse))
		Expect(got.Status.Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation))
	})

	keepEvictionVerdict := func(rv *v1alpha1.ReplicatedVolume) {
		obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse,
			Reason: "EvictionBlocked", Message: "removal guard blocked"})
		rv.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: "rv-a-0", Reason: "GuardBlocked", Message: "removal guard blocked"}}
	}

	DescribeTable("classifies typed RV handoffs and eviction blockers",
		func(mutate func(*v1alpha1.ReplicatedVolume, *v1alpha1.ReplicatedStoragePool, *v1alpha1.ReplicatedVolumeReplica),
			wantReason, wantMessage string, wantBlocked metav1.ConditionStatus, wantStatusReason v1alpha1.ReplicatedNodeEvictionReason) {
			rv := blockedRV("rv-a", "Evacuation of replica rv-a-0 is blocked: no live UpToDate diskful replica", v1alpha1.EvictionBlockReasonHandedOffToEvacuation)
			rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: "pool-a"}
			rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node, ReplacementName: "rv-a-1"}}
			obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse,
				Reason: "ConflictResolutionBlocked", Message: "Evacuation of replica rv-a-0 is blocked: no live UpToDate diskful replica"})
			pool := &v1alpha1.ReplicatedStoragePool{}
			pool.Name = "pool-a"
			replica := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
			mutate(rv, pool, replica)
			setup(rv, replica, pool)
			got := reconcileRNE()
			Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
				Volume: "rv-a", Replica: "rv-a-0", Reason: v1alpha1.EvictionBlockReason(wantReason), Message: wantMessage,
			}}))
			Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 1, Remaining: 1, Blocked: 1}))
			Expect(blockedCond(got).Reason).To(Equal(wantReason))
			Expect(blockedCond(got).Status).To(Equal(wantBlocked))
			Expect(got.Status.Reason).To(Equal(wantStatusReason))
		},
		Entry("outside eligible nodes", func(*v1alpha1.ReplicatedVolume, *v1alpha1.ReplicatedStoragePool, *v1alpha1.ReplicatedVolumeReplica) {},
			"HandedOffToEvacuation", "Evacuation of replica rv-a-0 is blocked: no live UpToDate diskful replica", metav1.ConditionFalse, v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation),
		Entry("eligible node keeps the eviction verdict", func(rv *v1alpha1.ReplicatedVolume, pool *v1alpha1.ReplicatedStoragePool, _ *v1alpha1.ReplicatedVolumeReplica) {
			keepEvictionVerdict(rv)
			pool.Status.EligibleNodes = []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: node, Evicting: true}}
		}, "GuardBlocked", "removal guard blocked", metav1.ConditionTrue, v1alpha1.ReplicatedNodeEvictionReason("")),
		Entry("missing pool keeps the eviction verdict", func(rv *v1alpha1.ReplicatedVolume, _ *v1alpha1.ReplicatedStoragePool, _ *v1alpha1.ReplicatedVolumeReplica) {
			keepEvictionVerdict(rv)
			rv.Status.Configuration.ReplicatedStoragePoolName = "missing"
		}, "GuardBlocked", "removal guard blocked", metav1.ConditionTrue, v1alpha1.ReplicatedNodeEvictionReason("")),
		Entry("unconfigured volume keeps the eviction verdict", func(rv *v1alpha1.ReplicatedVolume, _ *v1alpha1.ReplicatedStoragePool, _ *v1alpha1.ReplicatedVolumeReplica) {
			keepEvictionVerdict(rv)
			rv.Status.Configuration = nil
		}, "GuardBlocked", "removal guard blocked", metav1.ConditionTrue, v1alpha1.ReplicatedNodeEvictionReason("")),
		Entry("maintenance precedes handoff", func(rv *v1alpha1.ReplicatedVolume, _ *v1alpha1.ReplicatedStoragePool, _ *v1alpha1.ReplicatedVolumeReplica) {
			rv.Spec.Maintenance = "NoResourceReconciliation"
		}, "UnderMaintenance", "volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared", metav1.ConditionTrue, v1alpha1.ReplicatedNodeEvictionReason("")),
		Entry("terminating replica still holds data", func(_ *v1alpha1.ReplicatedVolume, _ *v1alpha1.ReplicatedStoragePool, replica *v1alpha1.ReplicatedVolumeReplica) {
			replica.DeletionTimestamp = new(metav1.Now())
			obju.AddFinalizer(replica, v1alpha1.RVRControllerFinalizer)
		}, "HandedOffToEvacuation", "Evacuation of replica rv-a-0 is blocked: no live UpToDate diskful replica", metav1.ConditionFalse, v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation),
		Entry("missing condition still copies the RV handoff", func(rv *v1alpha1.ReplicatedVolume, _ *v1alpha1.ReplicatedStoragePool, _ *v1alpha1.ReplicatedVolumeReplica) {
			obju.RemoveStatusCondition(rv, "SatisfyEligibleNodes")
		}, "HandedOffToEvacuation", "Evacuation of replica rv-a-0 is blocked: no live UpToDate diskful replica", metav1.ConditionFalse, v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation),
	)

	DescribeTable("excludes handoffs from the Blocked condition",
		func(extraObjects []client.Object, wantCount int32, wantCondition metav1.Condition) {
			pool := &v1alpha1.ReplicatedStoragePool{}
			pool.Name = "pool-a"
			objects := []client.Object{pool}
			for _, name := range []string{"rv-b", "rv-c"} {
				rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
					Configuration:    &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: pool.Name},
					EvictionMoves:    []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: name + "-0", NodeName: node}},
					EvictionBlockers: []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: name + "-0", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation, Message: "Node worker-2 does not exist"}},
				}}
				rv.Name = name
				objects = append(objects, rv, rvr(name+"-0", name, node, v1alpha1.ReplicaTypeDiskful))
			}
			objects = append(objects, extraObjects...)
			setup(objects...)
			recorder := events.NewFakeRecorder(10)
			rec.recorder = recorder
			got := reconcileRNE()
			Expect(got.Status.Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation))
			Expect(got.Status.BlockedVolumes).To(ContainElements(
				And(HaveField("Volume", "rv-b"), HaveField("Reason", v1alpha1.EvictionBlockReasonHandedOffToEvacuation)),
				And(HaveField("Volume", "rv-c"), HaveField("Reason", v1alpha1.EvictionBlockReasonHandedOffToEvacuation)),
			))
			Expect(drainEvents(recorder)).To(ContainElements(
				ContainSubstring("Warning VolumeBlocked Volume rv-b, replica rv-b-0: HandedOffToEvacuation"),
				ContainSubstring("Warning VolumeBlocked Volume rv-c, replica rv-c-0: HandedOffToEvacuation"),
			))
			Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: wantCount, Remaining: wantCount, Blocked: wantCount}))
			Expect(blockedCond(got).Status).To(Equal(wantCondition.Status))
			Expect(blockedCond(got).Reason).To(Equal(wantCondition.Reason))
			Expect(blockedCond(got).Message).To(Equal(wantCondition.Message))
		},
		Entry("only handoffs", []client.Object{}, int32(2), metav1.Condition{
			Status: metav1.ConditionFalse, Reason: v1alpha1.ReplicatedNodeEvictionCondBlockedReasonHandedOffToEvacuation,
			Message: "2 volume(s) handed off to evacuation",
		}),
		Entry("handoffs and NoEligibleNode", []client.Object{
			blockedRV("rv-a", "rv-a-1: no capacity", v1alpha1.EvictionBlockReasonNoEligibleNode),
			rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
		}, int32(3), metav1.Condition{
			Status: metav1.ConditionTrue, Reason: v1alpha1.ReplicatedNodeEvictionCondBlockedReasonNoEligibleNode,
			Message: "1 volume(s) blocked: NoEligibleNode: 1; 2 volume(s) handed off to evacuation",
		}),
	)

	It("keeps the handoff reason through completion", func() {
		rv := blockedRV("rv-a", "Node worker-2 does not exist", v1alpha1.EvictionBlockReasonHandedOffToEvacuation)
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: "pool-a"}
		replica := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
		objects := []client.Object{rv, replica, &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}}}

		setup(objects...)
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			Expect(obj).NotTo(BeAssignableToTypeOf(&corev1.Node{}), "handoff is copied from RV without a Node lookup")
			return cl.Get(ctx, key, obj, opts...)
		}})
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(HaveLen(1))
		Expect(got.Status.BlockedVolumes[0].Reason).To(Equal(v1alpha1.EvictionBlockReasonHandedOffToEvacuation))
		Expect(blockedCond(got).Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionCondBlockedReasonHandedOffToEvacuation))
		Expect(got.Status.Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation))
		Expect(cl.Delete(ctx, replica)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		Expect(got.Status.Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation))
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 1}))
		Expect(got.Status.BlockedVolumes).To(BeEmpty())
		Expect(completedCond(got).Status).To(Equal(metav1.ConditionTrue))
		Expect(reconcileRNE().ResourceVersion).To(Equal(got.ResourceVersion))
	})

	It("reads each present or absent pool once per pass and retries errors", func() {
		var objects []client.Object
		for i, poolName := range []string{"pool-a", "pool-a", "missing", "missing"} {
			name := fmt.Sprintf("rv-%d", i)
			rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: poolName},
			}}
			objects = append(objects, rv, rvr(name+"-0", name, node, v1alpha1.ReplicaTypeDiskful))
		}
		objects = append(objects, &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}})
		setup(objects...)
		reads := map[string]int{}
		var readErr error
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.ReplicatedStoragePool); ok {
				options := (&client.GetOptions{}).ApplyOptions(opts)
				Expect(options.UnsafeDisableDeepCopy).To(Equal(new(true)))
				reads[key.Name]++
				if readErr != nil {
					return readErr
				}
			}
			return cl.Get(ctx, key, obj, opts...)
		}})
		Expect(reconcileRNE().Status.Replicas.Blocked).To(BeEquivalentTo(2))
		Expect(reads).To(Equal(map[string]int{"pool-a": 1, "missing": 1}))
		readErr = errors.New("pool cache read failed")
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, readErr)).To(BeTrue())
	})

	It("keeps handoff history outside the displayed blockers", func() {
		var objects []client.Object
		for i := range 10 {
			name := fmt.Sprintf("paused-%02d", i)
			rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.ReplicatedVolumeSpec{Maintenance: "NoResourceReconciliation"}}
			objects = append(objects, rv, rvr(name+"-0", name, node, v1alpha1.ReplicaTypeDiskful))
		}
		pool := &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}}
		handedOff := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "zz-handoff"}, Status: v1alpha1.ReplicatedVolumeStatus{
			Configuration:    &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: pool.Name},
			EvictionBlockers: []v1alpha1.ReplicatedVolumeEvictionBlocker{{ReplicaName: "zz-handoff-0", Reason: v1alpha1.EvictionBlockReasonHandedOffToEvacuation, Message: "Node worker-2 does not exist"}},
		}}
		setup(append(objects, pool, handedOff, rvr("zz-handoff-0", handedOff.Name, node, v1alpha1.ReplicaTypeDiskful))...)
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(HaveLen(10))
		Expect(got.Status.Replicas.Blocked).To(BeEquivalentTo(11))
		Expect(blockedCond(got).Status).To(Equal(metav1.ConditionTrue))
		Expect(blockedCond(got).Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionCondBlockedReasonUnderMaintenance))
		Expect(blockedCond(got).Message).To(Equal("10 volume(s) blocked: UnderMaintenance: 10; 1 volume(s) handed off to evacuation"))
		Expect(got.Status.Reason).To(Equal(v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation))

	})

	It("waits for a detached backing LLV before completion and the completion event", func() {
		llv := &snc.LVMLogicalVolume{ObjectMeta: metav1.ObjectMeta{Name: "backing-a", DeletionTimestamp: new(metav1.Now()),
			Labels: map[string]string{v1alpha1.ReplicatedVolumeLabelKey: "rv-a"}, Finalizers: []string{"storage.deckhouse.io/sds-node-configurator"}},
			Status: &snc.LVMLogicalVolumeStatus{NodeName: node}}
		setup(llv)
		recorder := events.NewFakeRecorder(10)
		rec.recorder = recorder
		got := reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.CompletedAt).To(BeNil())
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{}))
		Expect(got.Status.Volumes).To(Equal(&v1alpha1.ReplicatedNodeEvictionVolumeCounts{}))
		Expect(completedCond(got).Status).To(Equal(metav1.ConditionFalse))
		Expect(completedCond(got).Reason).To(Equal("InProgress"))
		Expect(completedCond(got).Message).To(Equal("no data or voting replicas left on node worker-2; waiting for deletion of 1 backing volume(s): backing-a"))
		Expect(drainEvents(recorder)).To(Equal([]string{"Normal EvictionStarted Evicting 0 replica(s) on 0 volume(s) from node worker-2"}))
		Expect(reconcileRNE().ResourceVersion).To(Equal(got.ResourceVersion))
		Expect(drainEvents(recorder)).To(BeEmpty())

		Expect(cl.Get(ctx, client.ObjectKeyFromObject(llv), llv)).To(Succeed())
		obju.RemoveFinalizer(llv, "storage.deckhouse.io/sds-node-configurator")
		Expect(cl.Update(ctx, llv)).To(Succeed())
		clock = t0.Add(time.Minute)
		got = reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		Expect(got.Status.CompletedAt.Time).To(BeTemporally("==", clock))
		Expect(completedCond(got).Status).To(Equal(metav1.ConditionTrue))
		Expect(drainEvents(recorder)).To(Equal([]string{"Normal EvictionCompleted No data or voting replicas left on node worker-2"}))
	})

	It("lists backing LLVs only after replicas leave and retries a failed read", func() {
		replica := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
		setup(replica)
		readErr := errors.New("backing volume cache read failed")
		reads := 0
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*snc.LVMLogicalVolumeList); ok {
				reads++
				return readErr
			}
			return cl.List(ctx, list, opts...)
		}})
		Expect(reconcileRNE().Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(reads).To(BeZero())
		Expect(cl.Delete(ctx, replica)).To(Succeed())
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, readErr)).To(BeTrue())
		Expect(reads).To(Equal(1))
		rec.cl = cl
		Expect(reconcileRNE().Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
	})

	It("returns to InProgress for backing LLVs and limits sorted names to ten", func() {
		setup()
		Expect(reconcileRNE().Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		for i := 12; i > 0; i-- {
			llv := &snc.LVMLogicalVolume{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("backing-%02d", i),
				Labels: map[string]string{v1alpha1.ReplicatedVolumeLabelKey: "rv-a"}}, Status: &snc.LVMLogicalVolumeStatus{NodeName: node}}
			Expect(cl.Create(ctx, llv)).To(Succeed())
		}
		got := reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.CompletedAt).To(BeNil())
		Expect(completedCond(got).Message).To(Equal("no data or voting replicas left on node worker-2; waiting for deletion of 12 backing volume(s): backing-01, backing-02, backing-03, backing-04, backing-05, backing-06, backing-07, backing-08, backing-09, backing-10, ..."))
	})

	It("adds its finalizer and publishes progress in the same pass", func() {
		setup(rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		metadataPatches := 0
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			metadataPatches++
			data, err := patch.Data(obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(ContainSubstring(`"resourceVersion":`))
			return cl.Patch(ctx, obj, patch, opts...)
		}})

		got := reconcileRNE()
		Expect(got.Finalizers).To(ContainElement("sds-replicated-volume.deckhouse.io/rne-controller"))
		Expect(metadataPatches).To(Equal(1))
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.Replicas.Remaining).To(BeEquivalentTo(1))
		reconcileRNE()
		Expect(metadataPatches).To(Equal(1))
	})

	It("completes a request for a node without data or voting replicas at once", func() {
		setup(
			rvr("rv-a-0", "rv-a", "worker-1", v1alpha1.ReplicaTypeDiskful),
			rvr("rv-d-0", "rv-d", node, v1alpha1.ReplicaTypeAccess),
		)

		got := reconcileRNE()

		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		Expect(got.Status.StartedAt.Time).To(BeTemporally("==", t0))
		Expect(got.Status.CompletedAt).NotTo(BeNil())
		Expect(got.Status.CompletedAt.Time).To(BeTemporally("==", t0))
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{}))
		Expect(got.Status.Volumes).To(Equal(&v1alpha1.ReplicatedNodeEvictionVolumeCounts{}))
		blocked := blockedCond(got)
		Expect(blocked.Status).To(Equal(metav1.ConditionFalse))
		Expect(blocked.Reason).To(Equal("NotBlocked"))
		cond := completedCond(got)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("NodeEvicted"))
		Expect(cond.Message).To(Equal("no data or voting replicas left on node worker-2"))
	})

	It("counts D, TB and sD on the node and leaves Access out", func() {
		setup(
			rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-b-0", "rv-b", node, v1alpha1.ReplicaTypeTieBreaker),
			rvr("rv-c-0", "rv-c", node, v1alpha1.ReplicaTypeShadowDiskful),
			rvr("rv-d-0", "rv-d", node, v1alpha1.ReplicaTypeAccess),
		)

		got := reconcileRNE()

		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.StartedAt.Time).To(BeTemporally("==", t0))
		Expect(got.Status.CompletedAt).To(BeNil())
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 3, Remaining: 3}))
		Expect(got.Status.Volumes).To(Equal(&v1alpha1.ReplicatedNodeEvictionVolumeCounts{Remaining: 3}))
		cond := completedCond(got)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("InProgress"))
		Expect(cond.Message).To(Equal("3 replica(s) on 3 volume(s) left on node worker-2"))
	})

	It("counts an Access replica whose backing volume is not torn down yet", func() {
		demoted := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeAccess)
		demoted.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{LVMVolumeGroupName: "vg-1"}
		setup(demoted)

		got := reconcileRNE()

		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 1, Remaining: 1}))
	})

	It("counts a TieBreaker RVR with its own RV marker as one replica in progress", func() {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-tb"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{ReplicaName: "rv-tb-2", NodeName: node},
			}},
		}
		setup(rv, rvr("rv-tb-2", "rv-tb", node, v1alpha1.ReplicaTypeTieBreaker))
		Expect(reconcileRNE().Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{
			Initial: 1, Remaining: 1, InProgress: 1,
		}))
	})

	It("counts only matching markers of the replica's own volume and node", func() {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{ReplicaName: "rv-a-0", NodeName: "another-node"},
				{ReplicaName: "rv-b-0", NodeName: node},
				{ReplicaName: "rv-a-1", NodeName: node},
				{ReplicaName: "rv-a-2", NodeName: node},
			}},
		}
		demoted := rvr("rv-a-2", "rv-a", node, v1alpha1.ReplicaTypeAccess)
		demoted.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{}
		setup(rv,
			rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-b-0", "rv-b", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-a-1", "rv-a", node, v1alpha1.ReplicaTypeAccess), demoted,
		)
		got := reconcileRNE()
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 3, Remaining: 3, InProgress: 1}))
		rv.Status.EvictionMoves = nil
		Expect(cl.Status().Update(ctx, rv)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Replicas.InProgress).To(BeZero())
		Expect(got.Status.Replicas.Remaining).To(BeEquivalentTo(3))
	})

	It("reads each present or absent RV once per pass and retries read errors", func() {
		setup(&v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"}},
			rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-a-1", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-b-0", "rv-b", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-b-1", "rv-b", node, v1alpha1.ReplicaTypeDiskful),
		)
		reads := map[string]int{}
		var readErr error
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
				reads[key.Name]++
				if readErr != nil {
					return readErr
				}
			}
			return cl.Get(ctx, key, obj, opts...)
		}})
		Expect(reconcileRNE().Status.Replicas.InProgress).To(BeZero())
		Expect(reads).To(Equal(map[string]int{"rv-a": 1, "rv-b": 1}))
		readErr = errors.New("cache read failed")
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, readErr)).To(BeTrue())
	})

	It("counts marked moves through replica teardown and completion", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{ReplicaName: "rv-a-0", NodeName: node, ReplacementName: "rv-a-2"},
				{ReplicaName: "rv-a-1", NodeName: node},
			}},
		}
		first := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
		obju.AddFinalizer(first, v1alpha1.RVRControllerFinalizer)
		second := rvr("rv-a-1", "rv-a", node, v1alpha1.ReplicaTypeTieBreaker)
		setup(rv, first, second)
		got := reconcileRNE()
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 2, Remaining: 2, InProgress: 2}))
		Expect(got.Status.Volumes.Remaining).To(BeEquivalentTo(1))

		Expect(cl.Delete(ctx, first)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Replicas.InProgress).To(BeEquivalentTo(2))
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(first), first)).To(Succeed())
		obju.RemoveFinalizer(first, v1alpha1.RVRControllerFinalizer)
		Expect(cl.Update(ctx, first)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 2, Remaining: 1, InProgress: 1}))
		Expect(got.Status.CompletedAt).To(BeNil())

		Expect(cl.Delete(ctx, second)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 2}))
		Expect(got.Status.Volumes.Remaining).To(BeZero())
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		Expect(completedCond(got).Status).To(Equal(metav1.ConditionTrue))
	})

	It("keeps initial and startedAt while replicas leave, then completes", func() {
		setup(
			rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-b-0", "rv-b", node, v1alpha1.ReplicaTypeTieBreaker),
		)
		Expect(reconcileRNE().Status.Replicas.Initial).To(BeEquivalentTo(2))

		clock = t0.Add(5 * time.Minute)
		Expect(cl.Delete(ctx, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))).To(Succeed())
		got := reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.StartedAt.Time).To(BeTemporally("==", t0))
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 2, Remaining: 1}))
		Expect(got.Status.Volumes).To(Equal(&v1alpha1.ReplicatedNodeEvictionVolumeCounts{Remaining: 1}))
		Expect(completedCond(got).Message).To(Equal("1 replica(s) on 1 volume(s) left on node worker-2"))

		clock = t0.Add(10 * time.Minute)
		Expect(cl.Delete(ctx, rvr("rv-b-0", "rv-b", node, v1alpha1.ReplicaTypeTieBreaker))).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))
		Expect(got.Status.StartedAt.Time).To(BeTemporally("==", t0))
		Expect(got.Status.CompletedAt.Time).To(BeTemporally("==", t0.Add(10*time.Minute)))
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 2}))
		Expect(completedCond(got).Status).To(Equal(metav1.ConditionTrue))

		clock = t0.Add(15 * time.Minute)
		again := reconcileRNE()
		Expect(again.ResourceVersion).To(Equal(got.ResourceVersion))
	})

	It("goes back to InProgress when a data replica reappears after completion", func() {
		setup()
		Expect(reconcileRNE().Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseCompleted))

		Expect(cl.Create(ctx, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))).To(Succeed())
		got := reconcileRNE()

		Expect(got.Status.Phase).To(Equal(v1alpha1.ReplicatedNodeEvictionPhaseInProgress))
		Expect(got.Status.CompletedAt).To(BeNil())
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 0, Remaining: 1}))
	})

	It("does nothing for a request that does not exist", func() {
		setup()
		result, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: "worker-9"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
	})
	It("copies the blocker of each evictee into its own node request", func() {
		rv := blockedRV("rv-a", "volume-wide verdict must not replace per-replica details")
		rv.Status.EvictionBlockers = []v1alpha1.ReplicatedVolumeEvictionBlocker{
			{ReplicaName: "rv-a-0", Reason: v1alpha1.EvictionBlockReasonNoEligibleNode, Message: "rv-a-2: no space"},
			{ReplicaName: "rv-a-1", Reason: v1alpha1.EvictionBlockReasonGuardBlocked, Message: "rv-a-1: quorum guard"},
		}
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			rvr("rv-a-1", "rv-a", "worker-3", v1alpha1.ReplicaTypeTieBreaker),
			&v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "worker-3"}, Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "worker-3"}})
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{Volume: "rv-a", Replica: "rv-a-0", Reason: "NoEligibleNode", Message: "rv-a-2: no space"}}))
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: "worker-3"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-3"}, got)).To(Succeed())
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{Volume: "rv-a", Replica: "rv-a-1", Reason: "GuardBlocked", Message: "rv-a-1: quorum guard"}}))
	})

	It("reports UnderMaintenance until the volume is resumed", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Spec:       v1alpha1.ReplicatedVolumeSpec{Maintenance: "NoResourceReconciliation"},
		}
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
			Volume: "rv-a", Replica: "rv-a-0", Reason: "UnderMaintenance",
			Message: "volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared",
		}}))
		Expect(got.Status.Replicas.Blocked).To(BeEquivalentTo(1))
		cond := blockedCond(got)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("UnderMaintenance"))
		Expect(cond.Message).To(Equal("1 volume(s) blocked: UnderMaintenance: 1"))

		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
		rv.Spec.Maintenance = ""
		Expect(cl.Update(ctx, rv)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(BeNil())
		Expect(got.Status.Replicas.Blocked).To(BeZero())
		cond = blockedCond(got)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("NotBlocked"))
		Expect(cond.Message).To(BeEmpty())
	})

	It("names the live pods using a Local evictee volume on its node in alphabetical order", func() {
		rv := blockedRV("rv-a", "Local fallback", v1alpha1.EvictionBlockReasonWaitingForPodToLeave)
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{VolumeAccess: v1alpha1.VolumeAccessLocal}
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{{Name: "rv-a-0", NodeName: node, Attached: true}}
		pv := newConsumerPV("rv-a", "app", "data")
		setup(rv, pv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		for _, item := range []struct {
			name, namespace, node, claim string
			phase                        corev1.PodPhase
		}{
			{"z-pod", "app", node, "data", corev1.PodRunning},
			{"a-pod", "app", node, "data", corev1.PodPending},
			{"done", "app", node, "data", corev1.PodSucceeded},
			{"failed", "app", node, "data", corev1.PodFailed},
			{"other-node", "app", "worker-3", "data", corev1.PodRunning},
			{"other-claim", "app", node, "other", corev1.PodRunning},
			{"other-ns", "other", node, "data", corev1.PodRunning},
		} {
			Expect(cl.Create(ctx, newConsumerPod(item.name, item.namespace, item.node, item.claim, item.phase))).To(Succeed())
		}
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
			Volume: "rv-a", Replica: "rv-a-0", Reason: "WaitingForPodToLeave",
			Message: "waiting for pod app/a-pod, app/z-pod to leave node worker-2; Local fallback",
		}}))
	})

	It("lists pods once per pass for multiple Local volumes across namespaces", func() {
		var objects []client.Object
		for _, item := range []struct{ volume, namespace, pod string }{
			{"rv-a", "app-a", "pod-a"}, {"rv-b", "app-b", "pod-b"},
		} {
			rv := blockedRV(item.volume, "Local fallback", v1alpha1.EvictionBlockReasonWaitingForPodToLeave)
			rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{VolumeAccess: v1alpha1.VolumeAccessLocal}
			rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{{Name: item.volume + "-0", NodeName: node, Attached: true}}
			objects = append(objects, rv, rvr(item.volume+"-0", item.volume, node, v1alpha1.ReplicaTypeDiskful),
				newConsumerPV(item.volume, item.namespace, "data"), newConsumerPod(item.pod, item.namespace, node, "data", corev1.PodRunning))
		}
		setup(objects...)
		var pvGets, podLists int
		rec.apiReader = interceptor.NewClient(cl, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolume); ok {
					pvGets++
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					podLists++
					options := (&client.ListOptions{}).ApplyOptions(opts)
					Expect(options.Namespace).To(BeEmpty())
					Expect(options.FieldSelector.String()).To(Equal("spec.nodeName=worker-2"))
					Expect(options.Raw).NotTo(BeNil())
					Expect(options.Raw.ResourceVersion).To(Equal("0"))
				}
				return cl.List(ctx, list, opts...)
			},
		})
		for pass := 1; pass <= 2; pass++ {
			got := reconcileRNE()
			Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{
				{Volume: "rv-a", Replica: "rv-a-0", Reason: "WaitingForPodToLeave", Message: "waiting for pod app-a/pod-a to leave node worker-2; Local fallback"},
				{Volume: "rv-b", Replica: "rv-b-0", Reason: "WaitingForPodToLeave", Message: "waiting for pod app-b/pod-b to leave node worker-2; Local fallback"},
			}))
			Expect(pvGets).To(Equal(2 * pass))
			Expect(podLists).To(Equal(pass))
		}
	})

	DescribeTable("resolves Local pod names through the API reader with RV message fallback", func(scenario, message string) {
		rv := blockedRV("rv-a", "Local fallback", v1alpha1.EvictionBlockReasonWaitingForPodToLeave)
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{VolumeAccess: v1alpha1.VolumeAccessLocal}
		attachment := &v1alpha1.ReplicatedVolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "rva"},
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{ReplicatedVolumeName: "rv-a", NodeName: node}}
		setup(rv, attachment, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		pv := newConsumerPV("rv-a", "app", "pod-data")
		pod := newConsumerPod("pod", "app", node, "pod-data", corev1.PodRunning)
		switch scenario {
		case "ephemeral":
			pod.Spec.Volumes[0].PersistentVolumeClaim = nil
			pod.Spec.Volumes[0].Ephemeral = &corev1.EphemeralVolumeSource{}
		case "no claimRef":
			pv.Spec.ClaimRef = nil
		case "succeeded":
			pod.Status.Phase = corev1.PodSucceeded
		case "other node":
			pod.Spec.NodeName = "worker-3"
		}
		if scenario != "no PV" {
			Expect(cl.Create(ctx, pv)).To(Succeed())
		}
		Expect(cl.Create(ctx, pod)).To(Succeed())
		// Workload lookup must bypass the cached client, which only sees agent pods.
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				Expect(obj).NotTo(BeAssignableToTypeOf(&corev1.PersistentVolume{}))
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				Expect(list).NotTo(BeAssignableToTypeOf(&corev1.PodList{}))
				return cl.List(ctx, list, opts...)
			},
		})
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{
			Volume: "rv-a", Replica: "rv-a-0", Reason: "WaitingForPodToLeave", Message: message,
		}}))
	},
		Entry("generic ephemeral claim", "ephemeral", "waiting for pod app/pod to leave node worker-2; Local fallback"),
		Entry("PV not found", "no PV", "Local fallback"),
		Entry("PV without claim", "no claimRef", "Local fallback"),
		Entry("completed pod", "succeeded", "Local fallback"),
		Entry("pod moved to another node", "other node", "Local fallback"),
	)

	DescribeTable("propagates uncached workload lookup failures", func(failPV bool) {
		rv := blockedRV("rv-a", "Local fallback", v1alpha1.EvictionBlockReasonWaitingForPodToLeave)
		rv.Status.Configuration = &v1alpha1.ReplicatedVolumeConfiguration{VolumeAccess: v1alpha1.VolumeAccessLocal}
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{{Name: "rv-a-0", NodeName: node, Attached: true}}
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful),
			newConsumerPV("rv-a", "app", "data"))
		readErr := errors.New("workload lookup failed")
		rec.apiReader = interceptor.NewClient(cl, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failPV {
					return readErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return readErr },
		})
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, readErr)).To(BeTrue())
		if failPV {
			Expect(err.Error()).To(ContainSubstring("getting PersistentVolume rv-a"))
		} else {
			Expect(err.Error()).To(ContainSubstring("listing Pods on node worker-2"))
		}
	},
		Entry("PV Get", true),
		Entry("Pod List", false),
	)

	DescribeTable("copies typed volume blockers without replica or attachment reads",
		func(reason v1alpha1.EvictionBlockReason, message string) {
			rv := blockedRV("rv-a", message, reason)
			rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node}}
			setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
			rec.cl = interceptor.NewClient(cl, interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				Expect(list).NotTo(BeAssignableToTypeOf(&v1alpha1.ReplicatedVolumeAttachmentList{}))
				if _, ok := list.(*v1alpha1.ReplicatedVolumeReplicaList); ok {
					Expect((&client.ListOptions{}).ApplyOptions(opts).FieldSelector.String()).To(Equal("spec.nodeName=worker-2"))
				}
				return cl.List(ctx, list, opts...)
			}})
			if reason != v1alpha1.EvictionBlockReasonWaitingForPodToLeave {
				rec.apiReader = interceptor.NewClient(cl, interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return errors.New("unexpected workload Get")
					},
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return errors.New("unexpected workload List")
					},
				})
			}
			got := reconcileRNE()
			Expect(got.Status.BlockedVolumes).To(Equal([]v1alpha1.EvictionBlockedVolume{{Volume: "rv-a", Replica: "rv-a-0", Reason: reason, Message: message}}))
			Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 1, Remaining: 1, Blocked: 1}))
			Expect(blockedCond(got).Reason).To(Equal(string(reason)))
		},
		Entry("scheduler failure", v1alpha1.EvictionBlockReasonNoEligibleNode, "rv-a-1: 0/3 nodes: insufficient capacity"),
		Entry("resync limiter", v1alpha1.EvictionBlockReasonWaitingForResyncSlot, "rv-a-1: resync slots are occupied"),
		Entry("Local consumer", v1alpha1.EvictionBlockReasonWaitingForPodToLeave, "rv-a-0: attached with volumeAccess=Local"),
		Entry("guard refusal", v1alpha1.EvictionBlockReasonGuardBlocked, "rv-a-0: no quorum"),
	)

	DescribeTable("does not infer a blocker when its replica has no entry", func(marked bool) {
		rv := blockedRV("rv-a", "another evictee is blocked", v1alpha1.EvictionBlockReasonNoEligibleNode)
		rv.Status.EvictionBlockers[0].ReplicaName = "rv-a-1"
		if marked {
			rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node}}
		}
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(BeEmpty())
		Expect(got.Status.Replicas.Blocked).To(BeZero())
		if marked {
			Expect(got.Status.Replicas.InProgress).To(BeEquivalentTo(1))
		} else {
			Expect(got.Status.Replicas.InProgress).To(BeZero())
		}
	}, Entry("marked move", true), Entry("unmarked replica", false))

	It("keeps an EvictionInProgress marker unblocked despite a scheduler failure", func() {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"}}
		obju.SetStatusCondition(rv, metav1.Condition{Type: "SatisfyEligibleNodes", Status: metav1.ConditionFalse, Reason: "EvictionInProgress", Message: "replacement is joining"})
		rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node}}
		replacement := rvr("rv-a-1", "rv-a", "", v1alpha1.ReplicaTypeDiskful)
		obju.SetStatusCondition(replacement, metav1.Condition{Type: "Scheduled", Status: metav1.ConditionFalse, Reason: "NoEligibleNodes", Message: "old verdict"})
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful), replacement)
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(BeNil())
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 1, Remaining: 1, InProgress: 1}))
		cond := blockedCond(got)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("NotBlocked"))
	})

	It("limits blockedVolumes to ten sorted volumes while counting all twelve", func() {
		var objects []client.Object
		for i := 1; i <= 12; i++ {
			name := fmt.Sprintf("volume-%02d", i)
			rv := blockedRV(name, "guard blocked")
			rv.Status.EvictionBlockers[0].ReplicaName = fmt.Sprintf("replica-%02d", 12-i)
			objects = append(objects, rv, rvr(fmt.Sprintf("replica-%02d", 12-i), name, node, v1alpha1.ReplicaTypeDiskful))
		}
		setup(objects...)
		got := reconcileRNE()
		Expect(got.Status.Replicas).To(Equal(&v1alpha1.ReplicatedNodeEvictionReplicaCounts{Initial: 12, Remaining: 12, Blocked: 12}))
		var expected []v1alpha1.EvictionBlockedVolume
		for i := range 10 {
			expected = append(expected, v1alpha1.EvictionBlockedVolume{
				Volume: fmt.Sprintf("volume-%02d", i+1), Replica: fmt.Sprintf("replica-%02d", 11-i),
				Reason: "GuardBlocked", Message: "guard blocked",
			})
		}
		Expect(got.Status.BlockedVolumes).To(Equal(expected))
		Expect(blockedCond(got).Message).To(Equal("12 volume(s) blocked: GuardBlocked: 12"))
		By("the condition also summarizes reasons beyond the displayed ten")
		var hidden v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKey{Name: "volume-12"}, &hidden)).To(Succeed())
		hidden.Spec.Maintenance = "NoResourceReconciliation"
		Expect(cl.Update(ctx, &hidden)).To(Succeed())
		got = reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(HaveLen(10))
		Expect(got.Status.Replicas.Blocked).To(BeEquivalentTo(12))
		Expect(blockedCond(got).Status).To(Equal(metav1.ConditionTrue))
		Expect(blockedCond(got).Reason).To(Equal("Multiple"))
		Expect(blockedCond(got).Message).To(Equal("12 volume(s) blocked: GuardBlocked: 11, UnderMaintenance: 1"))
	})

	It("records eviction lifecycle events only for new status transitions", func() {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"}}
		replica := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
		setup(rv, replica)
		recorder := events.NewFakeRecorder(10)
		rec.recorder = recorder
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Normal EvictionStarted Evicting 1 replica(s) on 1 volume(s) from node worker-2"}))

		By("a volume becomes blocked")
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
		rv.Status.EvictionBlockers = blockedRV(rv.Name, "guard: 50% ready").Status.EvictionBlockers
		Expect(cl.Status().Update(ctx, rv)).To(Succeed())
		got := reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Warning VolumeBlocked Volume rv-a, replica rv-a-0: GuardBlocked: guard: 50% ready"}))

		By("the same status causes neither a patch nor an event")
		Expect(reconcileRNE().ResourceVersion).To(Equal(got.ResourceVersion))
		Expect(drainEvents(recorder)).To(Equal([]string{}))

		By("a changed message alone does not repeat the warning")
		rv.Status.EvictionBlockers[0].Message = "guard: 75% ready"
		Expect(cl.Status().Update(ctx, rv)).To(Succeed())
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{}))

		By("a changed reason emits another warning")
		rv.Spec.Maintenance = "NoResourceReconciliation"
		Expect(cl.Update(ctx, rv)).To(Succeed())
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Warning VolumeBlocked Volume rv-a, replica rv-a-0: UnderMaintenance: volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared"}))

		By("the last replica leaves")
		Expect(cl.Delete(ctx, replica)).To(Succeed())
		got = reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Normal EvictionCompleted No data or voting replicas left on node worker-2"}))
		Expect(got.Status.BlockedVolumes).To(BeNil())
		cond := blockedCond(got)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("NotBlocked"))
		Expect(reconcileRNE().ResourceVersion).To(Equal(got.ResourceVersion))
		Expect(drainEvents(recorder)).To(Equal([]string{}))
	})

	It("records no events when the status patch fails and retries the transitions", func() {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"}, Spec: v1alpha1.ReplicatedVolumeSpec{Maintenance: "NoResourceReconciliation"}}
		replica := rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful)
		setup(rv, replica)
		recorder := events.NewFakeRecorder(10)
		rec.recorder = recorder
		patchErr := errors.New("status patch failed")
		failing := interceptor.NewClient(cl, interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, subResource string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			Expect(subResource).To(Equal("status"))
			return patchErr
		}})
		rec.cl = failing
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, patchErr)).To(BeTrue())
		Expect(drainEvents(recorder)).To(Equal([]string{}))
		var got v1alpha1.ReplicatedNodeEviction
		Expect(cl.Get(ctx, client.ObjectKey{Name: node}, &got)).To(Succeed())
		Expect(got.Status.StartedAt).To(BeNil())

		rec.cl = cl
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{
			"Normal EvictionStarted Evicting 1 replica(s) on 1 volume(s) from node worker-2",
			"Warning VolumeBlocked Volume rv-a, replica rv-a-0: UnderMaintenance: volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared",
		}))

		Expect(cl.Delete(ctx, replica)).To(Succeed())
		rec.cl = failing
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node}})
		Expect(errors.Is(err, patchErr)).To(BeTrue())
		Expect(drainEvents(recorder)).To(Equal([]string{}))
		rec.cl = cl
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Normal EvictionCompleted No data or voting replicas left on node worker-2"}))
	})

	It("ignores deleting volumes even under maintenance with a typed blocker", func() {
		rv := blockedRV("rv-a", "guard")
		rv.Spec.Maintenance = "NoResourceReconciliation"
		obju.AddFinalizer(rv, "test/retain")
		rv.DeletionTimestamp = new(metav1.Now())
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes).To(BeEmpty())
		Expect(blockedCond(got).Reason).To(Equal("NotBlocked"))
	})

	It("warns about a volume outside the first ten only when it enters the list", func() {
		var objects []client.Object
		for i := range 11 {
			name := fmt.Sprintf("rv-%02d", i)
			rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.ReplicatedVolumeSpec{Maintenance: "NoResourceReconciliation"}}
			objects = append(objects, rv, rvr(name+"-0", name, node, v1alpha1.ReplicaTypeDiskful))
		}
		setup(objects...)
		recorder := events.NewFakeRecorder(20)
		rec.recorder = recorder
		reconcileRNE()
		expectedEvents := []string{"Normal EvictionStarted Evicting 11 replica(s) on 11 volume(s) from node worker-2"}
		for i := range 10 {
			expectedEvents = append(expectedEvents, fmt.Sprintf("Warning VolumeBlocked Volume rv-%02d, replica rv-%02d-0: UnderMaintenance: volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared", i, i))
		}
		Expect(drainEvents(recorder)).To(Equal(expectedEvents))

		var rv v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKey{Name: "rv-00"}, &rv)).To(Succeed())
		rv.Spec.Maintenance = ""
		Expect(cl.Update(ctx, &rv)).To(Succeed())
		reconcileRNE()
		Expect(drainEvents(recorder)).To(Equal([]string{"Warning VolumeBlocked Volume rv-10, replica rv-10-0: UnderMaintenance: volume is paused by spec.maintenance=NoResourceReconciliation; the replica will move when maintenance is cleared"}))
	})

	It("bounds the complete VolumeBlocked event note to 1024 UTF-8 bytes", func() {
		rv := blockedRV("rv-a", strings.Repeat("é", 512))
		setup(rv, rvr("rv-a-0", "rv-a", node, v1alpha1.ReplicaTypeDiskful))
		recorder := events.NewFakeRecorder(10)
		rec.recorder = recorder
		got := reconcileRNE()
		Expect(got.Status.BlockedVolumes[0].Message).To(HaveLen(1024))
		Expect(got.Status.BlockedVolumes[0].Message).NotTo(HaveSuffix("..."))
		recorded := drainEvents(recorder)
		Expect(recorded).To(Equal([]string{
			"Normal EvictionStarted Evicting 1 replica(s) on 1 volume(s) from node worker-2",
			"Warning VolumeBlocked Volume rv-a, replica rv-a-0: GuardBlocked: " + strings.Repeat("é", 489) + "...",
		}))
		note, found := strings.CutPrefix(recorded[1], "Warning VolumeBlocked ")
		Expect(found).To(BeTrue())
		Expect(note).To(HaveLen(1024))
		Expect(utf8.ValidString(note)).To(BeTrue())
	})

})

func newConsumerPV(name, namespace, claim string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{
		ClaimRef: &corev1.ObjectReference{Namespace: namespace, Name: claim},
	}}
}

func newConsumerPod(name, namespace, node, claim string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{NodeName: node, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}}}}, Status: corev1.PodStatus{Phase: phase}}
}

var _ = Describe("eviction progress reports", func() {
	It("keeps the status blocker list independent of the computed report", func() {
		rne := &v1alpha1.ReplicatedNodeEviction{}
		report := computeEvictionStatusReport(rne, evictionProgressReport{
			replicas: 1, volumes: 1, blocked: 1,
			blockedVolumes:   []v1alpha1.EvictionBlockedVolume{{Volume: "rv-a", Reason: v1alpha1.EvictionBlockReasonGuardBlocked, Message: "guard"}},
			blockedCondition: metav1.Condition{Type: v1alpha1.ReplicatedNodeEvictionCondBlockedType, Status: metav1.ConditionTrue, Reason: v1alpha1.ReplicatedNodeEvictionCondBlockedReasonGuardBlocked},
		}, metav1.NewTime(time.Unix(100, 0)))
		Expect(rne.Status).To(Equal(v1alpha1.ReplicatedNodeEvictionStatus{}))
		applyEvictionProgress(rne, report)
		rne.Status.BlockedVolumes[0].Message = "changed status"
		Expect(report.blockedVolumes[0].Message).To(Equal("guard"))
		report.blockedVolumes[0].Volume = "changed report"
		Expect(rne.Status.BlockedVolumes[0].Volume).To(Equal("rv-a"))
	})
})
