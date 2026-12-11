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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
)

var _ = Describe("Reconcile cancellation", func() {
	const node = "worker-2"
	var (
		rne *v1alpha1.ReplicatedNodeEviction
		cl  client.WithWatch
		rec *Reconciler
	)
	request := reconcile.Request{NamespacedName: client.ObjectKey{Name: node}}
	setup := func(objs ...client.Object) {
		GinkgoHelper()
		scheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, rne)...).
			WithStatusSubresource(&v1alpha1.ReplicatedNodeEviction{}, &v1alpha1.ReplicatedVolume{}, &v1alpha1.ReplicatedStoragePool{})
		cl = testhelpers.WithRVByEvictionMoveNodeNameIndex(testhelpers.WithRSPByEligibleNodeNameIndex(builder)).Build()
		rec = NewReconciler(cl)
	}
	BeforeEach(func() {
		rne = &v1alpha1.ReplicatedNodeEviction{
			ObjectMeta: metav1.ObjectMeta{Name: node, DeletionTimestamp: new(metav1.Now())},
			Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: node},
		}
		obju.AddFinalizer(rne, v1alpha1.RNEControllerFinalizer)
	})

	It("waits for every pool, clears only this node's markers, then verifies before releasing", func(ctx SpecContext) {
		move := v1alpha1.ReplicatedVolumeEvictionMove{ReplicaName: "rv-a-0", NodeName: node, ReplacementName: "rv-a-2"}
		other := v1alpha1.ReplicatedVolumeEvictionMove{ReplicaName: "rv-a-1", NodeName: "worker-3"}
		first := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{move, other}}}
		second := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-b"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
				{ReplicaName: "rv-b-0", NodeName: node}, {ReplicaName: "rv-b-1", NodeName: node},
			}}}
		clearPool := &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
			Status: v1alpha1.ReplicatedStoragePoolStatus{EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: node}}}}
		busyPool := &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-b"},
			Status: v1alpha1.ReplicatedStoragePoolStatus{EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{
				{NodeName: node, Evicting: true}, {NodeName: "worker-3", Evicting: true},
			}}}
		setup(first, second, clearPool, busyPool)
		patches := 0
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				Expect(obj).To(BeAssignableToTypeOf(&v1alpha1.ReplicatedVolume{}), "deleting RNE status must not be written")
				Expect(subresource).To(Equal("status"))
				data, err := patch.Data(obj)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(data)).To(ContainSubstring(`"resourceVersion":`))
				patches++
				return cl.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				data, err := patch.Data(obj)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(data)).To(ContainSubstring(`"resourceVersion":`))
				return cl.Patch(ctx, obj, patch, opts...)
			},
		})
		result, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(patches).To(BeZero())
		Expect(cl.Get(ctx, request.NamespacedName, rne)).To(Succeed())
		Expect(obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer)).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(first), first)).To(Succeed())
		Expect(first.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{move, other}))

		busyPool.Status.EligibleNodes[0].Evicting = false
		Expect(cl.Status().Update(ctx, busyPool)).To(Succeed())
		result, err = rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(patches).To(Equal(2))
		Expect(cl.Get(ctx, request.NamespacedName, rne)).To(Succeed())
		Expect(obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer)).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(first), first)).To(Succeed())
		Expect(first.Status.EvictionMoves).To(Equal([]v1alpha1.ReplicatedVolumeEvictionMove{other}))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(second), second)).To(Succeed())
		Expect(second.Status.EvictionMoves).To(BeEmpty())

		result, err = rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(patches).To(Equal(2))
		Expect(apierrors.IsNotFound(cl.Get(ctx, request.NamespacedName, rne))).To(BeTrue())
	})

	It("cancels a handoff outside every pool without waiting for an Evicting flag", func(ctx SpecContext) {
		rne.Status.Reason = v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{ReplicatedStoragePoolName: "pool-a"},
				EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node, ReplacementName: "rv-a-1"}},
			}}
		pool := &v1alpha1.ReplicatedStoragePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
			Status: v1alpha1.ReplicatedStoragePoolStatus{EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{{NodeName: "worker-3"}}}}
		setup(rv, pool)
		result, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
		Expect(rv.Status.EvictionMoves).To(BeEmpty())
		Expect(cl.Get(ctx, request.NamespacedName, rne)).To(Succeed())
		Expect(obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer)).To(BeTrue())
		result, err = rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(apierrors.IsNotFound(cl.Get(ctx, request.NamespacedName, rne))).To(BeTrue())
	})

	It("retries a conflicting volume status patch without releasing the finalizer", func(ctx SpecContext) {
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-0", NodeName: node}}}}
		setup(rv)
		conflict := apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumes"}, rv.Name, errors.New("concurrent status write"))
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			Expect(obj).To(BeAssignableToTypeOf(rv))
			return conflict
		}})
		result, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred(), "a conflict is an expected transient error")
		Expect(result.Requeue).To(BeTrue(), "a conflict must retry the cleanup") //nolint:staticcheck // SA1019: flow reports conflicts through Requeue
		Expect(cl.Get(ctx, request.NamespacedName, rne)).To(Succeed())
		Expect(obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer)).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
		Expect(rv.Status.EvictionMoves).To(HaveLen(1))
	})
	It("deletes a Completed request without patching any volume", func(ctx SpecContext) {
		rne.Status.Phase = v1alpha1.ReplicatedNodeEvictionPhaseCompleted
		rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-other"},
			Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-other-0", NodeName: "worker-3"}}}}
		setup(rv)
		volumePatches := 0
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, cl client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
				volumePatches++
			}
			Expect(obj).NotTo(BeAssignableToTypeOf(rne), "deleting request status must stay unchanged")
			return cl.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		}})
		result, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(volumePatches).To(BeZero())
		Expect(apierrors.IsNotFound(cl.Get(ctx, request.NamespacedName, rne))).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), rv)).To(Succeed())
		Expect(rv.Status.EvictionMoves).To(HaveLen(1))
	})

	It("leaves a deleting request without our finalizer untouched", func(ctx SpecContext) {
		obju.RemoveFinalizer(rne, v1alpha1.RNEControllerFinalizer)
		obju.AddFinalizer(rne, "example.com/other-controller")
		setup()
		rec.cl = interceptor.NewClient(cl, interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				Fail("a request without our finalizer needs no cleanup reads")
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				Fail("must preserve foreign finalizers")
				return nil
			},
			SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				Fail("must not write a deleting request's status")
				return nil
			},
		})
		result, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(cl.Get(ctx, request.NamespacedName, rne)).To(Succeed())
		Expect(rne.Finalizers).To(Equal([]string{"example.com/other-controller"}))
	})

})
