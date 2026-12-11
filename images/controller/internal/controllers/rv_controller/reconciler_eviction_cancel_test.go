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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

var _ = Describe("Root Reconcile after eviction cancellation", func() {
	DescribeTable("ignores stale Evicting without a live request", func(ctx SpecContext, deleting, marked bool) {
		f := newEvictionFixture(0, 0, 1)
		if marked {
			// A stale RV pass wrote this after the RNE finalizer's last check.
			f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		}
		rec := f.start()
		rne := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}}
		Expect(client.IgnoreNotFound(rec.cl.Delete(ctx, rne))).To(Succeed())
		if deleting {
			rne = &v1alpha1.ReplicatedNodeEviction{
				ObjectMeta: metav1.ObjectMeta{Name: "node-0"},
				Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-0"},
			}
			obju.AddFinalizer(rne, v1alpha1.RNEControllerFinalizer)
			Expect(rec.cl.Create(ctx, rne)).To(Succeed())
			Expect(rec.cl.Delete(ctx, rne)).To(Succeed())
			Expect(rec.cl.Get(ctx, client.ObjectKeyFromObject(rne), rne)).To(Succeed())
			Expect(rne.DeletionTimestamp.IsZero()).To(BeFalse())
		}
		for range 2 {
			updated, _ := f.run(ctx, rec)
			Expect(updated.Status.EvictionMoves).To(BeEmpty())
			Expect(updated.Status.EvictionBlockers).To(BeEmpty())
			Expect(updated.Status.Datamesh.Members).To(HaveLen(1))
			Expect(updated.Status.Datamesh.Members[0].Name).To(Equal("rv-1-0"))
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(1), "cancellation must not create a replacement")
			Expect(replicas.Items[0].DeletionTimestamp).To(BeNil(), "cancellation must not delete the evictee")
		}
	},
		Entry("clears a late marker after request deletion", false, true),
		Entry("clears a late marker while the request is deleting", true, true),
		Entry("does not start a move after request deletion", false, false),
		Entry("does not start a move while the request is deleting", true, false),
	)

	It("resumes a recreated request while the pool still has the old Evicting flag", func(ctx SpecContext) {
		f := newEvictionFixture(0, 0, 1)
		rec := f.start()
		rne := &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}, Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-0"}}
		// A request can disappear before its controller has installed the finalizer.
		Expect(rec.cl.Delete(ctx, rne)).To(Succeed())
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(rec.cl.Create(ctx, rne)).To(Succeed())
		// No RSP change is needed: Evicting was already true before recreation.
		Expect(mapRNEToRVs(rec.cl)(ctx, rne)).To(ContainElement(RequestFor(f.rv)))
		updated, _ = f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}))
	})

	It("clears only the cancelled node's move and reads requests once per pass", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 4)
		f.rsp.Status.EligibleNodes[1].Evicting = true
		f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:2]
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-2"},
			{ReplicaName: "rv-1-1", NodeName: "node-1", ReplacementName: "rv-1-3"},
		}
		for _, i := range []int{2, 3} {
			f.rvrs[i].Spec.NodeName = ""
			f.rvrs[i].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
		}
		rec := f.start()
		Expect(rec.cl.Delete(ctx, &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}})).To(Succeed())
		reads := 0
		rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.ReplicatedNodeEvictionList); ok {
					reads++
				}
				return cl.List(ctx, list, opts...)
			},
		})
		for pass := range 2 {
			updated, _ := f.run(ctx, rec)
			Expect(reads).To(Equal(pass + 1))
			Expect(updated.Status.EvictionMoves).To(Equal(f.rv.Status.EvictionMoves[1:]))
			var replicas v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
			Expect(replicas.Items).To(HaveLen(4))
			for _, replica := range replicas.Items {
				Expect(replica.DeletionTimestamp).To(BeNil(), replica.Name)
			}
		}
	})

	It("keeps markers intact when requests cannot be read", func(ctx SpecContext) {
		f := newEvictionFixture(0, 0, 1)
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0"}}
		rec := f.start()
		readErr := errors.New("RNE cache read failed")
		rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.ReplicatedNodeEvictionList); ok {
					return readErr
				}
				return cl.List(ctx, list, opts...)
			},
		})
		_, err := rec.Reconcile(ctx, RequestFor(f.rv))
		Expect(err).To(MatchError(ContainSubstring(readErr.Error())))
		updated, err := rec.getRV(ctx, f.rv.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Status).To(Equal(f.rv.Status))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(1))
		Expect(replicas.Items[0].DeletionTimestamp).To(BeNil())
	})

	It("trims a joined replacement as ordinary P5 surplus without restarting the move", func(ctx SpecContext) {
		f := newEvictionFixture(0, 0, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		condition := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonSatisfyEligibleNodes))
		var replicas v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
		Expect(replicas.Items).To(HaveLen(2))
		var deleting []string
		for _, replica := range replicas.Items {
			if replica.DeletionTimestamp != nil {
				deleting = append(deleting, replica.Name)
			}
		}
		Expect(deleting).To(HaveLen(1))
		Expect(deleting[0]).To(BeElementOf("rv-1-0", "rv-1-1"))
		layout := obju.GetStatusCondition(updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(layout).NotTo(BeNil())
		Expect(layout.Status).To(Equal(metav1.ConditionFalse))
		Expect(layout.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(layout.Message).To(ContainSubstring(deleting[0]))
		Expect(layout.Message).To(ContainSubstring("have 2D, want 1D"))
	})

	// rv-1-1 is the unjoined replacement of a move off node-0; node-0 has no RNE.
	DescribeTable("deletes an unjoined replacement of a cancelled move", func(ctx SpecContext, setup func(*evacuationFixture), afterStart func(context.Context, *Reconciler), wantDeleting []string) {
		f := newEvictionFixture(0, 0, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rv.Status.Datamesh.Quorum = 1
		unjoinEvictionReplacement(&f, 1, "node-0")
		if setup != nil {
			setup(&f)
		}
		rec := f.start()
		if afterStart != nil {
			afterStart(ctx, rec)
		}
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(BeEmpty())
		Expect(deletingReplicaNames(ctx, rec, 2)).To(Equal(wantDeleting), "cancellation must not create another replica")
		Expect(updated.Status.Datamesh.Members[0].Name).To(Equal("rv-1-0"))
	},
		Entry("without a node", nil, nil, []string{"rv-1-1"}),
		Entry("placed but not a member", func(f *evacuationFixture) { f.rvrs[1].Spec.NodeName = "node-1" }, nil, []string{"rv-1-1"}),
		Entry("whose marker the RNE finalizer has not cleared yet", func(f *evacuationFixture) {
			f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-0", NodeName: "node-0", ReplacementName: "rv-1-1"}}
		}, func(ctx context.Context, rec *Reconciler) {
			Expect(rec.cl.Delete(ctx, &v1alpha1.ReplicatedNodeEviction{ObjectMeta: metav1.ObjectMeta{Name: "node-0"}})).To(Succeed())
		}, []string{"rv-1-1"}),
		Entry("while the request is deleting", nil, func(ctx context.Context, rec *Reconciler) {
			rne := &v1alpha1.ReplicatedNodeEviction{
				ObjectMeta: metav1.ObjectMeta{Name: "node-0", Finalizers: []string{v1alpha1.RNEControllerFinalizer}},
				Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-0"},
			}
			Expect(rec.cl.Create(ctx, rne)).To(Succeed())
			Expect(rec.cl.Delete(ctx, rne)).To(Succeed())
		}, []string{"rv-1-1"}),
		Entry("but keeps it while the request is live", nil, func(ctx context.Context, rec *Reconciler) {
			Expect(rec.cl.Create(ctx, &v1alpha1.ReplicatedNodeEviction{
				ObjectMeta: metav1.ObjectMeta{Name: "node-0"}, Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-0"},
			})).To(Succeed())
		}, nil),
		Entry("but keeps an unannotated creation", func(f *evacuationFixture) {
			obju.RemoveAnnotation(f.rvrs[1], v1alpha1.EvictionReplacementNodeAnnotationKey)
		}, nil, nil),
		Entry("but keeps a replacement that is already a member", func(f *evacuationFixture) {
			// The vestibule of an add-diskful plan: a member, though not counted as Diskful.
			f.rv.Status.Datamesh.Members = append(f.rv.Status.Datamesh.Members, v1alpha1.DatameshMember{
				Name: "rv-1-1", NodeName: "node-1", Type: v1alpha1.DatameshMemberTypeAccess,
			})
			f.rvrs[1].Spec.NodeName = "node-1"
		}, nil, nil),
	)

	It("keeps a cancelled replacement adopted by a live move off another node", func(ctx SpecContext) {
		f := newEvictionFixture(0, 1, 3)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rsp.Status.EligibleNodes[1].Evicting = true
		unjoinEvictionReplacement(&f, 2, "node-0")
		f.rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-1", NodeName: "node-1"}}
		rec := f.start()
		updated, _ := f.run(ctx, rec)
		Expect(updated.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-1-1", NodeName: "node-1", ReplacementName: "rv-1-2"}}))
		var replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-2"}, &replacement)).To(Succeed())
		Expect(replacement.DeletionTimestamp).To(BeNil())
	})

	It("deletes an unjoined tie-breaker replacement of a cancelled move", func(ctx SpecContext) {
		f := newEvictionFixtureWithTieBreakers(1, 0, 2, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		unjoinEvictionReplacement(&f, 3, "node-2")
		rec := f.start()
		f.run(ctx, rec)
		Expect(deletingReplicaNames(ctx, rec, 4)).To(Equal([]string{"rv-1-3"}))
	})

	It("trims a joined replacement that is still synchronizing instead of the original copy", func(ctx SpecContext) {
		f := newEvictionFixture(0, 0, 2)
		f.rsp.Status.EligibleNodes[0].Evicting = false
		f.rvrs[1].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		obju.SetAnnotation(f.rvrs[1], v1alpha1.EvictionReplacementNodeAnnotationKey, "node-0")
		rec := f.start()
		f.run(ctx, rec)
		var original, replacement v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-0"}, &original)).To(Succeed())
		Expect(original.DeletionTimestamp).To(BeNil())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1-1"}, &replacement)).To(Succeed())
		Expect(replacement.DeletionTimestamp).NotTo(BeNil())
	})
})

// unjoinEvictionReplacement turns the last fixture replica i into an unplaced replacement
// of a move off node that has not joined the datamesh.
func unjoinEvictionReplacement(f *evacuationFixture, i int, node string) {
	f.rv.Status.Datamesh.Members = f.rv.Status.Datamesh.Members[:i]
	f.rvrs[i].Spec.NodeName = ""
	f.rvrs[i].Status = v1alpha1.ReplicatedVolumeReplicaStatus{}
	obju.SetAnnotation(f.rvrs[i], v1alpha1.EvictionReplacementNodeAnnotationKey, node)
}

// deletingReplicaNames expects exactly count replicas and returns the names of the deleting ones.
func deletingReplicaNames(ctx context.Context, rec *Reconciler, count int) []string {
	GinkgoHelper()
	var replicas v1alpha1.ReplicatedVolumeReplicaList
	Expect(rec.cl.List(ctx, &replicas)).To(Succeed())
	Expect(replicas.Items).To(HaveLen(count))
	var names []string
	for _, replica := range replicas.Items {
		if replica.DeletionTimestamp != nil {
			names = append(names, replica.Name)
		}
	}
	return names
}
