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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/controllers/rv_controller/datamesh"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/idset"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/metrics"
)

func TestRvControllerReconciler(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "rv_controller Reconciler Suite")
}

var _ = BeforeSuite(func() {
	datamesh.BuildRegistry()
})

func RequestFor(object client.Object) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(object)}
}

func Requeue() OmegaMatcher {
	return Not(Equal(reconcile.Result{}))
}

// newClientBuilder creates a fake.ClientBuilder with required indexes.
func newClientBuilder(scheme *runtime.Scheme) *fake.ClientBuilder {
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	b = testhelpers.WithRVAByReplicatedVolumeNameIndex(b)
	b = testhelpers.WithRVRByReplicatedVolumeNameIndex(b)
	b = testhelpers.WithRVByReplicatedStorageClassNameIndex(b)
	b = testhelpers.WithRVByEvictionMoveNodeNameIndex(b)
	b = testhelpers.WithRVRByNodeNameIndex(b)
	return b
}

// newTestRSP creates a minimal ReplicatedStoragePool for tests.
func newTestRSP(name string) *v1alpha1.ReplicatedStoragePool {
	return &v1alpha1.ReplicatedStoragePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReplicatedStoragePoolSpec{
			Type:               v1alpha1.ReplicatedStoragePoolTypeLVM,
			SystemNetworkNames: []string{"Internal"},
			LVMVolumeGroups:    []v1alpha1.ReplicatedStoragePoolLVMVolumeGroups{{Name: "lvg-1"}},
		},
	}
}

// newRSCWithConfiguration creates a RSC with valid configuration for tests.
func newRSCWithConfiguration(name string) *v1alpha1.ReplicatedStorageClass {
	return &v1alpha1.ReplicatedStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Status: v1alpha1.ReplicatedStorageClassStatus{
			ConfigurationGeneration: 1,
			Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
				Topology:           v1alpha1.TopologyIgnored,
				FailuresToTolerate: 0, GuaranteedMinimumDataRedundancy: 0,
				VolumeAccess:              v1alpha1.VolumeAccessLocal,
				ReplicatedStoragePoolName: "test-pool",
			},
		},
	}
}

var _ = Describe("Reconciler", func() {
	var (
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	Describe("Reconcile", func() {
		It("returns no error when ReplicatedVolume does not exist", func(ctx SpecContext) {
			cl := newClientBuilder(scheme).Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(&v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "non-existent"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).ToNot(Requeue())
		})

		It("adds finalizer and label to new RV", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(obju.HasLabelValue(&updated, v1alpha1.ReplicatedStorageClassLabelKey, "rsc-1")).To(BeTrue())
		})

		It("is idempotent when finalizer and label already set", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			// Reconcile multiple times — the RV enters formation (DatameshRevision=0),
			// so a RequeueAfter for the formation timeout is expected.
			for i := 0; i < 3; i++ {
				_, err := rec.Reconcile(ctx, RequestFor(rv))
				Expect(err).NotTo(HaveOccurred())
			}

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(obju.HasLabelValue(&updated, v1alpha1.ReplicatedStorageClassLabelKey, "rsc-1")).To(BeTrue())
		})

		It("removes finalizer when RV is being deleted and has no children", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).ToNot(Requeue())

			// When finalizer is removed from an object with DeletionTimestamp,
			// the fake client automatically deletes the object.
			var updated v1alpha1.ReplicatedVolume
			err = cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound after finalizer removal")
		})

		It("removes finalizer when RV is being deleted with RVAs but no RVRs", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")

			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rva, rsc).
				WithStatusSubresource(rv, rva, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).ToNot(Requeue())

			// RV finalizer should be removed — RVAs do not block RV deletion.
			var updated v1alpha1.ReplicatedVolume
			err = cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "RV should be finalized (no RVRs)")

			// RVA should have deletion conditions set.
			var updatedRVA v1alpha1.ReplicatedVolumeAttachment
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rva), &updatedRVA)).To(Succeed())
			cond := obju.GetStatusCondition(&updatedRVA, v1alpha1.ReplicatedVolumeAttachmentCondAttachedType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonWaitingForReplicatedVolume))
		})

		It("keeps finalizer when RV is being deleted but has RVRs", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")

			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rsc).
				WithStatusSubresource(rv, rvr, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).ToNot(Requeue())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
		})

		It("keeps finalizer when RV is being deleted but has both RVAs and RVRs", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")

			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rva, rvr, rsc).
				WithStatusSubresource(rv, rva, rvr, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).ToNot(Requeue())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
		})
	})

	Describe("Error handling", func() {
		It("returns error when Get fails", func(ctx SpecContext) {
			testError := errors.New("get failed")
			cl := newClientBuilder(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
							return testError
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: "rv-1"}})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, testError)).To(BeTrue())
		})

		It("returns error when listing RVAs fails", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			testError := errors.New("list RVAs failed")
			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*v1alpha1.ReplicatedVolumeAttachmentList); ok {
							return testError
						}
						return cl.List(ctx, list, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, testError)).To(BeTrue())
		})

		It("returns error when listing RVRs fails", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			testError := errors.New("list RVRs failed")
			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*v1alpha1.ReplicatedVolumeReplicaList); ok {
							return testError
						}
						return cl.List(ctx, list, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, testError)).To(BeTrue())
		})

		It("returns error when Patch fails", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			testError := errors.New("patch failed")
			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
							return testError
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, testError)).To(BeTrue())
		})
	})

	Describe("Label updates", func() {
		It("updates label when storage class name changes", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("new-rsc")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "old-rsc",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "new-rsc",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasLabelValue(&updated, v1alpha1.ReplicatedStorageClassLabelKey, "new-rsc")).To(BeTrue())
		})
	})

	Describe("Configuration initialization", func() {
		It("initializes configuration from RSC and sets ConfigurationReady to Ready", func(ctx SpecContext) {
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 5},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
				},
			}
			rsp := newTestRSP("pool-1")
			rsp.Spec.Zones = []string{"zone-a", "zone-b", "zone-c"} // 3 zones for FTT=1,GMDR=1.

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.Configuration).NotTo(BeNil())
			Expect(updated.Status.Configuration.Topology).To(Equal(v1alpha1.TopologyTransZonal))
			Expect(updated.Status.Configuration.FailuresToTolerate).To(Equal(byte(1)))
			Expect(updated.Status.Configuration.GuaranteedMinimumDataRedundancy).To(Equal(byte(1)))
			Expect(updated.Status.Configuration.VolumeAccess).To(Equal(v1alpha1.VolumeAccessPreferablyLocal))
			Expect(updated.Status.Configuration.ReplicatedStoragePoolName).To(Equal("pool-1"))
			Expect(updated.Status.ConfigurationGeneration).To(Equal(int64(5)))

			// Check ConfigurationReady condition.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonReady))
		})

		It("sets WaitingForStorageClass condition when RSC has no configuration", func(ctx SpecContext) {
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1"},
				Status:     v1alpha1.ReplicatedStorageClassStatus{},
			}

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// Check ConfigurationReady condition.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonWaitingForStorageClass))
			Expect(cond.Message).To(ContainSubstring("configuration not ready"))
		})

		It("sets WaitingForStorageClass condition when RSC does not exist", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// Check ConfigurationReady condition.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonWaitingForStorageClass))
			Expect(cond.Message).To(ContainSubstring("not found"))
		})

		It("updates configuration when RSC generation changes (normal operation)", func(ctx SpecContext) {
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 10},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 10,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 0,
						VolumeAccess:              v1alpha1.VolumeAccessAny,
						ReplicatedStoragePoolName: "new-pool",
					},
				},
			}
			rspOld := newTestRSP("old-pool")
			rspNew := newTestRSP("new-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision:        1, // Normal operation.
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "old-pool",
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rspOld, rspNew).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			// Configuration should be updated from RSC.
			Expect(updated.Status.Configuration).NotTo(BeNil())
			Expect(updated.Status.Configuration.Topology).To(Equal(v1alpha1.TopologyZonal))
			Expect(updated.Status.Configuration.ReplicatedStoragePoolName).To(Equal("new-pool"))
			Expect(updated.Status.ConfigurationGeneration).To(Equal(int64(10)))

			// ConfigurationReady should be Ready.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonReady))
		})

		It("sets Ready condition when generation matches RSC (normal operation)", func(ctx SpecContext) {
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 5},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
				},
			}
			rsp := newTestRSP("pool-1")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision:        1, // Normal operation.
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// Check ConfigurationReady condition - should be Ready.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonReady))
		})

		It("sets Ready=True and Resilient=True on a healthy post-formation RV", func(ctx SpecContext) {
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 5},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
				},
			}
			rsp := newTestRSP("pool-1")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision:        1, // Normal operation.
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rv-1-0", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1"},
							{Name: "rv-1-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-2"},
							{Name: "rv-1-2", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-3"},
						},
						Quorum:                  2,
						QuorumMinimumRedundancy: 2,
						SystemNetworkNames:      []string{"Internal"},
					},
					BaselineGuaranteedMinimumDataRedundancy: 1,
				},
			}

			rvr0 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-0",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
					Quorum:           ptr.To(true),
					BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
						State: v1alpha1.DiskStateUpToDate,
					},
				},
			}
			rvr1 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-2",
					LVMVolumeGroupName:   "lvg-2",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
					Quorum:           ptr.To(true),
					BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
						State: v1alpha1.DiskStateUpToDate,
					},
				},
			}
			rvr2 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1-2",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-3",
					LVMVolumeGroupName:   "lvg-3",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					DatameshRevision: 1,
					Quorum:           ptr.To(true),
					BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
						State: v1alpha1.DiskStateUpToDate,
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rv, rsc, rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			readyCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondReadyType)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(readyCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondReadyReasonReady))
			Expect(readyCond.ObservedGeneration).To(Equal(updated.Generation))

			resilientCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondResilientType)
			Expect(resilientCond).NotTo(BeNil())
			Expect(resilientCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(resilientCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondResilientReasonResilient))
			Expect(resilientCond.ObservedGeneration).To(Equal(updated.Generation))
		})

		It("returns error when getRSC fails", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			testError := errors.New("get RSC failed")
			cl := newClientBuilder(scheme).
				WithObjects(rv).
				WithStatusSubresource(rv).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedStorageClass); ok {
							return testError
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, testError)).To(BeTrue())
		})

	})

	Describe("Configuration initialization (Manual mode)", func() {
		It("initializes configuration from ManualConfiguration and sets ConfigurationReady to Ready", func(ctx SpecContext) {
			rsp := newTestRSP("manual-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:              resource.MustParse("10Gi"),
					ConfigurationMode: v1alpha1.ReplicatedVolumeConfigurationModeManual,
					ManualConfiguration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                        v1alpha1.TopologyIgnored,
						FailuresToTolerate:              1,
						GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:                    v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName:       "manual-pool",
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.Configuration).NotTo(BeNil())
			Expect(updated.Status.Configuration.Topology).To(Equal(v1alpha1.TopologyIgnored))
			Expect(updated.Status.Configuration.FailuresToTolerate).To(Equal(byte(1)))
			Expect(updated.Status.Configuration.GuaranteedMinimumDataRedundancy).To(Equal(byte(1)))
			Expect(updated.Status.Configuration.ReplicatedStoragePoolName).To(Equal("manual-pool"))
			Expect(updated.Status.ConfigurationGeneration).To(Equal(int64(0))) // Manual mode: no RSC generation tracking.

			// ConfigurationReady should be True.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonReady))

			// RSC label should NOT be set (Manual mode).
			Expect(obju.HasLabel(&updated, v1alpha1.ReplicatedStorageClassLabelKey)).To(BeFalse())
		})

		It("sets InvalidConfiguration when TransZonal zone count is wrong", func(ctx SpecContext) {
			rsp := &v1alpha1.ReplicatedStoragePool{
				ObjectMeta: metav1.ObjectMeta{Name: "manual-pool"},
				Spec: v1alpha1.ReplicatedStoragePoolSpec{
					Type:               v1alpha1.ReplicatedStoragePoolTypeLVM,
					SystemNetworkNames: []string{"Internal"},
					LVMVolumeGroups:    []v1alpha1.ReplicatedStoragePoolLVMVolumeGroups{{Name: "lvg-1"}},
					Zones:              []string{"zone-a", "zone-b"}, // 2 zones.
				},
			}

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:              resource.MustParse("10Gi"),
					ConfigurationMode: v1alpha1.ReplicatedVolumeConfigurationModeManual,
					ManualConfiguration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                        v1alpha1.TopologyTransZonal,
						FailuresToTolerate:              1,
						GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:                    v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName:       "manual-pool",
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// Configuration should NOT be set (zone validation failed).
			Expect(updated.Status.Configuration).To(BeNil())

			// ConfigurationReady should report InvalidConfiguration.
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonInvalidConfiguration))
		})

		It("removes RSC label when switching from Auto to Manual mode", func(ctx SpecContext) {
			rsp := newTestRSP("manual-pool")
			rspOld := newTestRSP("auto-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 2,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "old-rsc"},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:              resource.MustParse("10Gi"),
					ConfigurationMode: v1alpha1.ReplicatedVolumeConfigurationModeManual,
					ManualConfiguration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                        v1alpha1.TopologyIgnored,
						FailuresToTolerate:              0,
						GuaranteedMinimumDataRedundancy: 0,
						VolumeAccess:                    v1alpha1.VolumeAccessLocal,
						ReplicatedStoragePoolName:       "manual-pool",
					},
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision:        1,
					ConfigurationGeneration: 1, // Old RSC generation.
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                        v1alpha1.TopologyIgnored,
						FailuresToTolerate:              0,
						GuaranteedMinimumDataRedundancy: 0,
						VolumeAccess:                    v1alpha1.VolumeAccessLocal,
						ReplicatedStoragePoolName:       "auto-pool",
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsp, rspOld).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// RSC label should be removed (Manual mode).
			Expect(obju.HasLabel(&updated, v1alpha1.ReplicatedStorageClassLabelKey)).To(BeFalse())

			// Configuration should be updated from ManualConfiguration.
			Expect(updated.Status.Configuration.ReplicatedStoragePoolName).To(Equal("manual-pool"))
			Expect(updated.Status.ConfigurationGeneration).To(Equal(int64(0))) // Manual mode: no RSC generation tracking.
		})
	})

	Describe("Deletion", func() {
		It("does not delete RV if there are attached members", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision: 1,
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Attached: true}, // Attached member.
						},
					},
				},
			}

			// Need actual RVR object to keep the finalizer in reconcileMetadata.
			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rsc, rsp).
				WithStatusSubresource(rv, rvr, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// RV should still exist with finalizer (not deleted due to attached member).
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())

			// RVR should NOT be deleted (still has finalizer).
			var updatedRVR v1alpha1.ReplicatedVolumeReplica
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)).To(Succeed())
			Expect(obju.HasFinalizer(&updatedRVR, v1alpha1.RVControllerFinalizer)).To(BeTrue())
		})

		It("deletes RVRs and clears members when RV is being deleted with no attached members", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Attached: false},
							{Name: "rvr-2", Attached: false},
						},
					},
				},
			}

			rvr1 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rvr2 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-2",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-2",
					LVMVolumeGroupName:   "lvg-2",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr1, rvr2).
				WithStatusSubresource(rv, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// RVRs should have finalizers removed and be deleted.
			var updatedRVR1 v1alpha1.ReplicatedVolumeReplica
			err = cl.Get(ctx, client.ObjectKeyFromObject(rvr1), &updatedRVR1)
			Expect(apierrors.IsNotFound(err) || updatedRVR1.DeletionTimestamp != nil).To(BeTrue(),
				"RVR should be deleted or have DeletionTimestamp")

			var updatedRVR2 v1alpha1.ReplicatedVolumeReplica
			err = cl.Get(ctx, client.ObjectKeyFromObject(rvr2), &updatedRVR2)
			Expect(apierrors.IsNotFound(err) || updatedRVR2.DeletionTimestamp != nil).To(BeTrue(),
				"RVR should be deleted or have DeletionTimestamp")

			// RV datamesh members should be cleared.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.Datamesh.Members).To(BeEmpty())
		})

		It("updates RVA conditions when RV is being deleted", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status: metav1.ConditionTrue,
							Reason: v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonAttached,
						},
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondReadyType,
							Status: metav1.ConditionTrue,
							Reason: v1alpha1.ReplicatedVolumeAttachmentCondReadyReasonReady,
						},
						{
							Type:   v1alpha1.ReplicatedVolumeAttachmentCondReplicaReadyType,
							Status: metav1.ConditionTrue,
							Reason: "Ready",
						},
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rva).
				WithStatusSubresource(rv, rva).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// RVA should have updated conditions.
			var updated v1alpha1.ReplicatedVolumeAttachment
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rva), &updated)).To(Succeed())

			// Should have exactly 2 conditions.
			Expect(updated.Status.Conditions).To(HaveLen(2))

			// Attached condition should be False with WaitingForReplicatedVolume.
			attachedCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeAttachmentCondAttachedType)
			Expect(attachedCond).NotTo(BeNil())
			Expect(attachedCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(attachedCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonWaitingForReplicatedVolume))

			// Ready condition should be False with NotAttached.
			readyCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeAttachmentCondReadyType)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeAttachmentCondReadyReasonNotAttached))

			// Phase should be Pending (RVA is not deleting, RV is deleting → waiting conditions).
			Expect(updated.Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeAttachmentPhasePending))
			Expect(updated.Status.Message).To(ContainSubstring("deleted"))
		})

		It("does not process deletion if RV has other finalizers", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers: []string{
						v1alpha1.RVControllerFinalizer,
						"other-controller/finalizer", // Another finalizer.
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Attached: false},
						},
					},
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rsc, rsp).
				WithStatusSubresource(rv, rvr, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// RVR should NOT be deleted (still has finalizer).
			var updatedRVR v1alpha1.ReplicatedVolumeReplica
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)).To(Succeed())
			Expect(obju.HasFinalizer(&updatedRVR, v1alpha1.RVControllerFinalizer)).To(BeTrue())

			// Datamesh members should NOT be cleared.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.Datamesh.Members).NotTo(BeEmpty())
		})

		It("sets Ready=False/Terminating and preserves Resilient when RV is being deleted", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					Generation:        1,
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision: 1, // Formed volume; no attached members below, so rvShouldNotExist is true.
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Attached: false},
							{Name: "rvr-2", Attached: false},
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:   v1alpha1.ReplicatedVolumeCondResilientType,
							Status: metav1.ConditionTrue,
							Reason: v1alpha1.ReplicatedVolumeCondResilientReasonResilient,
						},
					},
				},
			}

			rvr1 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rvr2 := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-2",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-2",
					LVMVolumeGroupName:   "lvg-2",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr1, rvr2).
				WithStatusSubresource(rv, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			readyCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondReadyType)
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondReadyReasonTerminating))
			Expect(readyCond.ObservedGeneration).To(Equal(updated.Generation))

			// Resilient is left untouched on the deletion path (last known value preserved).
			resilientCond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondResilientType)
			Expect(resilientCond).NotTo(BeNil())
			Expect(resilientCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(resilientCond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondResilientReasonResilient))
		})
	})

	Describe("Maintenance", func() {
		It("takes no action on a paused volume", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// No finalizer, no configuration derived from the storage class.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeFalse())
			Expect(updated.Status.Configuration).To(BeNil())

			// The replica is untouched: not deleted, no finalizer added.
			var rvrList v1alpha1.ReplicatedVolumeReplicaList
			Expect(cl.List(ctx, &rvrList)).To(Succeed())
			Expect(rvrList.Items).To(HaveLen(1))
			Expect(obju.HasFinalizer(&rvrList.Items[0], v1alpha1.RVControllerFinalizer)).To(BeFalse())
		})

		It("takes those same actions on the same volume when it is not paused", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(updated.Status.Configuration).NotTo(BeNil())
		})

		It("keeps publishing the data-plane conditions while paused", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision: 1,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                  v1alpha1.TopologyIgnored,
						VolumeAccess:              v1alpha1.VolumeAccessLocal,
						ReplicatedStoragePoolName: "test-pool",
					},
					EffectiveLayout: v1alpha1.ReplicatedVolumeEffectiveLayout{
						FailuresToTolerate:              ptr.To(int8(0)),
						GuaranteedMinimumDataRedundancy: ptr.To(int8(0)),
					},
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1", Attached: true},
						},
					},
					// Stale: the replica below reports a failed attachment.
					Conditions: []metav1.Condition{
						{
							Type:               v1alpha1.ReplicatedVolumeCondAttachedReadyType,
							Status:             metav1.ConditionTrue,
							Reason:             v1alpha1.ReplicatedVolumeCondAttachedReadyReasonAttachedReady,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Conditions: []metav1.Condition{
						{
							Type:               v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
							Status:             metav1.ConditionFalse,
							Reason:             v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonAttachmentFailed,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rva, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr, rva).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// The observational layer survived the gate and was persisted.
			attachedReady := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondAttachedReadyType)
			Expect(attachedReady).NotTo(BeNil())
			Expect(attachedReady.Status).To(Equal(metav1.ConditionFalse))
			Expect(attachedReady.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondAttachedReadyReasonAttachmentFailed))

			ready := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondReadyType)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondReadyReasonAttachmentNotReady))

			// The authoritative status froze: no layout, configuration or membership verdict.
			Expect(updated.Status.Datamesh.Members).To(HaveLen(1))
			Expect(updated.Status.MembershipLayout).To(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)).To(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfiguredType)).To(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)).To(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondScheduledType)).To(BeNil())
		})

		It("writes those same authoritative status fields on the same volume when it is not paused", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision: 1,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:                  v1alpha1.TopologyIgnored,
						VolumeAccess:              v1alpha1.VolumeAccessLocal,
						ReplicatedStoragePoolName: "test-pool",
					},
					EffectiveLayout: v1alpha1.ReplicatedVolumeEffectiveLayout{
						FailuresToTolerate:              ptr.To(int8(0)),
						GuaranteedMinimumDataRedundancy: ptr.To(int8(0)),
					},
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1", Attached: true},
						},
					},
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Conditions: []metav1.Condition{
						{
							Type:               v1alpha1.ReplicatedVolumeReplicaCondAttachedType,
							Status:             metav1.ConditionFalse,
							Reason:             v1alpha1.ReplicatedVolumeReplicaCondAttachedReasonAttachmentFailed,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rva, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr, rva).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())

			// Exactly the fields the paused twin above proved frozen.
			Expect(updated.Status.MembershipLayout).NotTo(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)).NotTo(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfiguredType)).NotTo(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType)).NotTo(BeNil())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondScheduledType)).NotTo(BeNil())
		})

		It("reports the pause through the UnderMaintenance condition and removes it when the field is cleared", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondUnderMaintenanceType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondUnderMaintenanceReasonNoResourceReconciliation))

			// Clearing the field is the only step needed to end maintenance.
			updated.Spec.Maintenance = ""
			Expect(cl.Update(ctx, &updated)).To(Succeed())

			_, err = rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondUnderMaintenanceType)).To(BeNil())
		})

		It("resumes the frozen steps after the field is cleared", func(ctx SpecContext) {
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.Configuration).To(BeNil())

			updated.Spec.Maintenance = ""
			Expect(cl.Update(ctx, &updated)).To(Succeed())

			_, err = rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(updated.Status.Configuration).NotTo(BeNil())
		})

		It("does not progress deletion of a paused volume", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1"},
						},
					},
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:               v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status:             metav1.ConditionTrue,
							Reason:             v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonAttached,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rva, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr, rva).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// The volume keeps our finalizer and stays Terminating.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(updated.Status.Datamesh.Members).To(HaveLen(1))

			// The replica is not force-deleted.
			var updatedRVR v1alpha1.ReplicatedVolumeReplica
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)).To(Succeed())
			Expect(updatedRVR.DeletionTimestamp).To(BeNil())
			Expect(obju.HasFinalizer(&updatedRVR, v1alpha1.RVControllerFinalizer)).To(BeTrue())

			// The attachment is untouched too: no finalizer added, conditions not rewritten.
			var updatedRVA v1alpha1.ReplicatedVolumeAttachment
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rva), &updatedRVA)).To(Succeed())
			Expect(obju.HasFinalizer(&updatedRVA, v1alpha1.RVControllerFinalizer)).To(BeFalse())
			attached := obju.GetStatusCondition(&updatedRVA, v1alpha1.ReplicatedVolumeAttachmentCondAttachedType)
			Expect(attached).NotTo(BeNil())
			Expect(attached.Reason).To(Equal(v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonAttached))
		})

		It("progresses deletion of the same volume when it is not paused", func(ctx SpecContext) {
			now := metav1.Now()
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "rv-1",
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1"},
						},
					},
				},
			}

			rvr := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rvr-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			rva := &v1alpha1.ReplicatedVolumeAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
					ReplicatedVolumeName: "rv-1",
					NodeName:             "node-1",
				},
				Status: v1alpha1.ReplicatedVolumeAttachmentStatus{
					Conditions: []metav1.Condition{
						{
							Type:               v1alpha1.ReplicatedVolumeAttachmentCondAttachedType,
							Status:             metav1.ConditionTrue,
							Reason:             v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonAttached,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rvr, rva, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(rv, rvr, rva).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updatedRVR v1alpha1.ReplicatedVolumeReplica
			err = cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)
			Expect(apierrors.IsNotFound(err) || updatedRVR.DeletionTimestamp != nil).To(BeTrue(),
				"RVR should be deleted or have DeletionTimestamp")

			// Exactly what the paused twin above proved untouched.
			var updatedRVA v1alpha1.ReplicatedVolumeAttachment
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rva), &updatedRVA)).To(Succeed())
			Expect(obju.HasFinalizer(&updatedRVA, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			attached := obju.GetStatusCondition(&updatedRVA, v1alpha1.ReplicatedVolumeAttachmentCondAttachedType)
			Expect(attached).NotTo(BeNil())
			Expect(attached.Reason).To(Equal(v1alpha1.ReplicatedVolumeAttachmentCondAttachedReasonWaitingForReplicatedVolume))
		})

		It("leaves another volume reconciling normally", func(ctx SpecContext) {
			paused := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
					Maintenance:                v1alpha1.MaintenanceModeNoResourceReconciliation,
				},
			}

			other := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-2"},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(paused, other, newRSCWithConfiguration("rsc-1"), newTestRSP("test-pool")).
				WithStatusSubresource(paused, other).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(paused))
			Expect(err).NotTo(HaveOccurred())
			_, err = rec.Reconcile(ctx, RequestFor(other))
			Expect(err).NotTo(HaveOccurred())

			var updatedPaused v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(paused), &updatedPaused)).To(Succeed())
			Expect(updatedPaused.Status.Configuration).To(BeNil())

			var updatedOther v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(other), &updatedOther)).To(Succeed())
			Expect(obju.HasFinalizer(&updatedOther, v1alpha1.RVControllerFinalizer)).To(BeTrue())
			Expect(updatedOther.Status.Configuration).NotTo(BeNil())
		})
	})

	Describe("Formation", func() {
		It("returns error for invalid formation step", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					ConfigurationGeneration:         1,
					ConfigurationObservedGeneration: 1,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 0, GuaranteedMinimumDataRedundancy: 0,
						VolumeAccess: v1alpha1.VolumeAccessLocal, ReplicatedStoragePoolName: "test-pool",
					},
					DatameshRevision: 1,
					DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
						// All 3 steps completed — isFormationInProgress returns stepIdx=0
						// which maps to Preconfigure. Formation will proceed normally.
						// To test invalid step, we'd need a step index >= formationStepCount,
						// which can't happen through isFormationInProgress.
						// Instead, add a 4th step as Active to trigger stepIdx=3 (invalid).
						{
							Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeFormation,
							Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
								{Name: "Preconfigure", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusCompleted, StartedAt: ptr.To(metav1.Now()), CompletedAt: ptr.To(metav1.Now())},
								{Name: "Establish connectivity", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusCompleted, StartedAt: ptr.To(metav1.Now()), CompletedAt: ptr.To(metav1.Now())},
								{Name: "Bootstrap data", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusCompleted, StartedAt: ptr.To(metav1.Now()), CompletedAt: ptr.To(metav1.Now())},
								{Name: "InvalidStep", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, StartedAt: ptr.To(metav1.Now())},
							},
						},
					},
				},
			}

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp).
				WithStatusSubresource(rv, rsc).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid formation step"))
		})

		It("waits for deleting RVRs before creating new ones", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				// DatameshRevision defaults to 0 → formation in progress.
			}

			now := metav1.Now()
			deletingRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name:              v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
					DeletionTimestamp: &now,
					Finalizers:        []string{v1alpha1.RVRControllerFinalizer}, // Blocked by rvr-controller.
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}

			// Track whether Create was called for an RVR.
			rvrCreateCalled := false
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp, deletingRVR).
				WithStatusSubresource(rv, rsc, deletingRVR).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
							rvrCreateCalled = true
						}
						return cl.Create(ctx, obj, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// No new RVRs should be created while deleting ones exist.
			Expect(rvrCreateCalled).To(BeFalse(), "should not create new RVRs while deleting ones exist")

			// reconcileFormationRestartIfTimeoutPassed schedules a requeue for when
			// the formation timeout expires (formation just started → RequeueAfter ≈ 30s).
			Expect(result.RequeueAfter).To(BeNumerically(">", 0), "should requeue to check formation timeout")

			// Verify formation transition message indicates waiting.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.DatameshTransitions).To(HaveLen(1))
			Expect(updated.Status.DatameshTransitions[0].Type).To(Equal(v1alpha1.ReplicatedVolumeDatameshTransitionTypeFormation))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Name).To(Equal(formationStepNames[formationStepIdxPreconfigure]))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Message).To(ContainSubstring("Waiting for"))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Message).To(ContainSubstring("deleting replicas"))
		})

		It("blocks creation when misplaced replicas exist", func(ctx SpecContext) {
			rsc := newRSCWithConfiguration("rsc-1")
			rsp := newTestRSP("test-pool")

			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
			}

			// A misplaced replica: not deleting, but SatisfyEligibleNodes is False.
			misplacedRVR := &v1alpha1.ReplicatedVolumeReplica{
				ObjectMeta: metav1.ObjectMeta{
					Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
					Finalizers: []string{
						v1alpha1.RVControllerFinalizer,  // Will be removed by deleteRVRWithForcedFinalizerRemoval.
						v1alpha1.RVRControllerFinalizer, // Keeps the object around after Delete (blocks real removal).
					},
				},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
					ReplicatedVolumeName: "rv-1",
					Type:                 v1alpha1.ReplicaTypeDiskful,
					NodeName:             "node-1",
					LVMVolumeGroupName:   "lvg-1",
				},
			}
			// Mark replica as misplaced (SatisfyEligibleNodes=False, generation-current).
			obju.SetStatusCondition(misplacedRVR, metav1.Condition{
				Type:   v1alpha1.ReplicatedVolumeReplicaCondSatisfyEligibleNodesType,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.ReplicatedVolumeReplicaCondSatisfyEligibleNodesReasonNodeMismatch,
			})

			// Track whether Create was called for an RVR.
			rvrCreateCalled := false
			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp, misplacedRVR).
				WithStatusSubresource(rv, rsc, misplacedRVR).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
							rvrCreateCalled = true
						}
						return cl.Create(ctx, obj, opts...)
					},
				}).
				Build()
			rec := NewReconciler(cl, scheme)

			result, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			// No new RVRs should be created while misplaced ones are being cleaned up.
			Expect(rvrCreateCalled).To(BeFalse(), "should not create new RVRs while misplaced ones exist")

			// Misplaced replica was deleted and is now "deleting" → formation timeout requeue.
			Expect(result.RequeueAfter).To(BeNumerically(">", 0), "should requeue to check formation timeout")

			// Verify formation transition message indicates waiting for cleanup.
			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.DatameshTransitions).To(HaveLen(1))
			Expect(updated.Status.DatameshTransitions[0].Type).To(Equal(v1alpha1.ReplicatedVolumeDatameshTransitionTypeFormation))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Name).To(Equal(formationStepNames[formationStepIdxPreconfigure]))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Message).To(ContainSubstring("Waiting for"))
			Expect(updated.Status.DatameshTransitions[0].CurrentStep().Message).To(ContainSubstring("deleting replicas"))
		})
	})

	Describe("Datamesh metrics", func() {
		It("observes every step of a datamesh transition the engine completes within one reconcile", func(ctx SpecContext) {
			// The ChangeQuorum transition is on its first step, already applied at revision 1 and
			// confirmed by every member. Its second step finds qmr already correct (no-op), so the
			// engine confirms it in the same run and removes the transition: both steps must reach
			// the metrics through Reconcile, not only the one active in the old snapshot.
			rsc := &v1alpha1.ReplicatedStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 5},
				Status: v1alpha1.ReplicatedStorageClassStatus{
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
				},
			}
			rsp := newTestRSP("pool-1")

			startedAt := metav1.NewTime(time.Now().Add(-10 * time.Second))
			rv := &v1alpha1.ReplicatedVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "rv-1",
					Generation: 1,
					Finalizers: []string{v1alpha1.RVControllerFinalizer},
					Labels: map[string]string{
						v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1",
					},
				},
				Spec: v1alpha1.ReplicatedVolumeSpec{
					Size:                       resource.MustParse("10Gi"),
					ReplicatedStorageClassName: "rsc-1",
				},
				Status: v1alpha1.ReplicatedVolumeStatus{
					DatameshRevision:        1,
					ConfigurationGeneration: 5,
					Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
						Topology:           v1alpha1.TopologyTransZonal,
						FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 1,
						VolumeAccess:              v1alpha1.VolumeAccessPreferablyLocal,
						ReplicatedStoragePoolName: "pool-1",
					},
					Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
						Members: []v1alpha1.DatameshMember{
							{Name: "rv-1-0", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-1"},
							{Name: "rv-1-1", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-2"},
							{Name: "rv-1-2", Type: v1alpha1.DatameshMemberTypeDiskful, NodeName: "node-3"},
						},
						Quorum:                  2,
						QuorumMinimumRedundancy: 2,
						SystemNetworkNames:      []string{"Internal"},
					},
					BaselineGuaranteedMinimumDataRedundancy: 1,
					DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{{
						Type:   v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeQuorum,
						Group:  v1alpha1.ReplicatedVolumeDatameshTransitionGroupQuorum,
						PlanID: "raise/v1",
						Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
							{
								Name:             "q↑",
								Status:           v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive,
								StartedAt:        &startedAt,
								DatameshRevision: 1,
							},
							{Name: "qmr↑", Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusPending},
						},
					}},
				},
			}

			newRVR := func(name, node, lvg string) *v1alpha1.ReplicatedVolumeReplica {
				return &v1alpha1.ReplicatedVolumeReplica{
					ObjectMeta: metav1.ObjectMeta{
						Name:       name,
						Finalizers: []string{v1alpha1.RVControllerFinalizer},
					},
					Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
						ReplicatedVolumeName: "rv-1",
						Type:                 v1alpha1.ReplicaTypeDiskful,
						NodeName:             node,
						LVMVolumeGroupName:   lvg,
					},
					Status: v1alpha1.ReplicatedVolumeReplicaStatus{
						DatameshRevision: 1,
						Quorum:           ptr.To(true),
						BackingVolume: &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
							State: v1alpha1.DiskStateUpToDate,
						},
					},
				}
			}
			rvr0 := newRVR("rv-1-0", "node-1", "lvg-1")
			rvr1 := newRVR("rv-1-1", "node-2", "lvg-2")
			rvr2 := newRVR("rv-1-2", "node-3", "lvg-3")

			typ := string(v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeQuorum)
			sampleCount := func(observer prometheus.Observer) uint64 {
				var m dto.Metric
				Expect(observer.(prometheus.Metric).Write(&m)).To(Succeed())
				return m.GetHistogram().GetSampleCount()
			}
			transitionCount := func() uint64 {
				return sampleCount(metrics.DatameshTransitionDuration.WithLabelValues("rsc-1", "global", typ))
			}
			stepCount := func(step string) uint64 {
				return sampleCount(metrics.DatameshStepDuration.WithLabelValues("rsc-1", "global", typ, step))
			}
			transitionsBefore, firstBefore, secondBefore := transitionCount(), stepCount("q↑"), stepCount("qmr↑")

			cl := newClientBuilder(scheme).
				WithObjects(rv, rsc, rsp, rvr0, rvr1, rvr2).
				WithStatusSubresource(rv, rsc, rvr0, rvr1, rvr2).
				Build()
			rec := NewReconciler(cl, scheme)

			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			var updated v1alpha1.ReplicatedVolume
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
			Expect(updated.Status.DatameshTransitions).To(BeEmpty(), "the transition should complete within this reconcile")

			Expect(transitionCount()-transitionsBefore).To(Equal(uint64(1)), "transition duration")
			Expect(stepCount("q↑")-firstBefore).To(Equal(uint64(1)), "the step active in the old snapshot")
			Expect(stepCount("qmr↑")-secondBefore).To(Equal(uint64(1)), "the step passed within the same engine run")
		})
	})
})

var _ = Describe("ensureDatameshReplicaRequests", func() {
	mkRVR := func(name string, req *v1alpha1.DatameshMembershipRequest) *v1alpha1.ReplicatedVolumeReplica {
		return &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: v1alpha1.ReplicatedVolumeReplicaStatus{
				DatameshRequest: req,
			},
		}
	}

	mkRequest := func(role v1alpha1.ReplicaType) *v1alpha1.DatameshMembershipRequest {
		return &v1alpha1.DatameshMembershipRequest{
			Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
			Type:      role,
		}
	}

	mkReplicaRequest := func(name string, req v1alpha1.DatameshMembershipRequest, firstObserved time.Time) v1alpha1.ReplicatedVolumeDatameshReplicaRequest {
		return v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
			Name:            name,
			Request:         req,
			FirstObservedAt: metav1.NewTime(firstObserved),
		}
	}

	It("adds new entry when RVR has datamesh request", func(ctx SpecContext) {
		rv := &v1alpha1.ReplicatedVolume{}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", mkRequest(v1alpha1.ReplicaTypeDiskful)),
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(1))
		Expect(rv.Status.DatameshReplicaRequests[0].Name).To(Equal("rvr-1"))
		Expect(rv.Status.DatameshReplicaRequests[0].Request.Operation).To(Equal(v1alpha1.DatameshMembershipRequestOperationJoin))
		Expect(rv.Status.DatameshReplicaRequests[0].Request.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
	})

	It("removes entry when RVR no longer has datamesh request", func(ctx SpecContext) {
		oldTime := time.Now().Add(-1 * time.Hour)
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					mkReplicaRequest("rvr-1", v1alpha1.DatameshMembershipRequest{
						Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
						Type:      v1alpha1.ReplicaTypeDiskful,
					}, oldTime),
				},
			},
		}
		// RVR with nil transition (no pending anymore).
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", nil),
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(BeEmpty())
	})

	It("updates entry when transition changed", func(ctx SpecContext) {
		oldTime := time.Now().Add(-1 * time.Hour)
		oldPending := v1alpha1.DatameshMembershipRequest{
			Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
			Type:      v1alpha1.ReplicaTypeDiskful,
		}
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					{
						Name:            "rvr-1",
						Message:         "old message should be cleared",
						Request:         oldPending,
						FirstObservedAt: metav1.NewTime(oldTime),
					},
				},
			},
		}
		// New transition with different role.
		newPending := mkRequest(v1alpha1.ReplicaTypeAccess)
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", newPending),
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(1))
		Expect(rv.Status.DatameshReplicaRequests[0].Name).To(Equal("rvr-1"))
		Expect(rv.Status.DatameshReplicaRequests[0].Request.Type).To(Equal(v1alpha1.ReplicaTypeAccess))
		Expect(rv.Status.DatameshReplicaRequests[0].Message).To(BeEmpty())                      // Message cleared.
		Expect(rv.Status.DatameshReplicaRequests[0].FirstObservedAt.Time).NotTo(Equal(oldTime)) // Timestamp updated.
	})

	It("sorts unsorted existing entries but does not mark changed (sort-only is not a patch reason)", func(ctx SpecContext) {
		oldTime := time.Now().Add(-1 * time.Hour)
		req := v1alpha1.DatameshMembershipRequest{
			Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
			Type:      v1alpha1.ReplicaTypeDiskful,
		}
		// Entries are not sorted by name.
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					mkReplicaRequest("rvr-2", req, oldTime),
					mkReplicaRequest("rvr-1", req, oldTime),
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", mkRequest(v1alpha1.ReplicaTypeDiskful)),
			mkRVR("rvr-2", mkRequest(v1alpha1.ReplicaTypeDiskful)),
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		// Sort-only does not mark changed (order is semantically irrelevant for the API).
		Expect(outcome.DidChange()).To(BeFalse())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(2))
	})

	It("no change when already in sync (idempotent)", func(ctx SpecContext) {
		req := v1alpha1.DatameshMembershipRequest{
			Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
			Type:      v1alpha1.ReplicaTypeDiskful,
		}
		oldTime := time.Now().Add(-1 * time.Hour)
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					{
						Name:            "rvr-1",
						Request:         req,
						FirstObservedAt: metav1.NewTime(oldTime),
					},
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", mkRequest(v1alpha1.ReplicaTypeDiskful)),
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeFalse())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(1))
		// FirstObservedAt should be preserved.
		Expect(rv.Status.DatameshReplicaRequests[0].FirstObservedAt.Time).To(Equal(oldTime))
	})

	It("handles multiple RVRs with mixed add/remove/update", func(ctx SpecContext) {
		oldTime := time.Now().Add(-1 * time.Hour)
		// Existing entries: rvr-1 (will update), rvr-2 (will remove), rvr-4 (will keep).
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					mkReplicaRequest("rvr-1", v1alpha1.DatameshMembershipRequest{
						Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
						Type:      v1alpha1.ReplicaTypeDiskful,
					}, oldTime),
					mkReplicaRequest("rvr-2", v1alpha1.DatameshMembershipRequest{
						Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
						Type:      v1alpha1.ReplicaTypeDiskful,
					}, oldTime),
					mkReplicaRequest("rvr-4", v1alpha1.DatameshMembershipRequest{
						Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
						Type:      v1alpha1.ReplicaTypeDiskful,
					}, oldTime),
				},
			},
		}
		// rvr-1: update role to Access.
		// rvr-2: nil transition (removed).
		// rvr-3: new entry (added).
		// rvr-4: unchanged.
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", mkRequest(v1alpha1.ReplicaTypeAccess)), // Update.
			mkRVR("rvr-2", nil), // Remove.
			mkRVR("rvr-3", mkRequest(v1alpha1.ReplicaTypeTieBreaker)), // Add.
			mkRVR("rvr-4", mkRequest(v1alpha1.ReplicaTypeDiskful)),    // Keep.
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(3))

		// Check rvr-1: updated.
		Expect(rv.Status.DatameshReplicaRequests[0].Name).To(Equal("rvr-1"))
		Expect(rv.Status.DatameshReplicaRequests[0].Request.Type).To(Equal(v1alpha1.ReplicaTypeAccess))

		// Check rvr-3: added.
		Expect(rv.Status.DatameshReplicaRequests[1].Name).To(Equal("rvr-3"))
		Expect(rv.Status.DatameshReplicaRequests[1].Request.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))

		// Check rvr-4: kept (should have preserved timestamp).
		Expect(rv.Status.DatameshReplicaRequests[2].Name).To(Equal("rvr-4"))
		Expect(rv.Status.DatameshReplicaRequests[2].FirstObservedAt.Time).To(Equal(oldTime))
	})

	It("handles empty RVR list", func(ctx SpecContext) {
		oldTime := time.Now().Add(-1 * time.Hour)
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					mkReplicaRequest("rvr-1", v1alpha1.DatameshMembershipRequest{
						Operation: v1alpha1.DatameshMembershipRequestOperationJoin,
						Type:      v1alpha1.ReplicaTypeDiskful,
					}, oldTime),
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(BeEmpty())
	})

	It("handles empty existing entries", func(ctx SpecContext) {
		rv := &v1alpha1.ReplicatedVolume{}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeFalse())
		Expect(rv.Status.DatameshReplicaRequests).To(BeEmpty())
	})

	It("skips RVRs with nil transition during merge", func(ctx SpecContext) {
		rv := &v1alpha1.ReplicatedVolume{}
		// Mixed: some with transition, some without.
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", nil), // Skip.
			mkRVR("rvr-2", mkRequest(v1alpha1.ReplicaTypeDiskful)), // Add.
			mkRVR("rvr-3", nil), // Skip.
			mkRVR("rvr-4", mkRequest(v1alpha1.ReplicaTypeAccess)), // Add.
		}

		outcome := ensureDatameshReplicaRequests(ctx, rv, rvrs)

		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests).To(HaveLen(2))
		Expect(rv.Status.DatameshReplicaRequests[0].Name).To(Equal("rvr-2"))
		Expect(rv.Status.DatameshReplicaRequests[1].Name).To(Equal("rvr-4"))
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// ensureStatusSize tests
//

var _ = Describe("ensureStatusSize", func() {
	var (
		ctx context.Context
		rv  *v1alpha1.ReplicatedVolume
	)

	BeforeEach(func() {
		ctx = context.Background()
		rv = &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
		}
	})

	mkRVR := func(name string, size *resource.Quantity) *v1alpha1.ReplicatedVolumeReplica {
		return &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     v1alpha1.ReplicatedVolumeReplicaStatus{Size: size},
		}
	}

	It("sets min size from two diskful members", func() {
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful},
			{Name: "rvr-2", Type: v1alpha1.DatameshMemberTypeDiskful},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", ptr.To(resource.MustParse("10Gi"))),
			mkRVR("rvr-2", ptr.To(resource.MustParse("20Gi"))),
		}

		outcome := ensureStatusSize(ctx, rv, rvrs)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.Size).NotTo(BeNil())
		Expect(rv.Status.Size.String()).To(Equal("10Gi"))
	})

	It("skips diskless members", func() {
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful},
			{Name: "rvr-2", Type: v1alpha1.DatameshMemberTypeAccess},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", ptr.To(resource.MustParse("10Gi"))),
			mkRVR("rvr-2", nil),
		}

		outcome := ensureStatusSize(ctx, rv, rvrs)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.Size).NotTo(BeNil())
		Expect(rv.Status.Size.String()).To(Equal("10Gi"))
	})

	It("sets nil when all members are diskless", func() {
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeAccess},
			{Name: "rvr-2", Type: v1alpha1.DatameshMemberTypeTieBreaker},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", nil),
			mkRVR("rvr-2", nil),
		}

		outcome := ensureStatusSize(ctx, rv, rvrs)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeFalse())
		Expect(rv.Status.Size).To(BeNil())
	})

	It("sets nil when no members", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{}

		outcome := ensureStatusSize(ctx, rv, rvrs)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeFalse())
		Expect(rv.Status.Size).To(BeNil())
	})

	It("clears size when diskful member has nil size", func() {
		rv.Status.Size = ptr.To(resource.MustParse("10Gi"))
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", nil),
		}

		outcome := ensureStatusSize(ctx, rv, rvrs)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.Size).To(BeNil())
	})

	It("reports no change when already up to date", func() {
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rvr-1", Type: v1alpha1.DatameshMemberTypeDiskful},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR("rvr-1", ptr.To(resource.MustParse("10Gi"))),
		}

		outcome1 := ensureStatusSize(ctx, rv, rvrs)
		Expect(outcome1.Error()).NotTo(HaveOccurred())
		Expect(outcome1.DidChange()).To(BeTrue())

		outcome2 := ensureStatusSize(ctx, rv, rvrs)
		Expect(outcome2.Error()).NotTo(HaveOccurred())
		Expect(outcome2.DidChange()).To(BeFalse())
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Pure helper function tests
//

var _ = Describe("rvShouldNotExist", func() {
	It("returns true for nil RV", func() {
		Expect(rvShouldNotExist(nil)).To(BeTrue())
	})

	It("returns false when DeletionTimestamp is nil", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
		}
		Expect(rvShouldNotExist(rv)).To(BeFalse())
	})

	It("returns false when other finalizers present", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer, "other/finalizer"},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeFalse())
	})

	It("returns false when attached members exist (post-formation)", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 1,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: true},
					},
				},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeFalse())
	})

	It("returns false when Detach transition in progress (post-formation)", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 1,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: false},
					},
				},
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					{Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeDetach, Group: v1alpha1.ReplicatedVolumeDatameshTransitionGroupAttachment, ReplicaName: "rvr-1", Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{{Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, StartedAt: ptr.To(now)}}},
				},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeFalse())
	})

	It("returns true when deleting with only our finalizer, no attached members, and no Detach transitions (post-formation)", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 1,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: false},
					},
				},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeTrue())
	})

	It("returns true during formation even with attached members (DatameshRevision == 0)", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: true},
					},
				},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeTrue())
	})

	It("returns true during formation even with attached members (active Formation transition)", func() {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 1,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: true},
					},
				},
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					{
						Type:  v1alpha1.ReplicatedVolumeDatameshTransitionTypeFormation,
						Group: v1alpha1.ReplicatedVolumeDatameshTransitionGroupFormation,
						Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{
							{Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, StartedAt: ptr.To(now)},
						},
					},
				},
			},
		}
		Expect(rvShouldNotExist(rv)).To(BeTrue())
	})
})

// IntendedLayout is the single source of truth for the D/TB formula that formation and
// computeTargetQuorum consume. Verify both counts across all valid FTT/GMDR combinations.
var _ = Describe("IntendedLayout (D/TB formula used by formation)", func() {
	It("returns D = FTT + GMDR + 1 and the correct tie-breaker count", func() {
		cases := []struct {
			ftt, gmdr     byte
			wantD, wantTB int
			desc          string
		}{
			{0, 0, 1, 0, "1D"},
			{0, 1, 2, 0, "2D (Consistency)"},
			{1, 0, 2, 1, "2D+1TB (Availability, r2)"},
			{1, 1, 3, 0, "3D (ConsistencyAndAvailability, r3)"},
			{2, 1, 4, 1, "4D+1TB (FTT=2=D/2)"},
			{1, 2, 4, 0, "4D (FTT=1!=D/2)"},
			{2, 2, 5, 0, "5D"},
		}
		for _, tc := range cases {
			cfg := v1alpha1.ReplicatedVolumeConfiguration{
				FailuresToTolerate: tc.ftt, GuaranteedMinimumDataRedundancy: tc.gmdr,
			}
			d, tb := cfg.IntendedLayout()
			Expect(d).To(Equal(tc.wantD), "D for %s (FTT=%d, GMDR=%d)", tc.desc, tc.ftt, tc.gmdr)
			Expect(tb).To(Equal(tc.wantTB), "TB for %s (FTT=%d, GMDR=%d)", tc.desc, tc.ftt, tc.gmdr)
		}
	})
})

var _ = Describe("computeTargetQuorum", func() {
	mkRVWithMembers := func(ftt, gmdr byte, diskfulCount int) *v1alpha1.ReplicatedVolume {
		members := make([]v1alpha1.DatameshMember, diskfulCount)
		for i := range diskfulCount {
			members[i] = v1alpha1.DatameshMember{
				Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", uint8(i)),
				Type: v1alpha1.DatameshMemberTypeDiskful,
			}
		}
		return &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					FailuresToTolerate: ftt, GuaranteedMinimumDataRedundancy: gmdr,
					VolumeAccess: v1alpha1.VolumeAccessPreferablyLocal, ReplicatedStoragePoolName: "test-pool",
				},
				BaselineGuaranteedMinimumDataRedundancy: gmdr,
				Datamesh:                                v1alpha1.ReplicatedVolumeDatamesh{Members: members},
			},
		}
	}

	// q = floor(D/2) + 1 (or floor(voters/2)+1, whichever is larger)
	// qmr = GMDR + 1

	It("returns q=1 qmr=1 for FTT=0,GMDR=0 with 1 voter", func() {
		q, qmr := computeTargetQuorum(mkRVWithMembers(0, 0, 1))
		Expect(q).To(Equal(byte(1)))
		Expect(qmr).To(Equal(byte(1)))
	})

	It("returns q=2 qmr=1 for FTT=1,GMDR=0 with 2 voters", func() {
		// D=2, q=max(floor(2/2)+1, floor(2/2)+1)=2; qmr=GMDR+1=1
		q, qmr := computeTargetQuorum(mkRVWithMembers(1, 0, 2))
		Expect(q).To(Equal(byte(2)))
		Expect(qmr).To(Equal(byte(1)))
	})

	It("returns q=2 qmr=2 for FTT=0,GMDR=1 with 2 voters", func() {
		q, qmr := computeTargetQuorum(mkRVWithMembers(0, 1, 2))
		Expect(q).To(Equal(byte(2)))
		Expect(qmr).To(Equal(byte(2)))
	})

	It("returns q=2 qmr=2 for FTT=1,GMDR=1 with 3 voters", func() {
		q, qmr := computeTargetQuorum(mkRVWithMembers(1, 1, 3))
		Expect(q).To(Equal(byte(2)))
		Expect(qmr).To(Equal(byte(2)))
	})
})

var _ = Describe("computeActualSchedulingFailureMessages", func() {
	mkRVR := func(id uint8, condStatus metav1.ConditionStatus, message string) *v1alpha1.ReplicatedVolumeReplica {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", id),
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}
		if condStatus != "" {
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  condStatus,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
				Message: message,
			})
		}
		return rvr
	}

	It("returns nil when no RVRs have Scheduled=False", func() {
		rvr0 := mkRVR(0, "", "")                             // no condition
		rvr1 := mkRVR(1, metav1.ConditionTrue, "all good")   // Scheduled=True
		rvr2 := mkRVR(2, metav1.ConditionUnknown, "waiting") // Scheduled=Unknown
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1, rvr2}
		ids := idset.Of(0).Union(idset.Of(1)).Union(idset.Of(2))
		Expect(computeActualSchedulingFailureMessages(rvrs, ids)).To(BeNil())
	})

	It("returns the message when one RVR has Scheduled=False", func() {
		rvr0 := mkRVR(0, metav1.ConditionFalse, "2 candidates; 2 excluded: node not ready")
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0}
		ids := idset.Of(0)
		Expect(computeActualSchedulingFailureMessages(rvrs, ids)).To(Equal(
			[]string{"2 candidates; 2 excluded: node not ready"},
		))
	})

	It("deduplicates identical messages from multiple RVRs", func() {
		msg := "4 candidates; 4 excluded: node not ready"
		rvr0 := mkRVR(0, metav1.ConditionFalse, msg)
		rvr1 := mkRVR(1, metav1.ConditionFalse, msg)
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1}
		ids := idset.Of(0).Union(idset.Of(1))
		result := computeActualSchedulingFailureMessages(rvrs, ids)
		Expect(result).To(HaveLen(1))
		Expect(result[0]).To(Equal(msg))
	})

	It("returns sorted distinct messages from multiple RVRs", func() {
		rvr0 := mkRVR(0, metav1.ConditionFalse, "extender unavailable")
		rvr1 := mkRVR(1, metav1.ConditionFalse, "2 candidates; 2 excluded: node not ready")
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1}
		ids := idset.Of(0).Union(idset.Of(1))
		Expect(computeActualSchedulingFailureMessages(rvrs, ids)).To(Equal(
			[]string{"2 candidates; 2 excluded: node not ready", "extender unavailable"},
		))
	})

	It("skips RVRs not in the ID set", func() {
		rvr0 := mkRVR(0, metav1.ConditionFalse, "should appear")
		rvr1 := mkRVR(1, metav1.ConditionFalse, "should be skipped")
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0, rvr1}
		ids := idset.Of(0) // only ID 0
		Expect(computeActualSchedulingFailureMessages(rvrs, ids)).To(Equal(
			[]string{"should appear"},
		))
	})

	It("skips RVRs with Scheduled=False but empty message", func() {
		rvr0 := mkRVR(0, metav1.ConditionFalse, "")
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr0}
		ids := idset.Of(0)
		Expect(computeActualSchedulingFailureMessages(rvrs, ids)).To(BeNil())
	})
})

var _ = Describe("computeFormationPreconfigureWaitMessage", func() {
	mkRVR := func(id uint8, condStatus metav1.ConditionStatus, message string) *v1alpha1.ReplicatedVolumeReplica {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", id),
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}
		if condStatus != "" {
			obju.SetStatusCondition(rvr, metav1.Condition{
				Type:    v1alpha1.ReplicatedVolumeReplicaCondScheduledType,
				Status:  condStatus,
				Reason:  v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
				Message: message,
			})
		}
		return rvr
	}

	It("shows only pending scheduling when no failures or preconfiguring", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{mkRVR(0, "", "")}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.Of(0), idset.IDSet(0), idset.IDSet(0))
		Expect(msg).To(Equal("Waiting for 1/3 replicas: pending scheduling [#0]"))
	})

	It("shows only scheduling failed with inline error", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR(0, metav1.ConditionFalse, "2 candidates; 2 excluded: node not ready"),
		}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.IDSet(0), idset.Of(0), idset.IDSet(0))
		Expect(msg).To(Equal("Waiting for 1/3 replicas: scheduling failed [#0] (2 candidates; 2 excluded: node not ready)"))
	})

	It("shows only preconfiguring", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{mkRVR(0, "", "")}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.IDSet(0), idset.IDSet(0), idset.Of(0))
		Expect(msg).To(Equal("Waiting for 1/3 replicas: preconfiguring [#0]"))
	})

	It("shows all three groups when all non-empty", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR(0, "", ""),
			mkRVR(1, metav1.ConditionFalse, "node not ready"),
			mkRVR(2, "", ""),
		}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.Of(0), idset.Of(1), idset.Of(2))
		Expect(msg).To(Equal("Waiting for 3/3 replicas: pending scheduling [#0], scheduling failed [#1] (node not ready), preconfiguring [#2]"))
	})

	It("counts waiting replicas correctly (not total diskful)", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{mkRVR(2, "", "")}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.IDSet(0), idset.IDSet(0), idset.Of(2))
		Expect(msg).To(HavePrefix("Waiting for 1/3"))
	})

	It("joins multiple scheduling failure messages with pipe", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR(0, metav1.ConditionFalse, "extender unavailable"),
			mkRVR(1, metav1.ConditionFalse, "2 candidates; 2 excluded: node not ready"),
		}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 3,
			idset.IDSet(0), idset.Of(0).Union(idset.Of(1)), idset.IDSet(0))
		Expect(msg).To(ContainSubstring("(2 candidates; 2 excluded: node not ready | extender unavailable)"))
	})

	It("omits parentheses when scheduling failed has no messages", func() {
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			mkRVR(0, metav1.ConditionFalse, ""), // Scheduled=False but empty message
		}
		msg := computeFormationPreconfigureWaitMessage(rvrs, 1,
			idset.IDSet(0), idset.Of(0), idset.IDSet(0))
		Expect(msg).To(Equal("Waiting for 1/1 replicas: scheduling failed [#0]"))
		Expect(msg).NotTo(ContainSubstring("("))
	})
})

var _ = Describe("applyDatameshMember", func() {
	It("adds new member and returns true", func() {
		rv := &v1alpha1.ReplicatedVolume{}
		member := v1alpha1.DatameshMember{
			Name:     v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
			Type:     v1alpha1.DatameshMemberTypeDiskful,
			NodeName: "node-1",
		}
		changed := applyDatameshMember(rv, member)
		Expect(changed).To(BeTrue())
		Expect(rv.Status.Datamesh.Members).To(HaveLen(1))
		Expect(rv.Status.Datamesh.Members[0].NodeName).To(Equal("node-1"))
	})

	It("returns false when member data is identical", func() {
		member := v1alpha1.DatameshMember{
			Name:     v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
			Type:     v1alpha1.DatameshMemberTypeDiskful,
			NodeName: "node-1",
		}
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{member},
				},
			},
		}
		changed := applyDatameshMember(rv, member)
		Expect(changed).To(BeFalse())
	})

	It("updates changed field and returns true", func() {
		existing := v1alpha1.DatameshMember{
			Name:     v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
			Type:     v1alpha1.DatameshMemberTypeDiskful,
			NodeName: "node-1",
		}
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{existing},
				},
			},
		}
		updated := existing
		updated.NodeName = "node-2"
		changed := applyDatameshMember(rv, updated)
		Expect(changed).To(BeTrue())
		Expect(rv.Status.Datamesh.Members[0].NodeName).To(Equal("node-2"))
	})
})

var _ = Describe("ensureDatameshMemberAddresses", func() {
	addr := func(ip string, port uint) v1alpha1.DRBDResourceAddressStatus {
		return v1alpha1.DRBDResourceAddressStatus{
			SystemNetworkName: "Internal",
			Address:           v1alpha1.DRBDAddress{IPv4: ip, Port: port},
		}
	}

	It("returns false when addresses match", func() {
		addrs := []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 7000)}
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 5,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Addresses: addrs},
					},
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0)},
			Status:     v1alpha1.ReplicatedVolumeReplicaStatus{Addresses: addrs},
		}}
		Expect(ensureDatameshMemberAddresses(rv, rvrs)).To(BeFalse())
		Expect(rv.Status.DatameshRevision).To(BeEquivalentTo(5))
	})

	It("updates addresses and bumps revision when port changed", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 5,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
							Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 7000)}},
					},
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0)},
			Status: v1alpha1.ReplicatedVolumeReplicaStatus{
				Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 7078)},
			},
		}}
		Expect(ensureDatameshMemberAddresses(rv, rvrs)).To(BeTrue())
		Expect(rv.Status.DatameshRevision).To(BeEquivalentTo(6))
		Expect(rv.Status.Datamesh.Members[0].Addresses[0].Address.Port).To(Equal(uint(7078)))
	})

	It("bumps revision only once for multiple address changes", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 3,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
							Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 7000)}},
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1),
							Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.2", 7000)}},
					},
				},
			},
		}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			{
				ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0)},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 8000)},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1)},
				Status: v1alpha1.ReplicatedVolumeReplicaStatus{
					Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.2", 9000)},
				},
			},
		}
		Expect(ensureDatameshMemberAddresses(rv, rvrs)).To(BeTrue())
		Expect(rv.Status.DatameshRevision).To(BeEquivalentTo(4))
	})

	It("skips members without matching RVR", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 5,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0),
							Addresses: []v1alpha1.DRBDResourceAddressStatus{addr("10.0.0.1", 7000)}},
					},
				},
			},
		}
		Expect(ensureDatameshMemberAddresses(rv, nil)).To(BeFalse())
		Expect(rv.Status.DatameshRevision).To(BeEquivalentTo(5))
	})
})

var _ = Describe("applyDatameshReplicaRequestMessages", func() {
	It("updates message for matching node and returns true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Message: "old"},
					{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1), Message: "other"},
				},
			},
		}
		var ids idset.IDSet
		ids.Add(0)
		changed := applyDatameshReplicaRequestMessages(rv, ids, "new")
		Expect(changed).To(BeTrue())
		Expect(rv.Status.DatameshReplicaRequests[0].Message).To(Equal("new"))
		Expect(rv.Status.DatameshReplicaRequests[1].Message).To(Equal("other"))
	})

	It("returns false when message is already the same", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Message: "same"},
				},
			},
		}
		var ids idset.IDSet
		ids.Add(0)
		changed := applyDatameshReplicaRequestMessages(rv, ids, "same")
		Expect(changed).To(BeFalse())
	})

	It("returns false when no nodes match", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshReplicaRequests: []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{
					{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Message: "msg"},
				},
			},
		}
		var ids idset.IDSet
		ids.Add(5) // ID 5 does not match any entry.
		changed := applyDatameshReplicaRequestMessages(rv, ids, "new")
		Expect(changed).To(BeFalse())
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Formation: Preconfigure (normal path, safety checks, excess removal)
//

var _ = Describe("isRVMetadataInSync", func() {
	It("returns true when finalizer present, label matches, targetFinalizerPresent=true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
		}
		Expect(isRVMetadataInSync(rv, true)).To(BeTrue())
	})

	It("returns false when finalizer absent but targetFinalizerPresent=true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
		}
		Expect(isRVMetadataInSync(rv, true)).To(BeFalse())
	})

	It("returns false when finalizer present but targetFinalizerPresent=false", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
		}
		Expect(isRVMetadataInSync(rv, false)).To(BeFalse())
	})

	It("returns false when label does not match spec", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "old-rsc"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "new-rsc"},
		}
		Expect(isRVMetadataInSync(rv, true)).To(BeFalse())
	})

	It("returns true when ReplicatedStorageClassName is empty (label not checked)", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: ""},
		}
		Expect(isRVMetadataInSync(rv, true)).To(BeTrue())
	})

	It("returns true when no finalizer and targetFinalizerPresent=false", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: ""},
		}
		Expect(isRVMetadataInSync(rv, false)).To(BeTrue())
	})
})

var _ = Describe("applyRVMetadata", func() {
	It("adds finalizer and returns true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: ""},
		}
		changed := applyRVMetadata(rv, true)
		Expect(changed).To(BeTrue())
		Expect(obju.HasFinalizer(rv, v1alpha1.RVControllerFinalizer)).To(BeTrue())
	})

	It("removes finalizer and returns true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: ""},
		}
		changed := applyRVMetadata(rv, false)
		Expect(changed).To(BeTrue())
		Expect(obju.HasFinalizer(rv, v1alpha1.RVControllerFinalizer)).To(BeFalse())
	})

	It("sets label and returns true", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
		}
		changed := applyRVMetadata(rv, true)
		Expect(changed).To(BeTrue())
		Expect(obju.HasLabelValue(rv, v1alpha1.ReplicatedStorageClassLabelKey, "rsc-1")).To(BeTrue())
	})

	It("returns false when nothing changed (idempotent)", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
		}
		changed := applyRVMetadata(rv, true)
		Expect(changed).To(BeFalse())
	})

	It("skips label when ReplicatedStorageClassName is empty", func() {
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: ""},
		}
		changed := applyRVMetadata(rv, true)
		Expect(changed).To(BeFalse())
		Expect(rv.Labels).To(BeNil())
	})
})

// isTransZonalZoneCountValid
//

var _ = Describe("isTransZonalZoneCountValid", func() {
	It("validates all FTT/GMDR + zone count combinations", func() {
		cases := []struct {
			ftt, gmdr byte
			zones     int
			valid     bool
		}{
			// FTT=0, GMDR=0: not TransZonal.
			{0, 0, 1, false},
			{0, 0, 3, false},
			// FTT=0, GMDR=1: 2D → exactly 2 zones.
			{0, 1, 1, false},
			{0, 1, 2, true},
			{0, 1, 3, false},
			// FTT=1, GMDR=0: 2D+1TB → exactly 3 zones.
			{1, 0, 2, false},
			{1, 0, 3, true},
			{1, 0, 4, false},
			// FTT=1, GMDR=1: 3D → exactly 3 zones.
			{1, 1, 2, false},
			{1, 1, 3, true},
			{1, 1, 4, false},
			// Layouts above FTT=1/GMDR=1 are not admitted; the runtime check
			// rejects them together with any other unknown combo.
			{1, 2, 4, false},
			{2, 1, 3, false},
			{2, 1, 5, false},
			{2, 2, 3, false},
			{2, 2, 5, false},
		}
		for _, tc := range cases {
			result := isTransZonalZoneCountValid(tc.ftt, tc.gmdr, tc.zones)
			Expect(result).To(Equal(tc.valid),
				"FTT=%d, GMDR=%d, zones=%d: expected %v, got %v",
				tc.ftt, tc.gmdr, tc.zones, tc.valid, result)
		}
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// computeTargetQuorum edge cases
//

var _ = Describe("computeTargetQuorum edge cases", func() {
	It("counts liminal Diskful members as intended diskful", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 0,
					VolumeAccess: v1alpha1.VolumeAccessPreferablyLocal, ReplicatedStoragePoolName: "test-pool",
				},
				BaselineGuaranteedMinimumDataRedundancy: 0,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Type: v1alpha1.DatameshMemberTypeDiskful},
						// LiminalDiskful member should count as diskful.
						{
							Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1),
							Type: v1alpha1.DatameshMemberTypeLiminalDiskful,
						},
					},
				},
			},
		}
		q, qmr := computeTargetQuorum(rv)
		// 2 voters (D + D∅) → q=max(2/2+1, 2/2+1)=2; qmr=GMDR+1=1
		Expect(q).To(Equal(byte(2)))
		Expect(qmr).To(Equal(byte(1)))
	})

	It("does not count ShadowDiskful as voter", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 1, GuaranteedMinimumDataRedundancy: 0,
					VolumeAccess: v1alpha1.VolumeAccessPreferablyLocal, ReplicatedStoragePoolName: "test-pool",
				},
				BaselineGuaranteedMinimumDataRedundancy: 0,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Type: v1alpha1.DatameshMemberTypeDiskful},
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1), Type: v1alpha1.DatameshMemberTypeDiskful},
						// ShadowDiskful should NOT be counted as a voter.
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2), Type: v1alpha1.DatameshMemberTypeShadowDiskful},
					},
				},
			},
		}
		q, qmr := computeTargetQuorum(rv)
		// Only 2 voters (Diskful) → q=max(2/2+1, 2/2+1)=2; qmr=GMDR+1=1
		Expect(q).To(Equal(byte(2)))
		Expect(qmr).To(Equal(byte(1)))
	})

	It("does not count non-diskful members", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 0, GuaranteedMinimumDataRedundancy: 0,
					VolumeAccess: v1alpha1.VolumeAccessLocal, ReplicatedStoragePoolName: "test-pool",
				},
				BaselineGuaranteedMinimumDataRedundancy: 0,
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0), Type: v1alpha1.DatameshMemberTypeDiskful},
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1), Type: v1alpha1.DatameshMemberTypeAccess},
						{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2), Type: v1alpha1.DatameshMemberTypeTieBreaker},
					},
				},
			},
		}
		q, qmr := computeTargetQuorum(rv)
		// Only 1 diskful → quorum = 1/2+1 = 1; minQ=1, minQMR=1 → q=1, qmr=1
		Expect(q).To(Equal(byte(1)))
		Expect(qmr).To(Equal(byte(1)))
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// I/O helper edge cases
//

var _ = Describe("deleteRVRWithForcedFinalizerRemoval", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("handles NotFound during patch (stale cache)", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rvr-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		notFoundErr := apierrors.NewNotFound(
			schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"}, "rvr-1")
		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			WithStatusSubresource(rvr).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
						return notFoundErr
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		err := rec.deleteRVRWithForcedFinalizerRemoval(ctx, rvr)
		Expect(err).NotTo(HaveOccurred())
		// Should set DeletionTimestamp locally.
		Expect(rvr.DeletionTimestamp).NotTo(BeNil())
	})

	It("skips patch when no finalizer present", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		patchCalled := false
		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			WithStatusSubresource(rvr).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
						patchCalled = true
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		err := rec.deleteRVRWithForcedFinalizerRemoval(ctx, rvr)
		Expect(err).NotTo(HaveOccurred())
		Expect(patchCalled).To(BeFalse(), "should not patch when no finalizer present")
	})

	It("propagates non-NotFound patch errors", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rvr-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		testErr := errors.New("patch failed")
		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			WithStatusSubresource(rvr).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
						return testErr
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		err := rec.deleteRVRWithForcedFinalizerRemoval(ctx, rvr)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})
})

var _ = Describe("reconcileDeletion error paths", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("returns error when patchRVAStatus fails", func(ctx SpecContext) {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
		}

		rva := &v1alpha1.ReplicatedVolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
				ReplicatedVolumeName: "rv-1",
				NodeName:             "node-1",
			},
		}

		testErr := errors.New("status patch failed")
		cl := newClientBuilder(scheme).
			WithObjects(rv, rva).
			WithStatusSubresource(rv, rva).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeAttachment); ok {
						return testErr
					}
					return cl.Status().Patch(ctx, obj, patch)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})

	It("ignores NotFound from patchRVAStatus (RVA deleted between read and patch)", func(ctx SpecContext) {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
		}

		rva := &v1alpha1.ReplicatedVolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "rva-1"},
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
				ReplicatedVolumeName: "rv-1",
				NodeName:             "node-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rva).
			WithStatusSubresource(rv, rva).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeAttachment); ok {
						return apierrors.NewNotFound(schema.GroupResource{
							Group:    v1alpha1.SchemeGroupVersion.Group,
							Resource: "replicatedvolumeattachments",
						}, "rva-1")
					}
					return cl.Status().Patch(ctx, obj, patch)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		// NotFound from patchRVAStatus should be ignored — no error propagated from RVA patching.
		// The reconcile may still return an error from other steps (e.g., requeue),
		// but it must NOT be a NotFound error for the RVA.
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeFalse(), "NotFound from patchRVAStatus should be ignored, got: %v", err)
		}
	})

	It("returns error when deleteRVRWithForcedFinalizerRemoval fails during deletion", func(ctx SpecContext) {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
		}

		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rvr-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
				NodeName:             "node-1",
				LVMVolumeGroupName:   "lvg-1",
			},
		}

		testErr := errors.New("patch RVR failed")
		cl := newClientBuilder(scheme).
			WithObjects(rv, rvr).
			WithStatusSubresource(rv, rvr).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
						return testErr
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})

	It("returns error when patchRVStatus fails during member clearing", func(ctx SpecContext) {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: &now,
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rvr-1", Attached: false},
					},
				},
			},
		}

		testErr := errors.New("status patch failed")
		cl := newClientBuilder(scheme).
			WithObjects(rv).
			WithStatusSubresource(rv).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
						return testErr
					}
					return cl.Status().Patch(ctx, obj, patch)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Root Reconcile: additional error/edge cases
//

var _ = Describe("Root Reconcile edge cases", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("returns error when getRSP fails during formation", func(ctx SpecContext) {
		rsc := newRSCWithConfiguration("rsc-1")

		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				ConfigurationGeneration:         1,
				ConfigurationObservedGeneration: 1,
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 0, GuaranteedMinimumDataRedundancy: 0,
					VolumeAccess: v1alpha1.VolumeAccessLocal, ReplicatedStoragePoolName: "test-pool",
				},
			},
		}

		testErr := errors.New("get RSP failed")
		cl := newClientBuilder(scheme).
			WithObjects(rv, rsc).
			WithStatusSubresource(rv, rsc).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedStoragePool); ok {
						return testErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})

	It("returns error when final patchRVStatus fails", func(ctx SpecContext) {
		rsc := newRSCWithConfiguration("rsc-1")
		rsp := newTestRSP("test-pool")

		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			// Configuration nil → will be initialized, causing a change → patchRVStatus needed.
		}

		testErr := errors.New("status patch failed")
		cl := newClientBuilder(scheme).
			WithObjects(rv, rsc, rsp).
			WithStatusSubresource(rv, rsc).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok {
						return testErr
					}
					return cl.Status().Patch(ctx, obj, patch)
				},
			}).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, testErr)).To(BeTrue())
	})

	It("skips formation when configuration is nil", func(ctx SpecContext) {
		// RSC exists but has no configuration → RV configuration stays nil → formation skipped.
		rsc := &v1alpha1.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rsc-1"},
			Status:     v1alpha1.ReplicatedStorageClassStatus{},
		}

		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rsc).
			WithStatusSubresource(rv, rsc).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).ToNot(Requeue())

		var updated v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
		// Configuration should remain nil (RSC has no config).
		Expect(updated.Status.Configuration).To(BeNil())
		// ConfigurationReady condition should be set to WaitingForStorageClass.
		cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondConfigurationReadyType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondConfigurationReadyReasonWaitingForStorageClass))
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Root Reconcile: RV deletion with attach state
//

var _ = Describe("Root Reconcile deletion with attach state", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	makeDeletingRV := func() *v1alpha1.ReplicatedVolume {
		return &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rv-1",
				DeletionTimestamp: ptr.To(metav1.Now()),
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
				Labels:            map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
		}
	}

	It("does NOT enter deletion path when member is still attached", func(ctx SpecContext) {
		rv := makeDeletingRV()
		rv.Status.DatameshRevision = 1
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rv-1-0", NodeName: "node-1", Attached: true},
		}

		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1-0",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rvr).
			WithStatusSubresource(rv, rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).ToNot(Requeue())

		// RVR should NOT be deleted (still attached).
		var updatedRVR v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)).To(Succeed())
		Expect(updatedRVR.DeletionTimestamp).To(BeNil())

		// RV finalizer should still be present.
		var updatedRV v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updatedRV)).To(Succeed())
		Expect(updatedRV.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
	})

	It("does NOT enter deletion path when Detach transition in progress", func(ctx SpecContext) {
		rv := makeDeletingRV()
		rv.Status.DatameshRevision = 1
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rv-1-0", NodeName: "node-1", Attached: false},
		}
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{
			{Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeDetach, Group: v1alpha1.ReplicatedVolumeDatameshTransitionGroupAttachment, ReplicaName: "rv-1-0", Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{{Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, StartedAt: ptr.To(metav1.Now())}}},
		}

		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1-0",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rvr).
			WithStatusSubresource(rv, rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).ToNot(Requeue())

		// RVR should NOT be deleted (detach still in progress).
		var updatedRVR v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)).To(Succeed())
		Expect(updatedRVR.DeletionTimestamp).To(BeNil())
	})

	It("enters deletion path and cleans up when nothing is attached", func(ctx SpecContext) {
		rv := makeDeletingRV()
		rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
			{Name: "rv-1-0", NodeName: "node-1", Attached: false},
		}

		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1-0",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rvr).
			WithStatusSubresource(rv, rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).ToNot(Requeue())

		// RVR should be deleted.
		var updatedRVR v1alpha1.ReplicatedVolumeReplica
		err = cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updatedRVR)
		Expect(apierrors.IsNotFound(err) || updatedRVR.DeletionTimestamp != nil).To(BeTrue())

		// RV finalizer stays on the first reconcile cycle — reconcileMetadata sees
		// the original rvrs slice (split-client: cache not yet updated).
		// On the next reconcile the RVR would be gone and the finalizer would be removed.
		var updatedRV v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updatedRV)).To(Succeed())
		Expect(updatedRV.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
	})

	It("removes RVA finalizer during deletion when node is not attached", func(ctx SpecContext) {
		rv := makeDeletingRV()

		rva := &v1alpha1.ReplicatedVolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rva-1",
				DeletionTimestamp: ptr.To(metav1.Now()),
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{
				ReplicatedVolumeName: "rv-1",
				NodeName:             "node-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rva).
			WithStatusSubresource(rv, rva).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).ToNot(Requeue())

		// RVA should be finalized (no attached member → finalizer removed → object deleted).
		var updatedRVA v1alpha1.ReplicatedVolumeAttachment
		err = cl.Get(ctx, client.ObjectKeyFromObject(rva), &updatedRVA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// RVR finalizer helpers tests
//

var _ = Describe("isRVRMemberOrLeavingDatamesh", func() {
	It("returns false when rv is nil", func() {
		Expect(isRVRMemberOrLeavingDatamesh(nil, "rv-1-0")).To(BeFalse())
	})

	It("returns false when no members and no transitions", func() {
		rv := &v1alpha1.ReplicatedVolume{}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeFalse())
	})

	It("returns true when RVR is a datamesh member", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rv-1-0", NodeName: "node-1"},
					},
				},
			},
		}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeTrue())
	})

	It("returns false when a different RVR is a member", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rv-1-1", NodeName: "node-2"},
					},
				},
			},
		}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeFalse())
	})

	It("returns true when RemoveReplica transition exists for the RVR", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					makeDatameshSingleStepTransition(
						v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
						v1alpha1.ReplicatedVolumeDatameshTransitionGroupNonVotingMembership,
						"rv-1-0", v1alpha1.ReplicaTypeAccess,
						"", 0,
					),
				},
			},
		}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeTrue())
	})

	It("returns false when RemoveReplica transition is for a different RVR", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					makeDatameshSingleStepTransition(
						v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
						v1alpha1.ReplicatedVolumeDatameshTransitionGroupNonVotingMembership,
						"rv-1-1", v1alpha1.ReplicaTypeAccess,
						"", 0,
					),
				},
			},
		}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeFalse())
	})

	It("ignores non-RemoveReplica transitions", func() {
		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					makeDatameshSingleStepTransition(
						v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
						v1alpha1.ReplicatedVolumeDatameshTransitionGroupNonVotingMembership,
						"rv-1-0", v1alpha1.ReplicaTypeAccess,
						"", 0,
					),
				},
			},
		}
		Expect(isRVRMemberOrLeavingDatamesh(rv, "rv-1-0")).To(BeFalse())
	})
})

var _ = Describe("reconcileRVRFinalizers", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	makeRVR := func(name, rvName string) *v1alpha1.ReplicatedVolumeReplica {
		return &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: rvName,
				Type:                 v1alpha1.ReplicaTypeDiskful,
			},
		}
	}

	makeDeletingRVR := func(name, rvName string) *v1alpha1.ReplicatedVolumeReplica {
		rvr := makeRVR(name, rvName)
		rvr.Finalizers = []string{v1alpha1.RVControllerFinalizer}
		rvr.DeletionTimestamp = ptr.To(metav1.Now())
		return rvr
	}

	It("adds finalizer to non-deleting RVR", func(ctx SpecContext) {
		rvr := makeRVR("rv-1-0", "rv-1")
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, &v1alpha1.ReplicatedVolume{}, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
		Expect(updated.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
	})

	It("skips non-deleting RVR that already has finalizer", func(ctx SpecContext) {
		rvr := makeRVR("rv-1-0", "rv-1")
		rvr.Finalizers = []string{v1alpha1.RVControllerFinalizer}
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, &v1alpha1.ReplicatedVolume{}, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeFalse())
	})

	It("removes finalizer from deleting RVR when rv is nil", func(ctx SpecContext) {
		rvr := makeDeletingRVR("rv-1-0", "rv-1")
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, nil, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		// After removing the last finalizer, the fake client finalizes the object (deletes it).
		var updated v1alpha1.ReplicatedVolumeReplica
		err := cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("keeps finalizer on deleting RVR that is a datamesh member", func(ctx SpecContext) {
		rvr := makeDeletingRVR("rv-1-0", "rv-1")
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rv-1-0", NodeName: "node-1"},
					},
				},
			},
		}

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, rv, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
		Expect(updated.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
	})

	It("keeps finalizer on deleting RVR when RemoveReplica transition in progress", func(ctx SpecContext) {
		rvr := makeDeletingRVR("rv-1-0", "rv-1")
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshTransitions: []v1alpha1.ReplicatedVolumeDatameshTransition{
					{Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica, Group: v1alpha1.ReplicatedVolumeDatameshTransitionGroupNonVotingMembership, ReplicaName: "rv-1-0", Steps: []v1alpha1.ReplicatedVolumeDatameshTransitionStep{{Status: v1alpha1.ReplicatedVolumeDatameshTransitionStepStatusActive, StartedAt: ptr.To(metav1.Now())}}},
				},
			},
		}

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, rv, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
		Expect(updated.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
	})

	It("removes finalizer from deleting RVR that is not a member and has no transition", func(ctx SpecContext) {
		rvr := makeDeletingRVR("rv-1-0", "rv-1")
		cl := newClientBuilder(scheme).WithObjects(rvr).Build()
		rec := NewReconciler(cl, scheme)

		rv := &v1alpha1.ReplicatedVolume{
			Status: v1alpha1.ReplicatedVolumeStatus{
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members: []v1alpha1.DatameshMember{
						{Name: "rv-1-1", NodeName: "node-2"}, // different member
					},
				},
			},
		}

		rvrs := []*v1alpha1.ReplicatedVolumeReplica{rvr}
		outcome := rec.reconcileRVRFinalizers(ctx, rv, rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		// Deleting RVR finalized.
		var updated v1alpha1.ReplicatedVolumeReplica
		err := cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// reconcileOrphanedRVRs
//

var _ = Describe("reconcileOrphanedRVRs", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("removes finalizer from deleting orphaned RVR", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rvr-1",
				DeletionTimestamp: ptr.To(metav1.Now()),
				Finalizers:        []string{v1alpha1.RVControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		outcome := rec.reconcileOrphanedRVRs(ctx, "rv-1")
		Expect(outcome.Error()).NotTo(HaveOccurred())

		// RVR should be finalized (finalizer removed → object deleted by fake client).
		var updated v1alpha1.ReplicatedVolumeReplica
		err := cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("adds finalizer to non-deleting orphaned RVR", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rvr-1",
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		outcome := rec.reconcileOrphanedRVRs(ctx, "rv-1")
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
		Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeTrue())
	})

	It("returns Done when no RVRs exist for the RV", func(ctx SpecContext) {
		cl := newClientBuilder(scheme).Build()
		rec := NewReconciler(cl, scheme)

		outcome := rec.reconcileOrphanedRVRs(ctx, "rv-1")
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeTrue()) // Done is terminal.
	})

	It("skips deleting RVR without finalizer", func(ctx SpecContext) {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "rvr-1",
				DeletionTimestamp: ptr.To(metav1.Now()),
				Finalizers:        []string{"some-other-finalizer"},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1",
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rvr).
			Build()
		rec := NewReconciler(cl, scheme)

		outcome := rec.reconcileOrphanedRVRs(ctx, "rv-1")
		Expect(outcome.Error()).NotTo(HaveOccurred())

		// RVR should still exist (only our finalizer is managed).
		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rvr), &updated)).To(Succeed())
		Expect(obju.HasFinalizer(&updated, v1alpha1.RVControllerFinalizer)).To(BeFalse())
	})
})

var _ = Describe("applyDatameshTransitionStepMessage", func() {
	It("sets message and returns true when different", func() {
		step := &v1alpha1.ReplicatedVolumeDatameshTransitionStep{Message: "old"}
		Expect(applyDatameshTransitionStepMessage(step, "new")).To(BeTrue())
		Expect(step.Message).To(Equal("new"))
	})

	It("returns false when message is the same", func() {
		step := &v1alpha1.ReplicatedVolumeDatameshTransitionStep{Message: "same"}
		Expect(applyDatameshTransitionStepMessage(step, "same")).To(BeFalse())
	})

	It("returns false when step is nil", func() {
		Expect(applyDatameshTransitionStepMessage(nil, "msg")).To(BeFalse())
	})
})

// layoutMember builds a minimal datamesh member of the given type.
func layoutMember(t v1alpha1.DatameshMemberType) v1alpha1.DatameshMember {
	return v1alpha1.DatameshMember{Type: t}
}

// layoutMembers builds a members slice: n diskful voters plus tb tie-breakers, each with a
// unique name (rvr-N) and node (node-N) so layout convergence can match them to RVRs and select
// a deterministic retype candidate.
func layoutMembers(diskful, tb int) []v1alpha1.DatameshMember {
	members := make([]v1alpha1.DatameshMember, 0, diskful+tb)
	idx := 0
	add := func(t v1alpha1.DatameshMemberType) {
		members = append(members, v1alpha1.DatameshMember{
			Name:     fmt.Sprintf("rvr-%d", idx),
			NodeName: fmt.Sprintf("node-%d", idx),
			Type:     t,
		})
		idx++
	}
	for range diskful {
		add(v1alpha1.DatameshMemberTypeDiskful)
	}
	for range tb {
		add(v1alpha1.DatameshMemberTypeTieBreaker)
	}
	return members
}

// layoutRVRs builds RVRs matching the given datamesh members (same name and node, spec.type
// derived directly from the member type — Diskful/TieBreaker), so layout convergence sees a
// consistent intent for each member.
func layoutRVRs(members []v1alpha1.DatameshMember) []*v1alpha1.ReplicatedVolumeReplica {
	rvrs := make([]*v1alpha1.ReplicatedVolumeReplica, 0, len(members))
	for _, m := range members {
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: m.Name},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				Type:     v1alpha1.ReplicaType(m.Type),
				NodeName: m.NodeName,
			},
		})
	}
	return rvrs
}

// layoutReportOf computes the layout report for rv, deriving matching RVRs from its members and
// assuming no attachments. Used by computeLayoutReport tests where RVR intent mirrors the members.
func layoutReportOf(rv *v1alpha1.ReplicatedVolume) layoutReport {
	return computeLayoutReport(rv, layoutRVRs(rv.Status.Datamesh.Members), nil, nil, nil)
}

// layoutRV builds an RV with the given intended config (FTT/GMDR), actual members and,
// optionally, an active layout-changing transition (ChangeReplicaType Diskful→TieBreaker).
func layoutRV(ftt, gmdr byte, members []v1alpha1.DatameshMember, activeLayoutChangingTransition bool) *v1alpha1.ReplicatedVolume {
	var transitions []v1alpha1.ReplicatedVolumeDatameshTransition
	if activeLayoutChangingTransition {
		transitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:            v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType,
			FromReplicaType: v1alpha1.ReplicaTypeDiskful,
			ToReplicaType:   v1alpha1.ReplicaTypeTieBreaker,
		}}
	}
	return &v1alpha1.ReplicatedVolume{
		Status: v1alpha1.ReplicatedVolumeStatus{
			Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
				FailuresToTolerate: ftt, GuaranteedMinimumDataRedundancy: gmdr,
			},
			Datamesh:            v1alpha1.ReplicatedVolumeDatamesh{Members: members},
			DatameshTransitions: transitions,
		},
	}
}

var _ = Describe("computeActualLayout", func() {
	It("counts Diskful and LiminalDiskful as diskful voters", func() {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			Datamesh: v1alpha1.ReplicatedVolumeDatamesh{Members: []v1alpha1.DatameshMember{
				layoutMember(v1alpha1.DatameshMemberTypeDiskful),
				layoutMember(v1alpha1.DatameshMemberTypeLiminalDiskful),
			}},
		}}
		d, tb := computeActualLayout(rv)
		Expect(d).To(Equal(2))
		Expect(tb).To(Equal(0))
	})

	It("counts TieBreaker members as tie-breakers", func() {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			Datamesh: v1alpha1.ReplicatedVolumeDatamesh{Members: layoutMembers(2, 1)},
		}}
		d, tb := computeActualLayout(rv)
		Expect(d).To(Equal(2))
		Expect(tb).To(Equal(1))
	})

	It("ignores Access and ShadowDiskful members", func() {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			Datamesh: v1alpha1.ReplicatedVolumeDatamesh{Members: []v1alpha1.DatameshMember{
				layoutMember(v1alpha1.DatameshMemberTypeDiskful),
				layoutMember(v1alpha1.DatameshMemberTypeAccess),
				layoutMember(v1alpha1.DatameshMemberTypeShadowDiskful),
				layoutMember(v1alpha1.DatameshMemberTypeLiminalShadowDiskful),
			}},
		}}
		d, tb := computeActualLayout(rv)
		Expect(d).To(Equal(1))
		Expect(tb).To(Equal(0))
	})
})

var _ = Describe("formatLayout", func() {
	It("omits the tie-breaker suffix when there are none", func() {
		Expect(formatLayout(3, 0)).To(Equal("3D"))
		Expect(formatLayout(1, 0)).To(Equal("1D"))
	})

	It("includes the tie-breaker count when present", func() {
		Expect(formatLayout(2, 1)).To(Equal("2D+1TB"))
		Expect(formatLayout(4, 1)).To(Equal("4D+1TB"))
	})
})

var _ = Describe("computeLayoutReport", func() {
	It("reports Converged when actual matches intended (r2 = 2D+1TB)", func() {
		report := layoutReportOf(layoutRV(1, 0, layoutMembers(2, 1), false))
		Expect(report.membershipLayout).To(Equal(ptr.To("2D+1TB")))
		Expect(report.converged.status).To(Equal(metav1.ConditionTrue))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
		Expect(report.converged.message).To(Equal("layout converged: 2D+1TB"))
	})

	It("reports Converged when actual matches intended (None = 1D)", func() {
		report := layoutReportOf(layoutRV(0, 0, layoutMembers(1, 0), false))
		Expect(report.membershipLayout).To(Equal(ptr.To("1D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionTrue))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
		Expect(report.converged.message).To(Equal("layout converged: 1D"))
	})

	It("reports Converging while a layout-changing transition is active, even if the layout matches", func() {
		// Mid-flight D→TB: on the second step the member is already a TieBreaker, so the
		// counted layout momentarily equals the intended one while the transition is still
		// running. Reporting Converged there would flip the condition to True and back.
		report := layoutReportOf(layoutRV(1, 1, layoutMembers(3, 0), true))
		Expect(report.membershipLayout).To(Equal(ptr.To("3D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("reports Converged when the active transition does not change the layout composition", func() {
		// AddReplica(Access) is a membership transition, but Access members are not part
		// of the layout — treating it as convergence progress would make the condition
		// flap on unrelated activity.
		rv := layoutRV(1, 1, layoutMembers(3, 0), false)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			ReplicaType: v1alpha1.ReplicaTypeAccess,
		}}
		report := layoutReportOf(rv)
		Expect(report.converged.status).To(Equal(metav1.ConditionTrue))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("reports Converging while a ForceRemoveReplica(Diskful) is active", func() {
		// ForceRemove lives in the Emergency group, so classification must go by the
		// record's fields, not by Group.
		rv := layoutRV(1, 1, layoutMembers(3, 0), false)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica,
			Group:       v1alpha1.ReplicatedVolumeDatameshTransitionGroupEmergency,
			ReplicaType: v1alpha1.ReplicaTypeDiskful,
		}}
		report := layoutReportOf(rv)
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("reports Converging (P1 retype) for 3D at an r2 config (whitelist)", func() {
		// Block 2: 3D at an r2 config is now a P1 retype candidate (was TransitionUnsupported
		// in block 1). With three unattached Diskful RVRs the lexicographically last is chosen.
		report := layoutReportOf(layoutRV(1, 0, layoutMembers(3, 0), false))
		Expect(report.membershipLayout).To(Equal(ptr.To("3D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.converged.message).To(Equal("retyping Diskful replica rvr-2 to tie-breaker: have 3D, want 2D+1TB"))
	})

	It("reports Converging (P2 heal) for 2D at an r2 config (tie-breaker deficit)", func() {
		// Block 2: 2D at an r2 config is now a P2 heal (create the missing tie-breaker).
		report := layoutReportOf(layoutRV(1, 0, layoutMembers(2, 0), false))
		Expect(report.membershipLayout).To(Equal(ptr.To("2D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.converged.message).To(Equal("creating tie-breaker replica: have 2D, want 2D+1TB"))
	})

	It("reports Converging (P3 heal) for 2D at an r3 config (diskful deficit)", func() {
		// Block 3: a lost copy is healed by convergence. The report carries the progress an
		// operator reads instead of the logs, and a reason the degraded-layout alert ignores.
		report := layoutReportOf(layoutRV(1, 1, layoutMembers(2, 0), false))
		Expect(report.membershipLayout).To(Equal(ptr.To("2D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.converged.message).To(Equal("creating diskful replica: have 2D, want 3D"))
	})

	It("reports Converging on a mismatch while a membership transition is active", func() {
		report := layoutReportOf(layoutRV(1, 0, layoutMembers(3, 0), true))
		Expect(report.membershipLayout).To(Equal(ptr.To("3D")))
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.converged.message).To(Equal("layout transition in progress: have 3D, want 2D+1TB"))
	})

	It("still converges (P1) when only non-membership transitions are active", func() {
		// Block 2: Attach/Resize do not gate the whitelist (only membership transitions do), so a
		// 3D volume at an r2 config with unattached candidates still plans a retype.
		rv := layoutRV(1, 0, layoutMembers(3, 0), false) // r2 config, actual 3D
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{
			{Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeAttach},
			{Type: v1alpha1.ReplicatedVolumeDatameshTransitionTypeResizeVolume},
		}

		report := layoutReportOf(rv)
		Expect(report.converged.status).To(Equal(metav1.ConditionFalse))
		Expect(report.converged.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.converged.message).To(Equal("retyping Diskful replica rvr-2 to tie-breaker: have 3D, want 2D+1TB"))
	})
})

var _ = Describe("hasLayoutChangingTransition", func() {
	mkRV := func(transitions ...v1alpha1.ReplicatedVolumeDatameshTransition) *v1alpha1.ReplicatedVolume {
		return &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{DatameshTransitions: transitions}}
	}
	addRemove := func(
		t v1alpha1.ReplicatedVolumeDatameshTransitionType, rt v1alpha1.ReplicaType,
	) v1alpha1.ReplicatedVolumeDatameshTransition {
		return v1alpha1.ReplicatedVolumeDatameshTransition{Type: t, ReplicaType: rt}
	}
	changeType := func(from, to v1alpha1.ReplicaType) v1alpha1.ReplicatedVolumeDatameshTransition {
		return v1alpha1.ReplicatedVolumeDatameshTransition{
			Type:            v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType,
			FromReplicaType: from, ToReplicaType: to,
		}
	}

	It("returns false when there are no transitions", func() {
		Expect(hasLayoutChangingTransition(mkRV())).To(BeFalse())
	})

	It("returns true for Add/Remove/ForceRemove of a Diskful or TieBreaker replica", func() {
		for _, tt := range []v1alpha1.ReplicatedVolumeDatameshTransitionType{
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica,
		} {
			for _, rt := range []v1alpha1.ReplicaType{v1alpha1.ReplicaTypeDiskful, v1alpha1.ReplicaTypeTieBreaker} {
				Expect(hasLayoutChangingTransition(mkRV(addRemove(tt, rt)))).To(BeTrue(), "%s/%s", tt, rt)
			}
		}
	})

	It("classifies ForceRemoveReplica by its fields, not by its Emergency group", func() {
		t := addRemove(v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica, v1alpha1.ReplicaTypeDiskful)
		t.Group = v1alpha1.ReplicatedVolumeDatameshTransitionGroupEmergency
		Expect(hasLayoutChangingTransition(mkRV(t))).To(BeTrue())
	})

	It("returns false for Add/Remove of replicas outside the layout (Access, ShadowDiskful)", func() {
		for _, tt := range []v1alpha1.ReplicatedVolumeDatameshTransitionType{
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceRemoveReplica,
		} {
			for _, rt := range []v1alpha1.ReplicaType{v1alpha1.ReplicaTypeAccess, v1alpha1.ReplicaTypeShadowDiskful} {
				Expect(hasLayoutChangingTransition(mkRV(addRemove(tt, rt)))).To(BeFalse(), "%s/%s", tt, rt)
			}
		}
	})

	It("returns true for ChangeReplicaType touching Diskful or TieBreaker on either end", func() {
		for _, tr := range []v1alpha1.ReplicatedVolumeDatameshTransition{
			changeType(v1alpha1.ReplicaTypeDiskful, v1alpha1.ReplicaTypeTieBreaker),
			changeType(v1alpha1.ReplicaTypeTieBreaker, v1alpha1.ReplicaTypeDiskful),
			changeType(v1alpha1.ReplicaTypeDiskful, v1alpha1.ReplicaTypeShadowDiskful),
			changeType(v1alpha1.ReplicaTypeAccess, v1alpha1.ReplicaTypeTieBreaker),
		} {
			Expect(hasLayoutChangingTransition(mkRV(tr))).To(BeTrue(),
				"%s→%s", tr.FromReplicaType, tr.ToReplicaType)
		}
	})

	It("returns false for ChangeReplicaType between replica types outside the layout", func() {
		Expect(hasLayoutChangingTransition(mkRV(
			changeType(v1alpha1.ReplicaTypeAccess, v1alpha1.ReplicaTypeShadowDiskful)))).To(BeFalse())
		Expect(hasLayoutChangingTransition(mkRV(
			changeType(v1alpha1.ReplicaTypeShadowDiskful, v1alpha1.ReplicaTypeAccess)))).To(BeFalse())
	})

	It("returns false for transition types that never change the layout", func() {
		for _, t := range []v1alpha1.ReplicatedVolumeDatameshTransitionType{
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeAttach,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeDetach,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeForceDetach,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeResizeVolume,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeQuorum,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeSystemNetworks,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeEnableMultiattach,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeDisableMultiattach,
			v1alpha1.ReplicatedVolumeDatameshTransitionTypeRepairNetworkAddresses,
		} {
			// Replica type is populated to prove the type check is what rejects them.
			Expect(hasLayoutChangingTransition(mkRV(addRemove(t, v1alpha1.ReplicaTypeDiskful)))).
				To(BeFalse(), string(t))
		}
	})

	It("returns true when a layout-changing transition is present among unrelated ones", func() {
		Expect(hasLayoutChangingTransition(mkRV(
			addRemove(v1alpha1.ReplicatedVolumeDatameshTransitionTypeAttach, v1alpha1.ReplicaTypeDiskful),
			changeType(v1alpha1.ReplicaTypeDiskful, v1alpha1.ReplicaTypeTieBreaker),
		))).To(BeTrue())
	})
})

var _ = Describe("reconcileLayoutStatus", func() {
	var (
		scheme *runtime.Scheme
		rec    *Reconciler
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		cl := newClientBuilder(scheme).Build()
		rec = NewReconciler(cl, scheme)
	})

	It("sets status.membershipLayout and the MembershipLayoutConverged condition", func(ctx SpecContext) {
		// A surplus copy without UpToDate reports cannot pass the P5 redundancy guards.
		rv := layoutRV(1, 1, layoutMembers(4, 1), false)
		members := rv.Status.Datamesh.Members
		outcome := rec.reconcileLayoutStatus(ctx, rv, layoutRVRs(members), nil, nil, nil)

		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeTrue())
		Expect(rv.Status.MembershipLayout).To(Equal(ptr.To("4D+1TB")))

		cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(cond.Message).To(ContainSubstring("would violate GMDR"))
	})

	It("does not flap on repeated reconciles (idempotent, no patch churn)", func(ctx SpecContext) {
		rv := layoutRV(1, 0, layoutMembers(2, 1), false) // converged
		rvrs := layoutRVRs(rv.Status.Datamesh.Members)
		Expect(rec.reconcileLayoutStatus(ctx, rv, rvrs, nil, nil, nil).DidChange()).To(BeTrue())

		before := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).DeepCopy()
		outcome := rec.reconcileLayoutStatus(ctx, rv, rvrs, nil, nil, nil)
		Expect(outcome.DidChange()).To(BeFalse())

		after := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(after.LastTransitionTime).To(Equal(before.LastTransitionTime))
		Expect(after.Reason).To(Equal(before.Reason))
		Expect(after.Message).To(Equal(before.Message))
	})

	It("is a no-op when configuration is not yet acknowledged (nil)", func(ctx SpecContext) {
		rv := &v1alpha1.ReplicatedVolume{}
		outcome := rec.reconcileLayoutStatus(ctx, rv, nil, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeFalse())
		Expect(obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)).To(BeNil())
		Expect(rv.Status.MembershipLayout).To(BeNil(), "status.membershipLayout stays unset (nil), never an empty string")
	})

	It("publishes the self-heal decision, proving it reaches the condition writer", func(ctx SpecContext) {
		// The convergence action and the condition come from one decision, so that decision has
		// to reach both. Without this the plumbing could heal volumes while the condition kept
		// telling the operator to intervene by hand.
		rv := layoutRV(1, 1, layoutMembers(2, 0), false) // r3 config, actual 2D → a copy is gone

		outcome := rec.reconcileLayoutStatus(ctx, rv, layoutRVRs(rv.Status.Datamesh.Members), nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging),
			"a healing volume must not carry a reason the degraded-layout alert fires on")
		Expect(cond.Message).To(Equal("creating diskful replica: have 2D, want 3D"))
	})

	It("sets MembershipLayoutConverged=Unknown/VolumeDeleting on the normal-operation deletion path", func(ctx SpecContext) {
		// A deleting-but-still-attached RV keeps going through normal operation. Leaving a
		// Converging message there would promise an action the deletion path never takes.
		rv := layoutRV(1, 0, layoutMembers(3, 0), false) // r2 config, actual 3D → would be Converging
		now := metav1.Now()
		rv.DeletionTimestamp = &now

		outcome := rec.reconcileLayoutStatus(ctx, rv, layoutRVRs(rv.Status.Datamesh.Members), nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.DidChange()).To(BeTrue())

		cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonVolumeDeleting))
		Expect(cond.Message).To(Equal("volume is being deleted; layout convergence suspended"))
	})
})

var _ = Describe("reconcileLayoutStatus wiring", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("does not set MembershipLayoutConverged while formation is in progress", func(ctx SpecContext) {
		rsc := newRSCWithConfiguration("rsc-1")
		rsp := newTestRSP("test-pool")

		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				ConfigurationGeneration:         1,
				ConfigurationObservedGeneration: 1,
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 0, GuaranteedMinimumDataRedundancy: 0,
					VolumeAccess: v1alpha1.VolumeAccessLocal, ReplicatedStoragePoolName: "test-pool",
				},
				// DatameshRevision defaults to 0 → formation in progress.
			},
		}

		cl := newClientBuilder(scheme).
			WithObjects(rv, rsc, rsp).
			WithStatusSubresource(rv, rsc).
			Build()
		rec := NewReconciler(cl, scheme)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
		Expect(obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)).
			To(BeNil(), "MembershipLayoutConverged must not be written during formation")
		Expect(updated.Status.MembershipLayout).
			To(BeNil(), "status.membershipLayout must stay unset (nil), not an empty string, during formation")
	})
})

var _ = Describe("applyMembershipLayout", func() {
	It("publishes the layout and is idempotent", func() {
		rv := &v1alpha1.ReplicatedVolume{}

		Expect(applyMembershipLayout(rv, ptr.To("2D+1TB"))).To(BeTrue())
		Expect(rv.Status.MembershipLayout).To(Equal(ptr.To("2D+1TB")))
		Expect(applyMembershipLayout(rv, ptr.To("2D+1TB"))).To(BeFalse())
		Expect(rv.Status.MembershipLayout).To(Equal(ptr.To("2D+1TB")))
	})

	It("does not share the report's pointer with the object", func() {
		rv := &v1alpha1.ReplicatedVolume{}
		reported := ptr.To("3D")

		Expect(applyMembershipLayout(rv, reported)).To(BeTrue())
		Expect(rv.Status.MembershipLayout).NotTo(BeIdenticalTo(reported))
		Expect(rv.Status.MembershipLayout).To(Equal(ptr.To("3D")))
	})

	It("treats a nil layout as unset and clears the field", func() {
		// nil and "" are different states: nil means "not computed yet", and "" is never a
		// valid layout, so clearing must not publish an empty string.
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{MembershipLayout: ptr.To("3D")}}

		Expect(applyMembershipLayout(rv, nil)).To(BeTrue())
		Expect(rv.Status.MembershipLayout).To(BeNil())
		Expect(applyMembershipLayout(rv, nil)).To(BeFalse())
		Expect(rv.Status.MembershipLayout).To(BeNil())
	})

	It("does not treat a stored empty string as already unset", func() {
		// The pointer exists to keep "" and nil distinguishable: a stored "" is a value that
		// still has to be cleared, not an alias for "unset".
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{MembershipLayout: ptr.To("")}}

		Expect(applyMembershipLayout(rv, nil)).To(BeTrue())
		Expect(rv.Status.MembershipLayout).To(BeNil())
	})
})

// convergenceFixture builds an RV named "rv-1" with the given intended config (Ignored topology,
// FailuresToTolerate fixed at 1, and the given GMDR — gmdr=0 → r2 = 2D+1TB, gmdr=1 → r3 = 3D) and
// a datamesh of `diskful` Diskful members + `tb` TieBreaker members, together with matching RVRs
// (consistent names/nodes, RV controller finalizer, spec.type equal to the member type). It is the
// steady-state starting point for convergence tests.
func convergenceFixture(gmdr byte, diskful, tb int) (*v1alpha1.ReplicatedVolume, []*v1alpha1.ReplicatedVolumeReplica) {
	rv := &v1alpha1.ReplicatedVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "rv-1", UID: "rv-1-uid"},
		Status: v1alpha1.ReplicatedVolumeStatus{
			Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
				Topology:                        v1alpha1.TopologyIgnored,
				FailuresToTolerate:              1,
				GuaranteedMinimumDataRedundancy: gmdr,
				ReplicatedStoragePoolName:       "test-pool",
			},
		},
	}
	var members []v1alpha1.DatameshMember
	var rvrs []*v1alpha1.ReplicatedVolumeReplica
	i := 0
	add := func(mt v1alpha1.DatameshMemberType, rt v1alpha1.ReplicaType) {
		name := v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", uint8(i))
		node := fmt.Sprintf("node-%d", i)
		members = append(members, v1alpha1.DatameshMember{Name: name, NodeName: node, Type: mt})
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1", Type: rt, NodeName: node,
			},
		})
		i++
	}
	for range diskful {
		add(v1alpha1.DatameshMemberTypeDiskful, v1alpha1.ReplicaTypeDiskful)
	}
	for range tb {
		add(v1alpha1.DatameshMemberTypeTieBreaker, v1alpha1.ReplicaTypeTieBreaker)
	}
	rv.Status.Datamesh.Members = members
	return rv, rvrs
}

// diskfulRemovalFixture supplies UpToDate reports for the counted copies so the
// datamesh's removal guards can evaluate redundancy from the same inputs as P5.
func diskfulRemovalFixture(ftt, gmdr byte, diskful, tb int) (*v1alpha1.ReplicatedVolume, []*v1alpha1.ReplicatedVolumeReplica) {
	rv, rvrs := convergenceFixture(gmdr, diskful, tb)
	rv.Status.Configuration.FailuresToTolerate = ftt
	rv.Status.EffectiveLayout.UpToDateVoters = int8(diskful)
	for _, rvr := range rvrs[:diskful] {
		rvr.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{State: v1alpha1.DiskStateUpToDate}
	}
	return rv, rvrs
}

var _ = Describe("P5 diskful removal", func() {
	DescribeTable("chooses mutually exclusive convergence patterns",
		func(ftt, gmdr byte, diskful, tb int, want layoutActionKind) {
			rv, rvrs := diskfulRemovalFixture(ftt, gmdr, diskful, tb)
			action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
			Expect(action.kind).To(Equal(want))
			if want == layoutActionNone {
				Expect(report.status).To(Equal(metav1.ConditionTrue))
			} else {
				Expect(report.status).To(Equal(metav1.ConditionFalse))
				Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
			}
			if want == layoutActionRemoveDiskful {
				Expect(action.removeRVRName).To(Equal(fmt.Sprintf("rv-1-%d", diskful-1)))
			}
		},
		Entry("3D to 2D", byte(0), byte(1), 3, 0, layoutActionRemoveDiskful),
		Entry("3D to 1D", byte(0), byte(0), 3, 0, layoutActionRemoveDiskful),
		Entry("2D to 1D", byte(0), byte(0), 2, 0, layoutActionRemoveDiskful),
		Entry("2D+TB to 1D removes a copy first", byte(0), byte(0), 2, 1, layoutActionRemoveDiskful),
		Entry("1D+TB to 1D finishes through P4", byte(0), byte(0), 1, 1, layoutActionRemoveTieBreaker),
		Entry("extra manual copy at r2", byte(1), byte(0), 3, 1, layoutActionRemoveDiskful),
		Entry("4D to r2 starts through P1", byte(1), byte(0), 4, 0, layoutActionRetypeToTieBreaker),
		Entry("P2 supplies the missing TB", byte(1), byte(0), 2, 0, layoutActionCreateTieBreaker),
		Entry("P3 heals a missing copy", byte(1), byte(1), 2, 0, layoutActionCreateDiskful),
		Entry("P4 removes the extra TB", byte(1), byte(1), 3, 1, layoutActionRemoveTieBreaker),
		Entry("matching layout", byte(0), byte(1), 2, 0, layoutActionNone),
	)

	DescribeTable("filters and orders candidates",
		func(mutate func(*v1alpha1.ReplicatedVolume, []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment, want, reason string) {
			rv, rvrs := diskfulRemovalFixture(0, 1, 4, 0)
			rvas := mutate(rv, rvrs)
			beforeRV := rv.DeepCopy()
			beforeRVRs := make([]*v1alpha1.ReplicatedVolumeReplica, len(rvrs))
			for i, rvr := range rvrs {
				beforeRVRs[i] = rvr.DeepCopy()
			}
			name, refusal := selectSurplusDiskfulCandidate(rv, rvrs, rvas)
			Expect(name).To(Equal(want))
			if reason == "" {
				Expect(refusal).To(BeEmpty())
			} else {
				Expect(refusal).To(ContainSubstring(reason))
			}
			Expect(rv).To(Equal(beforeRV))
			Expect(rvrs).To(Equal(beforeRVRs))
			// Reordering both inputs must not change selection or diagnostics.
			slices.Reverse(rv.Status.Datamesh.Members)
			slices.Reverse(rvrs)
			for range 3 {
				next, nextReason := selectSurplusDiskfulCandidate(rv, rvrs, rvas)
				Expect(next).To(Equal(name))
				Expect(nextReason).To(Equal(refusal))
			}
		},
		Entry("lexicographically last among UpToDate copies", func(_ *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			return nil
		}, "rv-1-3", ""),
		Entry("non-UpToDate wins before name", func(_ *v1alpha1.ReplicatedVolume, rs []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
			return nil
		}, "rv-1-0", ""),
		Entry("last name among copies with no UpToDate report", func(_ *v1alpha1.ReplicatedVolume, rs []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rs[0].Status.BackingVolume = nil
			rs[1].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
			return nil
		}, "rv-1-1", ""),
		Entry("LiminalDiskful is not a candidate", func(rv *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rv.Status.Datamesh.Members[3].Type = v1alpha1.DatameshMemberTypeLiminalDiskful
			return nil
		}, "rv-1-2", ""),
		Entry("ShadowDiskful is not a candidate", func(rv *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rv.Status.Datamesh.Members[3].Type = v1alpha1.DatameshMemberTypeShadowDiskful
			return nil
		}, "rv-1-2", ""),
		Entry("spec must still be Diskful", func(_ *v1alpha1.ReplicatedVolume, rs []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rs[3].Spec.Type = v1alpha1.ReplicaTypeTieBreaker
			return nil
		}, "rv-1-2", ""),
		Entry("member attachment excludes a copy", func(rv *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			rv.Status.Datamesh.Members[3].Attached = true
			return nil
		}, "rv-1-2", ""),
		Entry("active RVA excludes a copy", func(_ *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			return []*v1alpha1.ReplicatedVolumeAttachment{{Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{NodeName: "node-3"}}}
		}, "rv-1-2", ""),
		Entry("deleting RVA does not exclude a copy", func(_ *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			return []*v1alpha1.ReplicatedVolumeAttachment{{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.Now())}, Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{NodeName: "node-3"}}}
		}, "rv-1-3", ""),
		Entry("all attached", func(rv *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			for i := range rv.Status.Datamesh.Members {
				rv.Status.Datamesh.Members[i].Attached = true
			}
			return nil
		}, "", "replica is attached"),
		Entry("no exact Diskful member", func(rv *v1alpha1.ReplicatedVolume, _ []*v1alpha1.ReplicatedVolumeReplica) []*v1alpha1.ReplicatedVolumeAttachment {
			for i := range rv.Status.Datamesh.Members {
				rv.Status.Datamesh.Members[i].Type = v1alpha1.DatameshMemberTypeLiminalDiskful
			}
			return nil
		}, "", "no Diskful members"),
	)

	DescribeTable("uses the datamesh removal guards",
		func(ftt, gmdr byte, zones []string, states []v1alpha1.DiskState, tbZone, reason string) {
			tb := 0
			if tbZone != "" {
				tb = 1
			}
			rv, rvrs := diskfulRemovalFixture(ftt, gmdr, len(states), tb)
			for i, state := range states {
				rvrs[i].Status.BackingVolume.State = state
				// Isolate the last candidate so each refusal proves that guard alone.
				rv.Status.Datamesh.Members[i].Attached = i < len(states)-1
			}
			if len(zones) > 0 {
				rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
				for i, zone := range zones {
					rv.Status.Datamesh.Members[i].Zone = zone
				}
			}
			if tb != 0 {
				rv.Status.Datamesh.Members[len(states)].Zone = tbZone
			}
			subject := rvrs[len(states)-1].Name
			ready, _, message := datamesh.DiskfulRemovalReadiness(rv, rvrs, subject)
			name, refusal := selectSurplusDiskfulCandidate(rv, rvrs, nil)
			if reason == "" {
				Expect(ready).To(BeTrue(), message)
				Expect(name).To(Equal(subject))
				Expect(refusal).To(BeEmpty())
			} else {
				Expect(ready).To(BeFalse())
				Expect(message).To(ContainSubstring(reason))
				Expect(name).To(BeEmpty())
				Expect(refusal).To(ContainSubstring(message))
			}
		},
		Entry("GMDR refuses the last UpToDate copy", byte(0), byte(0), nil,
			[]v1alpha1.DiskState{v1alpha1.DiskStateInconsistent, v1alpha1.DiskStateUpToDate}, "", "last UpToDate copy"),
		Entry("GMDR does not subtract a degraded subject", byte(0), byte(0), nil,
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateInconsistent}, "", ""),
		Entry("GMDR preserves more than the configured minimum", byte(0), byte(1), nil,
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateInconsistent, v1alpha1.DiskStateUpToDate}, "", "would violate GMDR"),
		Entry("FTT refuses at the intended voter count", byte(1), byte(0), nil,
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "", "would violate FTT"),
		Entry("zone GMDR refuses concentration in one surviving zone", byte(0), byte(0), []string{"a", "a", "b"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "", "zone GMDR"),
		Entry("zone GMDR refuses plain 3D to 2D", byte(0), byte(1), []string{"a", "b", "c"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "", "zone GMDR"),
		Entry("zone FTT needs a surviving TB", byte(1), byte(0), []string{"a", "b", "c"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "a", "zone FTT"),
		Entry("zone FTT uses removal, not retype arithmetic", byte(1), byte(0), []string{"a", "b", "c"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "", "zone FTT"),
		Entry("TB in the removed subject zone preserves zone quorum", byte(1), byte(0), []string{"a", "b", "c"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate}, "c", ""),
		Entry("degraded subject does not reduce zone GMDR", byte(1), byte(0), []string{"a", "b", "c"},
			[]v1alpha1.DiskState{v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateUpToDate, v1alpha1.DiskStateInconsistent}, "c", ""),
	)

	DescribeTable("attributes a last-copy refusal only to the GMDR guard",
		func(attached bool, reason string) {
			rv, rvrs := diskfulRemovalFixture(0, 0, 2, 0)
			rvrs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
			rv.Status.Datamesh.Members[1].Attached = attached
			rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessLocal

			ready, _, message := datamesh.DiskfulRemovalReadiness(rv, rvrs, rvrs[1].Name)
			Expect(ready).To(BeFalse())
			Expect(message).To(Equal(reason))
		},
		Entry("attached sole UpToDate subject reports the attachment guard", true,
			"replica is attached, detach required first"),
		Entry("detached sole UpToDate subject reports the last-copy GMDR refusal", false,
			"would lose the last UpToDate copy; would violate GMDR (ADR=0, need > 0)"),
	)

	DescribeTable("reports departures without deleting a second copy",
		func(reverted, active bool, memberType v1alpha1.DatameshMemberType) {
			rv, rvrs := diskfulRemovalFixture(0, 1, 3, 0)
			rvrs[0].DeletionTimestamp = new(metav1.Now()) // manual deletion, not the preferred candidate
			rv.Status.Datamesh.Members[0].Type = memberType
			if reverted {
				rv.Status.Configuration.FailuresToTolerate = 1
			}
			rv.Status.DatameshReplicaRequests = []v1alpha1.ReplicatedVolumeDatameshReplicaRequest{{
				Name: rvrs[0].Name, Message: "datamesh blocked: guardFTTPreserved",
			}}
			if active {
				rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
					Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
					ReplicaType: v1alpha1.ReplicaTypeDiskful, ReplicaName: rvrs[0].Name,
				}}
			}
			for range 2 {
				action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
				Expect(action.kind).To(Equal(layoutActionNone))
				Expect(report.status).To(Equal(metav1.ConditionFalse))
				Expect(report.message).To(ContainSubstring("rv-1-0"))
				Expect(report.message).To(ContainSubstring("datamesh blocked: guardFTTPreserved"))
				if reverted {
					Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
					Expect(report.message).To(ContainSubstring("deletion is not rolled back automatically"))
				} else {
					Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
				}
				layout := computeLayoutReport(rv, rvrs, nil, nil, nil)
				Expect(layout.membershipLayout).To(Equal(new("3D")))
				Expect(layout.converged).To(Equal(report))
			}
		},
		Entry("manual deletion counts until departure", false, false, v1alpha1.DatameshMemberTypeDiskful),
		Entry("active removal still names its subject", false, true, v1alpha1.DatameshMemberTypeDiskful),
		Entry("liminal removal still counts", false, true, v1alpha1.DatameshMemberTypeLiminalDiskful),
		Entry("reverted configuration cannot cancel deletion", true, false, v1alpha1.DatameshMemberTypeDiskful),
		Entry("reverted configuration during removal", true, true, v1alpha1.DatameshMemberTypeDiskful),
	)

	It("waits for an orphan before choosing another copy", func() {
		rv, rvrs := diskfulRemovalFixture(0, 1, 4, 0)
		action, report, _ := computeTargetLayoutAction(rv, rvrs[1:], nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(ContainSubstring("rv-1-0 has no replica object"))
		Expect(report.message).To(ContainSubstring("force-remove"))
	})

	It("reports attached-only as CannotConverge", func() {
		rv, rvrs := diskfulRemovalFixture(0, 1, 3, 0)
		for i := range rv.Status.Datamesh.Members {
			rv.Status.Datamesh.Members[i].Attached = true
		}
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("replica is attached"))
	})

	It("refuses to remove the last UpToDate copy with an actionable report", func() {
		rv, rvrs := diskfulRemovalFixture(0, 0, 2, 0)
		rvrs[0].Status.BackingVolume.State = v1alpha1.DiskStateInconsistent
		rv.Status.Datamesh.Members[0].Attached = true
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("rv-1-1: would lose the last UpToDate copy"))
	})

	DescribeTable("recovers a pending deletion under the actual datamesh guards",
		func(addReplacement bool) {
			rv, rvrs := diskfulRemovalFixture(1, 1, 3, 0)
			rvrs[0].DeletionTimestamp = new(metav1.Now())
			ready, _, message := datamesh.DiskfulRemovalReadiness(rv, rvrs, rvrs[0].Name)
			Expect(ready).To(BeFalse())
			Expect(message).To(ContainSubstring("would violate FTT"))
			if addReplacement {
				// The added copy has joined; the already pending departure remains the only removal.
				rv.Status.Datamesh.Members = append(rv.Status.Datamesh.Members, v1alpha1.DatameshMember{Name: "rv-1-3", Type: v1alpha1.DatameshMemberTypeDiskful})
				rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
					ObjectMeta: metav1.ObjectMeta{Name: "rv-1-3"},
					Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeDiskful},
				})
			} else {
				rv.Status.Configuration.FailuresToTolerate = 0
			}
			ready, _, message = datamesh.DiskfulRemovalReadiness(rv, rvrs, rvrs[0].Name)
			Expect(ready).To(BeTrue(), message)
			action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
			Expect(action.kind).To(Equal(layoutActionNone))
			Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
			Expect(report.message).To(ContainSubstring("rv-1-0 is terminating"))
		},
		Entry("restore the smaller configuration", false),
		Entry("join a replacement under the retained larger configuration", true),
	)

	It("shrinks 3D+TB to 1D one departure at a time, then removes the TB", func() {
		rv, rvrs := diskfulRemovalFixture(0, 0, 3, 1)
		for _, name := range []string{"rv-1-2", "rv-1-1", "rv-1-3"} {
			action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
			Expect(action.removeRVRName).To(Equal(name))
			if name == "rv-1-3" {
				Expect(action.kind).To(Equal(layoutActionRemoveTieBreaker))
			} else {
				Expect(action.kind).To(Equal(layoutActionRemoveDiskful))
			}
			findRVRByName(rvrs, name).DeletionTimestamp = new(metav1.Now())
			action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
			Expect(action.kind).To(Equal(layoutActionNone))
			Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
			// Only the datamesh leaving completes the removal, not the deletion timestamp.
			rv.Status.Datamesh.Members = slices.DeleteFunc(rv.Status.Datamesh.Members, func(m v1alpha1.DatameshMember) bool { return m.Name == name })
			rvrs = slices.DeleteFunc(rvrs, func(rvr *v1alpha1.ReplicatedVolumeReplica) bool { return rvr.Name == name })
		}
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.message).To(Equal("layout converged: 1D"))
	})

	It("keeps TB replacement ahead of a matching-count diskful departure", func() {
		rv, rvrs := diskfulRemovalFixture(1, 0, 2, 1)
		rvrs[0].DeletionTimestamp = new(metav1.Now())
		rvrs[2].DeletionTimestamp = new(metav1.Now())
		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateTieBreaker))
	})

	It("leaves a genuine deficit and a pending copy to P3", func() {
		rv, rvrs := diskfulRemovalFixture(1, 1, 2, 0)
		rvrs[0].DeletionTimestamp = new(metav1.Now())
		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{ObjectMeta: metav1.ObjectMeta{Name: "rv-1-2"}, Spec: v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeDiskful}})
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(ContainSubstring("diskful replica creation pending"))
	})
})

// promotionLayoutFixture has the current connected reports required to reserve
// the sole tie-breaker for the three-node conversion.
func promotionLayoutFixture() (*v1alpha1.ReplicatedVolume, []*v1alpha1.ReplicatedVolumeReplica) {
	rv, rvrs := convergenceFixture(1, 2, 1)
	rv.Status.DatameshRevision = 10
	rv.Status.Datamesh.Quorum = 2
	rv.Status.Datamesh.QuorumMinimumRedundancy = 1
	for i, rvr := range rvrs {
		rvr.Status.DatameshRevision = 10
		rvr.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredType, Status: metav1.ConditionTrue}}
		if i < 2 {
			rvr.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{State: v1alpha1.DiskStateUpToDate}
		}
		for _, peer := range rvrs {
			if peer != rvr {
				rvr.Status.Peers = append(rvr.Status.Peers, v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{Name: peer.Name, ConnectionState: v1alpha1.ConnectionStateConnected})
			}
		}
	}
	return rv, rvrs
}

var _ = Describe("computeTargetLayoutAction", func() {
	It("takes no action when converged (2D+1TB at r2)", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("P1: plans a retype for 3D at an r2 config, picking the lexicographically last RVR", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("P1: is idempotent while a retype is already requested (spec flipped, no transition yet)", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		// Simulate a previous pass: one Diskful member's RVR already retyped to TieBreaker,
		// but the member type has not changed yet and no membership transition exists.
		rvrs[2].Spec.Type = v1alpha1.ReplicaTypeTieBreaker

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("retype to tie-breaker requested: have 3D, want 2D+1TB"))
	})

	// ── №1: ANY pending retype blocks Converged (configuration flip-flop) ─────
	//
	// The gate of step 3 does not depend on a tie-breaker deficit: a retype whose spec.type is
	// already flipped is in flight no matter what the intended layout says, and Converged
	// ("actual matches intended and nothing is moving") would be a lie while it runs. The
	// deficit branch keeps its own message — see "P1: is idempotent while a retype is already
	// requested" above.

	It("reports Converging while a retype is pending even when the layout already matches intended", func() {
		// Flip-flop: the class was switched to r2, convergence flipped one RVR's spec.type to
		// TieBreaker, and the class was switched back to r3 before the DMTE dispatched. The
		// member is still Diskful, so the counted layout (3D) equals the intended one.
		rv, rvrs := convergenceFixture(1, 3, 0) // r3 config wants 3D, actual 3D
		rvrs[2].Spec.Type = v1alpha1.ReplicaTypeTieBreaker

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		// "have 3D, want 3D" would say nothing, so the message names the pending replica.
		Expect(report.message).To(Equal(
			"retype to tie-breaker pending on rv-1-2: the layout already matches the intended one (3D); " +
				"likely a reverted configuration change, and the retype is not rolled back automatically"))
	})

	It("reports Converged for the same layout once no retype is pending", func() {
		// Control for the test above: step 5 stays reachable — only the in-flight retype
		// (not the r3 layout itself) blocks Converged.
		rv, rvrs := convergenceFixture(1, 3, 0)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
		Expect(report.message).To(Equal("layout converged: 3D"))
	})

	It("names the pending replica when the layout differs but has no tie-breaker deficit", func() {
		// 3D+1TB at an r2 config with a second retype flipped by hand: there is no tie-breaker
		// deficit, so the deficit branch does not apply, yet have/want do differ here.
		rv, rvrs := convergenceFixture(0, 3, 1)
		rvrs[2].Spec.Type = v1alpha1.ReplicaTypeTieBreaker

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"retype to tie-breaker pending on rv-1-2: have 3D+1TB, want 2D+1TB"))
	})

	It("P1: is a no-op while a membership transition is active", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{
			{
				Type:            v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType,
				FromReplicaType: v1alpha1.ReplicaTypeDiskful,
				ToReplicaType:   v1alpha1.ReplicaTypeTieBreaker,
			},
		}
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("layout transition in progress: have 3D, want 2D+1TB"))
	})

	It("P1: excludes attached replicas (member.Attached) from candidates", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		// The lexicographically last diskful member is attached → the next one is chosen.
		rv.Status.Datamesh.Members[2].Attached = true
		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1)))
	})

	It("P1: excludes replicas with an active RVA on their node", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		rvas := []*v1alpha1.ReplicatedVolumeAttachment{{
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{ReplicatedVolumeName: "rv-1", NodeName: "node-2"},
		}}
		action, _, _ := computeTargetLayoutAction(rv, rvrs, rvas, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1)))
	})

	It("P1: reports CannotConverge when all diskful replicas are attached", func() {
		rv, rvrs := convergenceFixture(0, 3, 0)
		for i := range rv.Status.Datamesh.Members {
			rv.Status.Datamesh.Members[i].Attached = true
		}
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("all diskful replicas are attached"))
	})

	It("P1: excludes TransZonal candidates whose zone holds more than one diskful voter", func() {
		// 4D TransZonal at an r2 config: zone-b and zone-c hold one voter each, zone-a holds two.
		// Only the single-voter zones may host a tie-breaker, so the lexicographically last
		// admissible replica (rv-1-1, zone-c) wins over the later-named zone-a replicas.
		rv, rvrs := convergenceFixture(0, 4, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		rv.Status.Datamesh.Members[0].Zone = "zone-b"
		rv.Status.Datamesh.Members[1].Zone = "zone-c"
		rv.Status.Datamesh.Members[2].Zone = "zone-a"
		rv.Status.Datamesh.Members[3].Zone = "zone-a"

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1)))
	})

	It("P1: reports CannotConverge when no zone can host a tie-breaker", func() {
		// 3D TransZonal, all diskful voters share one zone → no admissible candidate.
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		for i := range rv.Status.Datamesh.Members {
			rv.Status.Datamesh.Members[i].Zone = "zone-a"
		}
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("without violating zone placement"))
	})

	It("P1: excludes Zonal candidates outside the primary (max voter count) zone", func() {
		// Degenerate Zonal layout (e.g. after manual ops/adopt): two voters in zone-a, one in
		// zone-b. A Zonal tie-breaker gain must land in the primary zone (guardZonalSameZone), so
		// the minority-zone replica is skipped even though it is the lexicographically last name.
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyZonal
		rv.Status.Datamesh.Members[0].Zone = "zone-a" // primary zone (2 voters)
		rv.Status.Datamesh.Members[1].Zone = "zone-a"
		rv.Status.Datamesh.Members[2].Zone = "zone-b" // minority zone (1 voter)

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1)))
	})

	It("P1: reports CannotConverge when only a minority-zone Zonal candidate remains", func() {
		// Both primary-zone (zone-a) replicas are attached; the only free replica is in the
		// minority zone (zone-b), which a Zonal tie-breaker may not join → no admissible candidate.
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyZonal
		rv.Status.Datamesh.Members[0].Zone = "zone-a"
		rv.Status.Datamesh.Members[0].Attached = true
		rv.Status.Datamesh.Members[1].Zone = "zone-a"
		rv.Status.Datamesh.Members[1].Attached = true
		rv.Status.Datamesh.Members[2].Zone = "zone-b"

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("without violating zone placement"))
	})

	It("P2: plans a tie-breaker creation for 2D at an r2 config", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateTieBreaker))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("P2: is idempotent while a tie-breaker RVR already exists but is not yet a member", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		// A TieBreaker RVR was created in a previous pass but has not joined the datamesh yet.
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)},
			Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{ReplicatedVolumeName: "rv-1", Type: v1alpha1.ReplicaTypeTieBreaker},
		})
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("tie-breaker creation pending: have 2D, want 2D+1TB"))
	})

	It("P5: trims an extra copy added by hand (4D+1TB at an r2 config)", func() {
		rv, rvrs := diskfulRemovalFixture(1, 0, 4, 1)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveDiskful))
		Expect(action.removeRVRName).To(Equal("rv-1-3"))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	// ── №9: the scheduler's verdict on a pending tie-breaker ──────────────────

	// pendingTBRVR appends a TieBreaker RVR with the given ID that is not yet a datamesh
	// member, carrying the given Scheduled condition (status/reason/message) at the given
	// observed generation relative to the RVR generation.
	pendingTBRVR := func(
		rvrs []*v1alpha1.ReplicatedVolumeReplica,
		id uint8,
		cond *metav1.Condition,
	) []*v1alpha1.ReplicatedVolumeReplica {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", id),
				Generation: 3,
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1", Type: v1alpha1.ReplicaTypeTieBreaker,
			},
		}
		if cond != nil {
			rvr.Status.Conditions = []metav1.Condition{*cond}
		}
		return append(rvrs, rvr)
	}
	scheduledCond := func(status metav1.ConditionStatus, reason, message string, observedGeneration int64) *metav1.Condition {
		return &metav1.Condition{
			Type: v1alpha1.ReplicatedVolumeReplicaCondScheduledType, Status: status,
			Reason: reason, Message: message, ObservedGeneration: observedGeneration,
		}
	}

	It("P2: reports CannotConverge when the pending tie-breaker has a CURRENT Scheduled=False", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("no eligible node available"))
	})

	It("P2: reports Converging when the pending tie-breaker has no Scheduled condition yet", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, nil)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("tie-breaker creation pending: have 2D, want 2D+1TB"))
	})

	It("P2: reports Converging when Scheduled=False is stale (scheduler has not re-evaluated)", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 2)) // generation is 3 → stale

		_, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("P2: reports Converging when Scheduled is Unknown (no verdict yet)", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, scheduledCond(metav1.ConditionUnknown,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForReplicatedVolume, "waiting", 3))

		_, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("P2: returns to Converging once the pending tie-breaker becomes Scheduled=True", func() {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, scheduledCond(metav1.ConditionTrue,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonScheduled, "", 3))

		_, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	// ── №17: deletion ─────────────────────────────────────────────────────────

	It("reports Unknown/VolumeDeleting and takes no action while the RV is being deleted", func() {
		rv, rvrs := convergenceFixture(0, 3, 0) // would otherwise plan a P1 retype
		now := metav1.Now()
		rv.DeletionTimestamp = &now

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionUnknown))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonVolumeDeleting))
		Expect(report.message).To(Equal("volume is being deleted; layout convergence suspended"))
	})

	// ── №19: preselection mirrors the lose-side zone FTT guard ────────────────

	It("P1: picks a TransZonal candidate whose retype keeps every zone loss survivable", func() {
		// 3D in three zones at an r2 config: the post-state 2D+1TB survives losing any
		// zone, so the lexicographically last replica is admissible.
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		rv.Status.Datamesh.Members[0].Zone = "zone-a"
		rv.Status.Datamesh.Members[1].Zone = "zone-b"
		rv.Status.Datamesh.Members[2].Zone = "zone-c"

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))
		Expect(action.retypeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)))
	})

	It("P1: reports CannotConverge for a TransZonal 2-zone 2D+1D layout (dispatch would stay blocked)", func() {
		// zone-a holds 2D, zone-b holds 1D. The zone-b replica passes the gain-side TB
		// placement check, but retyping it leaves 0D+1TB when zone-a is lost, so the
		// lose-side guard would block the transition forever. Report it honestly instead
		// of flipping the spec and waiting for a dispatch that never happens.
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.Configuration.Topology = v1alpha1.TopologyTransZonal
		rv.Status.Datamesh.Members[0].Zone = "zone-a"
		rv.Status.Datamesh.Members[1].Zone = "zone-a"
		rv.Status.Datamesh.Members[2].Zone = "zone-b"

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("zone would lose quorum"))
	})

	// ── №4: tie-breaker replacement (strict create-first) ─────────────────────
	//
	// A tie-breaker whose RVR is being deleted is still a datamesh member (its finalizer holds
	// it) and still counted by the raw layout, but the datamesh will not release it before an
	// operational replacement exists (guardTBSufficient). The replacement deficit is therefore
	// computed separately, over non-deleting tie-breakers. One test per row of the state table.

	// markDeleting stamps a deletion timestamp on the named RVR, as the API server does when the
	// object is deleted while a finalizer still holds it.
	markDeleting := func(rvrs []*v1alpha1.ReplicatedVolumeReplica, name string) {
		now := metav1.Now()
		rvr := findRVRByName(rvrs, name)
		Expect(rvr).NotTo(BeNil())
		rvr.DeletionTimestamp = &now
	}

	It("P2: a terminating pending tie-breaker does not hold back the creation", func() {
		// A tie-breaker RVR that never joined and is now being deleted will never satisfy the
		// deficit — waiting for it would stall the heal until it is finalized.
		rv, rvrs := convergenceFixture(0, 2, 0)
		rvrs = pendingTBRVR(rvrs, 2, nil)
		now := metav1.Now()
		rvrs[len(rvrs)-1].DeletionTimestamp = &now

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateTieBreaker))
	})

	It("replacement: creates one when the only tie-breaker is terminating", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateTieBreaker))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-2 is terminating: creating a replacement (have 2D+1TB, want 2D+1TB)"))
	})

	It("replacement: reports Converging while the replacement RVR is created but not a member", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		rvrs = pendingTBRVR(rvrs, 3, nil)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-2 is terminating: replacement tie-breaker creation pending (have 2D+1TB, want 2D+1TB)"))
	})

	It("replacement: reports CannotConverge when no free eligible node can host it", func() {
		// Every eligible node is occupied (the terminating tie-breaker still holds its own), so
		// the scheduler cannot place the replacement. Strict create-first: the old tie-breaker
		// keeps working, the replacement RVR stays pending and is placed once a node frees up.
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		rvrs = pendingTBRVR(rvrs, 3, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-2 is terminating: cannot place a replacement (have 2D+1TB, want 2D+1TB): " +
				"rv-1-3: no eligible node available"))
	})

	It("replacement: a stale Scheduled=False on the replacement is not a verdict", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		rvrs = pendingTBRVR(rvrs, 3, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 2)) // generation is 3 → stale

		_, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	It("replacement: reports Converging once the replacement joined the datamesh (raw 2D+2TB)", func() {
		// Covers both "member but not operational yet" and "operational": whether the old
		// tie-breaker may be released is the DMTE guard's decision, convergence only reports.
		rv, rvrs := convergenceFixture(0, 2, 2)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-2 is terminating: its replacement joined the datamesh, " +
				"waiting for it to leave (have 2D+2TB, want 2D+1TB)"))

		// status.membershipLayout stays raw and honest during the replacement window.
		Expect(computeLayoutReport(rv, rvrs, nil, nil, nil).membershipLayout).To(Equal(ptr.To("2D+2TB")))
	})

	It("replacement: a terminating tie-breaker the layout does not need is just awaited", func() {
		// r3 (3D) with a leftover tie-breaker: nothing to create, the departure is legitimate
		// (TB_min=0 for an odd diskful count) and simply in progress.
		rv, rvrs := convergenceFixture(1, 3, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-3 is terminating: waiting for it to leave the datamesh (have 3D+1TB, want 3D)"))
	})

	It("replacement: reports Converged once the old tie-breaker has left (2D+1TB)", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("replacement: a tie-breaker member whose RVR is gone is left to the orphan path", func() {
		// No RVR at all is not a graceful departure: the datamesh force-removes the orphan
		// (no tie-breaker guard is involved), and the plain P2 deficit then heals the layout.
		// Creating a replacement in parallel would race with the force-removal.
		rv, rvrs := convergenceFixture(0, 2, 1)
		rvrs = rvrs[:2] // the tie-breaker RVR vanished together with its node

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("replacement: a terminating Diskful replica does not trigger a tie-breaker replacement", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 0))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(ContainSubstring("rv-1-0"))
		Expect(report.message).To(ContainSubstring("deletion is not rolled back automatically"))
	})

	It("replacement: an active layout-changing transition still wins over the deficit", func() {
		// The old tie-breaker's RemoveReplica is running — the departure is in flight, nothing
		// to plan this pass.
		rv, rvrs := convergenceFixture(0, 2, 2)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica,
			ReplicaType: v1alpha1.ReplicaTypeTieBreaker,
		}}

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(Equal("layout transition in progress: have 2D+2TB, want 2D+1TB"))
	})

	It("replacement: a pending retype defers the replacement (step 3 wins over step 4)", func() {
		// Both a terminating tie-breaker and a retype flipped by hand (convergence itself never
		// requests a retype at an already-converged layout). Step 3 wins: the report stays
		// honest and no replacement is created while another layout change is in flight.
		rv, rvrs := convergenceFixture(0, 2, 1)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		rvrs[0].Spec.Type = v1alpha1.ReplicaTypeTieBreaker

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(HavePrefix("retype to tie-breaker pending on rv-1-0:"))
	})

	It("replacement: a surplus beyond the departure is awaited, not removed in parallel", func() {
		// 2D+3TB with one terminating leaves two tie-breakers for an r2 layout. The departure
		// already reduces the count, so the replacement step owns the pass and P4 does not take a
		// second tie-breaker away on top of it; the leftover one goes on the pass after.
		rv, rvrs := convergenceFixture(0, 2, 3)
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-2 is terminating: waiting for it to leave the datamesh (have 2D+3TB, want 2D+1TB)"))
	})

	It("replacement: a wrong diskful count heals the copy first, no replacement is created", func() {
		// The copy deficit outranks the departure: data recovery ahead of quorum arithmetic.
		rv, rvrs := convergenceFixture(1, 2, 1) // r3 config wants 3D
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("creating diskful replica: have 2D+1TB, want 3D"))
	})

	It("4D at an r2 config: plans one P1 retype, then a P5 removal at 3D+1TB", func() {
		// One retype fills the single tie-breaker deficit; P5 then trims the extra copy.
		rv4, rvrs4 := convergenceFixture(0, 4, 0)
		action, _, _ := computeTargetLayoutAction(rv4, rvrs4, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToTieBreaker))

		rv3, rvrs3 := diskfulRemovalFixture(1, 0, 3, 1)
		action, report, _ := computeTargetLayoutAction(rv3, rvrs3, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveDiskful))
		Expect(action.removeRVRName).To(Equal("rv-1-2"))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})

	// ── P3 heal: diskful deficit (self-heal) ──────────────────────────────────
	//
	// A lost diskful member is healed by creating a replacement replica, exactly the way an
	// operator did it by hand. The whitelist criterion is that REPEATING the action provably ends
	// in the intended layout, which is what separates the three tie-breaker cases below.

	// pendingDiskfulRVR appends a Diskful RVR with the given ID that the layout does not count
	// yet (either no member at all, or a member of a type outside the diskful layout), carrying
	// the given Scheduled condition.
	pendingDiskfulRVR := func(
		rvrs []*v1alpha1.ReplicatedVolumeReplica,
		id uint8,
		cond *metav1.Condition,
	) []*v1alpha1.ReplicatedVolumeReplica {
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", id),
				Generation: 3,
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: "rv-1", Type: v1alpha1.ReplicaTypeDiskful,
			},
		}
		if cond != nil {
			rvr.Status.Conditions = []metav1.Condition{*cond}
		}
		return append(rvrs, rvr)
	}

	It("heals a lost copy when the tie-breaker count already matches (2D at an r3 config)", func() {
		rv, rvrs := convergenceFixture(1, 2, 0) // r3 config wants 3D, one copy is gone
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("creating diskful replica: have 2D, want 3D"))
	})

	It("heals a lost copy when a tie-breaker is missing too (1D at an r2 config, r1→r2)", func() {
		// Copies before quorum arithmetic: the copy is added now, and the tie-breaker deficit is
		// picked up by the tie-breaker pattern on a later pass. Repetition reaches 2D+1TB.
		rv, rvrs := convergenceFixture(0, 1, 0) // r2 config wants 2D+1TB, actual 1D
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		Expect(report.message).To(Equal("creating diskful replica: have 1D, want 2D+1TB"))
	})

	It("promotes the existing tie-breaker for healthy three-node R2 to R3", func() {
		rv, rvrs := promotionLayoutFixture()
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRetypeToDiskful))
		Expect(action.retypeRVRName).To(Equal("rv-1-2"))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("promoting tie-breaker rv-1-2 in place: have 2D+1TB, want 3D"))
	})

	It("heals a copy deficit at one copy and a tie-breaker (1D+1TB at an r3 config)", func() {
		// A copy lost while the upsize was running: the same path, no separate recipe.
		rv, rvrs := convergenceFixture(1, 1, 1)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		Expect(report.message).To(Equal("creating diskful replica: have 1D+1TB, want 3D"))
	})

	It("does not issue a second copy while one is in flight (member absent)", func() {
		rv, rvrs := convergenceFixture(1, 2, 0)
		rvrs = pendingDiskfulRVR(rvrs, 2, nil)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("diskful replica creation pending: have 2D, want 3D"))
	})

	It("issues only ONE copy for a double deficit (1D at an r3 config, r1→r3)", func() {
		// The gate is "at least one in flight", not "one per missing copy" as it is for
		// tie-breakers: a second replica would occupy a node and reserve capacity for nothing
		// while the datamesh serialises the joins anyway.
		rv, rvrs := convergenceFixture(1, 1, 0) // r3 config wants 3D, actual 1D → deficit of 2
		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))

		rvrs = pendingDiskfulRVR(rvrs, 1, nil)
		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone), "a deficit of two must not put two replicas in flight")
		Expect(report.message).To(Equal("diskful replica creation pending: have 1D, want 3D"))
	})

	It("does not count a liminal diskful member as in flight (it is already in the layout)", func() {
		// D∅ votes without a disk and is counted by the layout, so a volume whose last copy is
		// liminal is converged, not healing.
		rv, rvrs := convergenceFixture(1, 3, 0)
		rv.Status.Datamesh.Members[2].Type = v1alpha1.DatameshMemberTypeLiminalDiskful

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverged))
	})

	It("counts a vestibule as in flight and does not add a second copy", func() {
		// The vestibule (member Access, replica Diskful) is the legal first step of an
		// add-diskful plan that raises quorum. Counting in flight by MEMBERSHIP ("the replica is
		// not a member") would miss it, the layout would not count it either, and convergence
		// would create a copy too many, requiring P5 removal after an unnecessary resync.
		rv, rvrs := convergenceFixture(1, 3, 0)
		rv.Status.Datamesh.Members[2].Type = v1alpha1.DatameshMemberTypeAccess

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("retype to diskful pending on rv-1-2: have 2D, want 3D"))
	})

	It("reports a pending Access-to-Diskful retype even when the layout already matches", func() {
		// Empty TB reservations can be cancelled after a target reversal. An Access
		// vestibule still represents a copy in flight and must block Converged.
		rv, rvrs := convergenceFixture(0, 3, 1)
		rv.Status.Datamesh.Members[2].Type = v1alpha1.DatameshMemberTypeAccess // actual 2D+1TB

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"retype to diskful pending on rv-1-2: the layout already matches the intended one (2D+1TB); " +
				"likely a reverted configuration change, and the retype is not rolled back automatically"))
	})

	It("does not let a terminating diskful replica hold back the heal", func() {
		// A replica on its way out will never satisfy the deficit; waiting for it would stall the
		// heal until its finalizer clears.
		rv, rvrs := convergenceFixture(1, 2, 0)
		rvrs = pendingDiskfulRVR(rvrs, 2, nil)
		now := metav1.Now()
		rvrs[len(rvrs)-1].DeletionTimestamp = &now

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
	})

	It("reports CannotConverge with the scheduler's summary when the copy cannot be placed", func() {
		rv, rvrs := convergenceFixture(1, 2, 0)
		rvrs = pendingDiskfulRVR(rvrs, 2, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(Equal(
			"cannot place diskful replica (have 2D, want 3D): rv-1-2: no eligible node available"))
	})

	It("distinguishes waiting for a resync slot from waiting for the scheduler", func() {
		// The limiter defers placement as Scheduled=Unknown/WaitingForResyncSlot, which is not a
		// verdict: the reason stays Converging (waiting for a slot IS progress), but the message
		// has to name the wait or it reads as a scheduler that cannot place the copy.
		rv, rvrs := convergenceFixture(1, 2, 0)
		rvrs = pendingDiskfulRVR(rvrs, 2, scheduledCond(metav1.ConditionUnknown,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonWaitingForResyncSlot,
			"placement deferred until a resync slot frees up", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"diskful replica rv-1-2 is waiting for a free resync slot: have 2D, want 3D"))
	})

	It("reports Converging when the in-flight copy has no scheduler verdict yet", func() {
		rv, rvrs := convergenceFixture(1, 2, 0)
		rvrs = pendingDiskfulRVR(rvrs, 2, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 2)) // generation is 3 → stale, not a verdict

		_, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("diskful replica creation pending: have 2D, want 3D"))
	})

	It("never reports Converged while an unplaceable copy is in flight (flip-flop)", func() {
		// The configuration was widened to r3, the copy was created, nothing could host it, and
		// the configuration was switched back to r2. The counts now match by accident. Reporting
		// Converged here would hide pending work: when a node appears the copy joins,
		// overshoots to 3D+1TB and requires P5 removal after an unnecessary resync.
		rv, rvrs := convergenceFixture(0, 2, 1) // r2 config, actual 2D+1TB
		rvrs = pendingDiskfulRVR(rvrs, 3, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).NotTo(Equal(metav1.ConditionTrue))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(Equal(
			"cannot place diskful replica (have 2D+1TB, want 2D+1TB): rv-1-3: no eligible node available"))
	})

	It("never reports Converged while a copy with no verdict is in flight (flip-flop)", func() {
		rv, rvrs := convergenceFixture(0, 2, 1)
		rvrs = pendingDiskfulRVR(rvrs, 3, nil)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		// "have 2D+1TB, want 2D+1TB" would say nothing, so the message names the replica.
		Expect(report.message).To(Equal(
			"diskful replica creation pending on rv-1-3: the layout already matches the intended one (2D+1TB); " +
				"likely a reverted configuration change, and the replica is not removed automatically"))
	})

	It("heals the copy first when a tie-breaker is leaving at the same time", func() {
		// The tie-breaker replacement domain declines while the copy count is wrong, so data
		// recovery runs ahead of quorum arithmetic: the copy is added, the counts level, and the
		// still-counted leaving tie-breaker is replaced on a later pass.
		rv, rvrs := convergenceFixture(0, 1, 1) // r2 config wants 2D+1TB, actual 1D+1TB
		markDeleting(rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 1))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionCreateDiskful))
		Expect(report.message).To(Equal("creating diskful replica: have 1D+1TB, want 2D+1TB"))
	})

	// ── P4: the surplus tie-breaker is removed (the second half of the upsize r2→r3) ──
	//
	// The copies match the configuration and a tie-breaker is left over. This is the one deletion
	// convergence performs — a tie-breaker holds no data and P2 creates one back on demand — and it
	// waits until every counted copy is UpToDate, because quorum arithmetic alone would release the
	// tie-breaker the moment the new copy JOINS, long before its resync ends.

	// upToDate publishes how many counted copies are UpToDate — status.effectiveLayout.upToDateVoters,
	// the very count the resync limiter reads and P4's synchronisation gate reads back.
	upToDate := func(rv *v1alpha1.ReplicatedVolume, n int) {
		rv.Status.EffectiveLayout.UpToDateVoters = int8(n)
	}

	// makeTieBreakerOperational marks the named tie-breaker RVR as a WORKING one: it has applied the
	// current datamesh revision, its DRBD is configured for its current spec, and it reports a
	// Connected connection to every data-bearing peer (datamesh.IsTieBreakerOperational). Fixtures
	// carry no status at all, so every tie-breaker starts out non-operational.
	makeTieBreakerOperational := func(
		rv *v1alpha1.ReplicatedVolume, rvrs []*v1alpha1.ReplicatedVolumeReplica, name string,
	) {
		rvr := findRVRByName(rvrs, name)
		Expect(rvr).NotTo(BeNil())
		rvr.Generation = 1
		rvr.Status.DatameshRevision = rv.Status.DatameshRevision
		rvr.Status.Conditions = []metav1.Condition{{
			Type:               v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredType,
			Status:             metav1.ConditionTrue,
			Reason:             v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredReasonConfigured,
			ObservedGeneration: 1,
		}}
		rvr.Status.Peers = nil
		for i := range rv.Status.Datamesh.Members {
			m := &rv.Status.Datamesh.Members[i]
			if !m.Type.ConnectsToAllPeers() {
				continue
			}
			rvr.Status.Peers = append(rvr.Status.Peers, v1alpha1.ReplicatedVolumeReplicaStatusPeerStatus{
				Name:            m.Name,
				ConnectionState: v1alpha1.ConnectionStateConnected,
			})
		}
	}

	It("P4: removes the surplus tie-breaker once every copy is UpToDate (3D+1TB at an r3 config)", func() {
		rv, rvrs := convergenceFixture(1, 3, 1)
		upToDate(rv, 3)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveTieBreaker))
		Expect(action.removeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3)))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal("removing surplus tie-breaker rv-1-3: have 3D+1TB, want 3D"))
	})

	It("P4: waits for the new copy to synchronize before taking the tie-breaker away", func() {
		// The guard that quorum does not provide. With two copies of the data out of three the
		// volume still needs the tie-breaker; releasing it here would trade redundancy for a
		// layout that merely LOOKS right.
		rv, rvrs := convergenceFixture(1, 3, 1)
		upToDate(rv, 2)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionFalse))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"waiting for the diskful copies to synchronize before removing a surplus tie-breaker " +
				"(2 of 3 UpToDate): have 3D+1TB, want 3D"))
	})

	It("P4: removes a surplus tie-breaker at an unchanged configuration (2D+2TB at an r2 config)", func() {
		// The pattern is written over a tie-breaker SURPLUS, not over the special case "none is
		// intended", so a second tie-breaker left behind by manual operations converges too.
		rv, rvrs := convergenceFixture(0, 2, 2)
		upToDate(rv, 2)

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveTieBreaker))
		Expect(action.removeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3)))
		Expect(report.message).To(Equal("removing surplus tie-breaker rv-1-3: have 2D+2TB, want 2D+1TB"))
	})

	It("P4: parts with a tie-breaker that is not operational before a working one", func() {
		// rv-1-3 would win by name; it works, and rv-1-2 does not, so the volume keeps the better
		// of the two.
		rv, rvrs := convergenceFixture(0, 2, 2)
		upToDate(rv, 2)
		makeTieBreakerOperational(rv, rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3))

		action, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveTieBreaker))
		Expect(action.removeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)))
	})

	It("P4: picks the lexicographically last tie-breaker when they are alike", func() {
		// Determinism is the point: a second pass must land on the same candidate, or convergence
		// would delete tie-breakers in turn.
		rv, rvrs := convergenceFixture(0, 2, 2)
		upToDate(rv, 2)
		makeTieBreakerOperational(rv, rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2))
		makeTieBreakerOperational(rv, rvrs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3))

		first, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		second, _, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(first.removeRVRName).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3)))
		Expect(second.removeRVRName).To(Equal(first.removeRVRName))
	})

	It("P4: waits for an attached tie-breaker to detach instead of calling it terminal", func() {
		// guardNotAttached would block the Leave. That is a transient state, and "a human is
		// needed" would be the wrong thing to tell the operator about it.
		rv, rvrs := convergenceFixture(1, 3, 1)
		upToDate(rv, 3)
		rv.Status.Datamesh.Members[3].Attached = true

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"surplus tie-breaker rv-1-3 is attached: waiting for it to detach (have 3D+1TB, want 3D)"))
	})

	It("P4: waits for an orphaned surplus tie-breaker to be force-removed", func() {
		// A member without a replica object is force-removed by the datamesh on its own. Deleting
		// a working tie-breaker in parallel would take the count below the intended one.
		rv, rvrs := convergenceFixture(0, 2, 2)
		upToDate(rv, 2)
		rvrs = rvrs[:3] // rv-1-3's replica vanished with its node

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-3 has no replica: waiting for the datamesh to force-remove it (have 2D+2TB, want 2D+1TB)"))
	})

	It("does not reserve the TB while a fourth replica is already in flight", func() {
		// The in-flight copy owns the deficit through the add-first path; it is reported, not
		// removed, even when it cannot be placed.
		rv, rvrs := promotionLayoutFixture()
		rvrs = pendingDiskfulRVR(rvrs, 3, scheduledCond(metav1.ConditionFalse,
			v1alpha1.ReplicatedVolumeReplicaCondScheduledReasonSchedulingFailed,
			"no eligible node available", 3))

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonCannotConverge))
		Expect(report.message).To(Equal(
			"cannot place diskful replica (have 2D+1TB, want 3D): rv-1-3: no eligible node available"))
	})

	It("P4: an active membership transition still wins over the removal", func() {
		rv, rvrs := convergenceFixture(1, 3, 1)
		upToDate(rv, 3)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			ReplicaType: v1alpha1.ReplicaTypeDiskful,
		}}

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(Equal("layout transition in progress: have 3D+1TB, want 3D"))
	})

	It("P4: a retype requested by hand still wins over the removal", func() {
		rv, rvrs := convergenceFixture(1, 3, 1)
		upToDate(rv, 3)
		rvrs[0].Spec.Type = v1alpha1.ReplicaTypeTieBreaker

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(HavePrefix("retype to tie-breaker pending on rv-1-0:"))
	})

	It("finishes an older add-first upsize whose extra diskful replica is already placed", func() {
		// The composition of P3 and P4, one pass per row. Neither pattern knows about the other:
		// the copy deficit is a copy deficit, and the leftover tie-breaker is a surplus.
		before, beforeRVRs := convergenceFixture(1, 2, 1)
		upToDate(before, 2)
		beforeRVRs = pendingDiskfulRVR(beforeRVRs, 3, nil)
		beforeRVRs[3].Spec.NodeName = "node-3"
		action, _, _ := computeTargetLayoutAction(before, beforeRVRs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))

		// The copy joined but is still resyncing.
		joined, joinedRVRs := convergenceFixture(1, 3, 1)
		upToDate(joined, 2)
		action, report, _ := computeTargetLayoutAction(joined, joinedRVRs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(ContainSubstring("waiting for the diskful copies to synchronize"))

		// Resync finished → the tie-breaker goes.
		synced, syncedRVRs := convergenceFixture(1, 3, 1)
		upToDate(synced, 3)
		action, _, _ = computeTargetLayoutAction(synced, syncedRVRs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionRemoveTieBreaker))

		// It is leaving — the replacement step owns the window and creates nothing.
		leaving, leavingRVRs := convergenceFixture(1, 3, 1)
		upToDate(leaving, 3)
		markDeleting(leavingRVRs, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3))
		action, report, _ = computeTargetLayoutAction(leaving, leavingRVRs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(Equal(
			"tie-breaker rv-1-3 is terminating: waiting for it to leave the datamesh (have 3D+1TB, want 3D)"))

		// It left.
		after, afterRVRs := convergenceFixture(1, 3, 0)
		upToDate(after, 3)
		action, report, _ = computeTargetLayoutAction(after, afterRVRs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionTrue))
		Expect(report.message).To(Equal("layout converged: 3D"))
	})

	It("takes no action while a membership transition is already moving the layout", func() {
		rv, rvrs := convergenceFixture(1, 2, 0)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{{
			Type:        v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica,
			ReplicaType: v1alpha1.ReplicaTypeDiskful,
		}}

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.message).To(Equal("layout transition in progress: have 2D, want 3D"))
	})

	It("takes no action while the volume is being deleted", func() {
		rv, rvrs := convergenceFixture(1, 2, 0)
		now := metav1.Now()
		rv.DeletionTimestamp = &now

		action, report, _ := computeTargetLayoutAction(rv, rvrs, nil, nil, nil)
		Expect(action.kind).To(Equal(layoutActionNone))
		Expect(report.status).To(Equal(metav1.ConditionUnknown))
		Expect(report.reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonVolumeDeleting))
	})

})

// The diskful in-flight definition is asserted directly, against the rule that the layout decision
// is otherwise only observed through computeTargetLayoutAction. It has to be: step 3b of the
// decision (a requested retype to diskful) covers the same states for a member-bearing replica and
// returns first, so at the seam the two formulas — "the layout does not count it" and the leaking
// "it is not a member" — are indistinguishable. Without this spec, dropping either guard is silent,
// and dropping both creates a surplus copy that P5 must then remove after an unnecessary resync.
var _ = Describe("countPendingDiskfulCreations", func() {
	// inFlightRV builds a volume whose single member (rvr-0) has the given type, plus a matching
	// Diskful RVR — the shape every in-flight question reduces to.
	inFlightRV := func(memberType v1alpha1.DatameshMemberType) (
		*v1alpha1.ReplicatedVolume, []*v1alpha1.ReplicatedVolumeReplica,
	) {
		rv := &v1alpha1.ReplicatedVolume{Status: v1alpha1.ReplicatedVolumeStatus{
			Datamesh: v1alpha1.ReplicatedVolumeDatamesh{Members: []v1alpha1.DatameshMember{
				{Name: "rvr-0", Type: memberType},
			}},
		}}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{{
			ObjectMeta: metav1.ObjectMeta{Name: "rvr-0"},
			Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeDiskful},
		}}
		return rv, rvrs
	}

	It("counts a diskful replica that has no member yet", func() {
		rv := &v1alpha1.ReplicatedVolume{}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{{
			ObjectMeta: metav1.ObjectMeta{Name: "rvr-0"},
			Spec:       v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeDiskful},
		}}
		Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(1))
	})

	It("counts the Access vestibule of a diskful join", func() {
		// The member exists, so "not a member" says idle — but the layout does not count an
		// Access member, and treating it as idle adds a second copy for a deficit of one.
		rv, rvrs := inFlightRV(v1alpha1.DatameshMemberTypeAccess)
		Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(1))
	})

	It("counts a member of any type the layout does not read as a diskful voter", func() {
		for _, t := range []v1alpha1.DatameshMemberType{
			v1alpha1.DatameshMemberTypeTieBreaker,
			v1alpha1.DatameshMemberTypeShadowDiskful,
			v1alpha1.DatameshMemberTypeLiminalShadowDiskful,
		} {
			rv, rvrs := inFlightRV(t)
			Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(1), string(t))
		}
	})

	It("does not count a member the layout already reads as a diskful voter", func() {
		// D∅ votes without an attached disk and is counted by the layout, so it is not in flight
		// towards it — counting it would stall the heal behind a member that already arrived.
		for _, t := range []v1alpha1.DatameshMemberType{
			v1alpha1.DatameshMemberTypeDiskful,
			v1alpha1.DatameshMemberTypeLiminalDiskful,
		} {
			rv, rvrs := inFlightRV(t)
			Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(0), string(t))
		}
	})

	It("does not count a diskful replica that is being deleted", func() {
		rv, rvrs := inFlightRV(v1alpha1.DatameshMemberTypeAccess)
		now := metav1.Now()
		rvrs[0].DeletionTimestamp = &now
		Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(0))
	})

	It("does not count replicas of other types", func() {
		rv := &v1alpha1.ReplicatedVolume{}
		rvrs := []*v1alpha1.ReplicatedVolumeReplica{
			{ObjectMeta: metav1.ObjectMeta{Name: "rvr-0"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeTieBreaker}},
			{ObjectMeta: metav1.ObjectMeta{Name: "rvr-1"},
				Spec: v1alpha1.ReplicatedVolumeReplicaSpec{Type: v1alpha1.ReplicaTypeAccess}},
		}
		Expect(countPendingDiskfulCreations(rv, rvrs)).To(Equal(0))
	})
})

var _ = Describe("isMemberAttached", func() {
	It("is true when the member is marked Attached", func() {
		m := &v1alpha1.DatameshMember{Name: "rvr-0", NodeName: "node-0", Attached: true}
		Expect(isMemberAttached(m, nil)).To(BeTrue())
	})

	It("is true when an active RVA targets the member's node", func() {
		m := &v1alpha1.DatameshMember{Name: "rvr-0", NodeName: "node-0"}
		rvas := []*v1alpha1.ReplicatedVolumeAttachment{{
			Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{NodeName: "node-0"},
		}}
		Expect(isMemberAttached(m, rvas)).To(BeTrue())
	})

	It("ignores deleting RVAs and RVAs on other nodes", func() {
		now := metav1.Now()
		m := &v1alpha1.DatameshMember{Name: "rvr-0", NodeName: "node-0"}
		rvas := []*v1alpha1.ReplicatedVolumeAttachment{
			{Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{NodeName: "node-1"}},
			{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now, Finalizers: []string{"f"}},
				Spec: v1alpha1.ReplicatedVolumeAttachmentSpec{NodeName: "node-0"}},
		}
		Expect(isMemberAttached(m, rvas)).To(BeFalse())
	})
})

var _ = Describe("reconcileLayoutConvergence", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	// buildRec builds a fake client seeded with the given RVRs and returns the reconciler plus
	// the RVRs re-read from the client (so they carry a resourceVersion for optimistic-lock patches).
	buildRec := func(ctx context.Context, rvrs []*v1alpha1.ReplicatedVolumeReplica, extra ...interceptor.Funcs) (*Reconciler, []*v1alpha1.ReplicatedVolumeReplica) {
		objs := make([]client.Object, 0, len(rvrs))
		for _, r := range rvrs {
			objs = append(objs, r)
		}
		b := newClientBuilder(scheme).WithObjects(objs...)
		if len(extra) > 0 {
			b = b.WithInterceptorFuncs(extra[0])
		}
		cl := b.Build()
		rec := NewReconciler(cl, scheme)
		fresh, err := rec.getRVRsSorted(ctx, "rv-1")
		Expect(err).NotTo(HaveOccurred())
		return rec, fresh
	}

	It("P1: retypes exactly one Diskful RVR to TieBreaker and requeues without stopping the pass", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 3, 0) // r2 config, actual 3D
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		// ContinueAndRequeue: the root Reconcile must still reach its status patch.
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).To(Requeue())

		retyped := 0
		for _, r := range fresh {
			if r.Spec.Type == v1alpha1.ReplicaTypeTieBreaker {
				retyped++
				Expect(r.Name).To(Equal(v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)))
			}
		}
		Expect(retyped).To(Equal(1))

		// Persisted to the API server.
		var updated v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)}, &updated)).To(Succeed())
		Expect(updated.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))
	})

	It("P1: is a no-op (idempotent) while a membership transition is active", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 3, 0)
		rv.Status.DatameshTransitions = []v1alpha1.ReplicatedVolumeDatameshTransition{
			{
				Type:            v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType,
				FromReplicaType: v1alpha1.ReplicaTypeDiskful,
				ToReplicaType:   v1alpha1.ReplicaTypeTieBreaker,
			},
		}
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())
		for _, r := range fresh {
			Expect(r.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		}
	})

	It("P2: creates exactly one TieBreaker RVR and requeues without stopping the pass", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 2, 0) // r2 config, actual 2D
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse()) // ContinueAndRequeue
		Expect(outcome.ToCtrl()).To(Requeue())
		Expect(fresh).To(HaveLen(3))

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(3))
		tbCount := 0
		for i := range list.Items {
			if list.Items[i].Spec.Type == v1alpha1.ReplicaTypeTieBreaker {
				tbCount++
			}
		}
		Expect(tbCount).To(Equal(1))
	})

	It("P2: does not create a second tie-breaker while one is pending", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 2, 0)
		// A TieBreaker RVR already exists but has not joined the datamesh yet.
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2),
				Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{ReplicatedVolumeName: "rv-1", Type: v1alpha1.ReplicaTypeTieBreaker},
		})
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(3)) // unchanged
	})

	It("P2: treats AlreadyExists on create as an expected race (requeue, no error)", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 2, 0)
		rec, fresh := buildRec(ctx, rvrs, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
					return apierrors.NewAlreadyExists(
						schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"},
						"rvr-exists",
					)
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse()) // ContinueAndRequeue
		Expect(outcome.ToCtrl()).To(Requeue())
	})

	It("replacement: creates exactly one tie-breaker for a terminating one, and no second one", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 2, 1) // r2 config, actual 2D+1TB
		now := metav1.Now()
		rvrs[2].DeletionTimestamp = &now // the tie-breaker is leaving, held by its finalizer
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse()) // ContinueAndRequeue
		Expect(outcome.ToCtrl()).To(Requeue())
		Expect(fresh).To(HaveLen(4))

		// The next pass sees the replacement pending and must not create a second one.
		outcome = rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(fresh).To(HaveLen(4))

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(4))
		live, deleting := 0, 0
		for i := range list.Items {
			if list.Items[i].Spec.Type != v1alpha1.ReplicaTypeTieBreaker {
				continue
			}
			if list.Items[i].DeletionTimestamp != nil {
				deleting++
			} else {
				live++
			}
		}
		Expect(deleting).To(Equal(1))
		Expect(live).To(Equal(1))
	})

	It("P5: takes no action when no UpToDate copy can survive removal", func(ctx SpecContext) {
		// The members have no UpToDate reports, so GMDR blocks every removal candidate.
		rv, rvrs := convergenceFixture(0, 4, 1) // r2 config wants 2D+1TB, actual 4D+1TB
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).NotTo(Requeue())
		Expect(fresh).To(HaveLen(5))
		for _, rvr := range fresh {
			Expect(rvr.DeletionTimestamp).To(BeNil())
		}
	})

	// ── P3 heal: the diskful creation side ────────────────────────────────────

	It("P3: creates one Diskful RVR with no placement and requeues without stopping the pass", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(1, 2, 0) // r3 config wants 3D, one copy is gone
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		// ContinueAndRequeue: a terminal outcome would drop the MembershipLayoutConverged report
		// computed in this very pass before the root Reconcile reaches its status patch.
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).To(Requeue())
		Expect(fresh).To(HaveLen(3))

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(3))

		created := 0
		for i := range list.Items {
			rvr := &list.Items[i]
			if rvr.Spec.NodeName != "" {
				continue
			}
			created++
			// Blind creation: the scheduler assigns node, volume group and thin pool. Filling
			// any of them here would bypass the scheduler's pipeline.
			Expect(rvr.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
			Expect(rvr.Spec.LVMVolumeGroupName).To(BeEmpty())
			Expect(rvr.Spec.LVMVolumeGroupThinPoolName).To(BeEmpty())
			Expect(rvr.Spec.ReplicatedVolumeName).To(Equal("rv-1"))
			Expect(rvr.Finalizers).To(ContainElement(v1alpha1.RVControllerFinalizer))
			Expect(metav1.GetControllerOf(rvr)).NotTo(BeNil())
			Expect(metav1.GetControllerOf(rvr).UID).To(Equal(rv.UID))
		}
		Expect(created).To(Equal(1))
	})

	It("P3: does not create a second copy while one is in flight", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(1, 2, 0)
		// The copy created on a previous pass has not joined the datamesh yet.
		rvrs = append(rvrs, &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2),
				Finalizers: []string{v1alpha1.RVControllerFinalizer}},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{ReplicatedVolumeName: "rv-1", Type: v1alpha1.ReplicaTypeDiskful},
		})
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(3)) // unchanged
	})

	It("P3: treats AlreadyExists on create as an expected race (requeue, no error)", func(ctx SpecContext) {
		// The name is the first free replica ID, so a manual creation or a stale-cache retry can
		// claim it first. That converges on the next pass; it is not a failure.
		rv, rvrs := convergenceFixture(1, 2, 0)
		rec, fresh := buildRec(ctx, rvrs, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok {
					return apierrors.NewAlreadyExists(
						schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"},
						"rvr-exists",
					)
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse()) // ContinueAndRequeue
		Expect(outcome.ToCtrl()).To(Requeue())
	})

	DescribeTable("P5: normal deletion preserves finalizers and handles API races",
		func(ctx SpecContext, result string) {
			rv, rvrs := diskfulRemovalFixture(0, 0, 3, 1)
			for _, rvr := range rvrs {
				rvr.UID = "current-uid"
			}
			calls := 0
			rec, fresh := buildRec(ctx, rvrs, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					calls++
					Expect(obj.GetName()).To(Equal("rv-1-2"))
					Expect(obj.GetFinalizers()).To(Equal([]string{v1alpha1.RVControllerFinalizer}))
					options := client.DeleteOptions{}
					options.ApplyOptions(opts)
					Expect(options.Preconditions).NotTo(BeNil())
					Expect(options.Preconditions.UID).NotTo(BeNil())
					Expect(*options.Preconditions.UID).To(Equal(obj.GetUID()))
					resource := schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"}
					switch result {
					case "vanished":
						return apierrors.NewNotFound(resource, obj.GetName())
					case "conflict":
						var stored v1alpha1.ReplicatedVolumeReplica
						Expect(cl.Get(ctx, client.ObjectKeyFromObject(obj), &stored)).To(Succeed())
						Expect(*options.Preconditions.UID).NotTo(Equal(stored.UID))
						return apierrors.NewConflict(resource, obj.GetName(), errors.New("UID precondition failed"))
					case "failure":
						return errors.New("delete failed")
					default:
						return cl.Delete(ctx, obj, opts...)
					}
				},
			})
			if result == "conflict" {
				findRVRByName(fresh, "rv-1-2").UID = "old-uid"
			}
			outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
			Expect(calls).To(Equal(1))
			if result == "failure" {
				Expect(outcome.Error()).To(MatchError(ContainSubstring("deleting surplus Diskful RVR rv-1-2")))
				return
			}
			Expect(outcome.Error()).NotTo(HaveOccurred())
			Expect(outcome.ShouldReturn()).To(BeFalse())
			Expect(outcome.ToCtrl()).To(Requeue())
			var list v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &list)).To(Succeed())
			Expect(list.Items).To(HaveLen(4))
			for _, rvr := range list.Items {
				Expect(rvr.Finalizers).To(Equal([]string{v1alpha1.RVControllerFinalizer}))
				Expect(rvr.DeletionTimestamp != nil).To(Equal(result == "success" && rvr.Name == "rv-1-2"))
			}
			if result == "success" || result == "vanished" {
				Expect(findRVRByName(fresh, "rv-1-2").DeletionTimestamp).NotTo(BeNil())
				// Reports in the acting pass already see the locally stamped deletion.
				Expect(rec.reconcileLayoutStatus(ctx, rv, fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
				cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
				Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				Expect(cond.Message).To(ContainSubstring("rv-1-2 is terminating"))
				Expect(rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
				Expect(calls).To(Equal(1), "no second deletion while the chosen copy remains a member")
			} else {
				Expect(findRVRByName(fresh, "rv-1-2").DeletionTimestamp).To(BeNil())
			}
		},
		Entry("delete issued", "success"),
		Entry("candidate vanished from the API server", "vanished"),
		Entry("UID conflict protects a newer object", "conflict"),
		Entry("unexpected delete failure is reported", "failure"),
	)

	DescribeTable("P5: checks cached member departures including manual deletion",
		func(ctx SpecContext, subject int, vanished, blocks bool) {
			rv, stale := diskfulRemovalFixture(0, 0, 3, 1)
			if vanished {
				stale[subject].Finalizers = nil
			}
			rec, fresh := buildRec(ctx, stale)
			// The operator's deletion is visible at the API server but not in fresh.
			Expect(rec.cl.Delete(ctx, stale[subject])).To(Succeed())
			Expect(fresh[subject].DeletionTimestamp).To(BeNil())
			// Manual deletes are protected once observed by the informer cache.
			var list v1alpha1.ReplicatedVolumeReplicaList
			Expect(rec.cl.List(ctx, &list)).To(Succeed())
			fresh = nil
			for i := range list.Items {
				fresh = append(fresh, &list.Items[i])
			}
			var deleted []string
			rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleted = append(deleted, obj.GetName())
					return cl.Delete(ctx, obj, opts...)
				},
			})
			outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
			Expect(outcome.Error()).NotTo(HaveOccurred())
			Expect(outcome.ShouldReturn()).To(BeFalse())
			if !blocks {
				Expect(outcome.ToCtrl()).To(Requeue())
			}
			if blocks {
				Expect(deleted).To(BeEmpty())
			} else {
				Expect(deleted).To(Equal([]string{"rv-1-2"}))
			}
			Expect(rec.reconcileLayoutStatus(ctx, rv, fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
			cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging)))
			if blocks {
				Expect(cond.Message).To(ContainSubstring(stale[subject].Name))
				if vanished {
					Expect(cond.Message).To(ContainSubstring("has no replica object"))
				} else {
					Expect(cond.Message).To(ContainSubstring("is terminating"))
				}
			}
		},
		Entry("another diskful member was deleted by hand", 0, false, true),
		Entry("the candidate was deleted by hand", 2, false, true),
		Entry("a diskful RVR is already gone while membership is stale", 0, true, true),
		Entry("a leaving tie-breaker does not block diskful removal", 3, false, false),
	)

	It("P5: removes a surplus copy without any additional reads", func(ctx SpecContext) {
		rv, rvrs := diskfulRemovalFixture(0, 0, 2, 0)
		rec, fresh := buildRec(ctx, rvrs)
		rec.cl = interceptor.NewClient(rec.cl.(client.WithWatch), interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				Fail("layout convergence must use the already loaded cache snapshot")
				return nil
			},
		})
		Expect(rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
		Expect(findRVRByName(fresh, "rv-1-1").DeletionTimestamp).NotTo(BeNil())
	})

	// ── P4: the tie-breaker removal side ─────────────────────────────────────
	//
	// The Delete call is the whole action: the finalizer keeps the object, the replica controller
	// turns the deletion timestamp into a Leave request, and the datamesh removes the member.

	It("P4: deletes exactly the chosen tie-breaker and requeues without stopping the pass", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(1, 3, 1) // r3 config wants 3D, actual 3D+1TB
		rv.Status.EffectiveLayout.UpToDateVoters = 3
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		// ContinueAndRequeue: a terminal outcome would drop the MembershipLayoutConverged report
		// computed in this very pass before the root Reconcile reaches its status patch.
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).To(Requeue())

		// The local copy carries the departure, so the replacement step sees it on this very pass.
		deleted := findRVRByName(fresh, v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3))
		Expect(deleted).NotTo(BeNil())
		Expect(deleted.DeletionTimestamp).NotTo(BeNil())

		// The object survives its own deletion: the RV controller finalizer holds it until the
		// member has left the datamesh. The copies are untouched.
		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(4))
		for i := range list.Items {
			rvr := &list.Items[i]
			if rvr.Name == v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3) {
				Expect(rvr.DeletionTimestamp).NotTo(BeNil())
				continue
			}
			Expect(rvr.DeletionTimestamp).To(BeNil())
		}
	})

	It("P4: does not delete a second tie-breaker while the first is leaving", func(ctx SpecContext) {
		// Two passes over the same volume: the second one must find nothing to do, or the volume
		// would be left with no tie-breaker where the configuration still asks for one.
		rv, rvrs := convergenceFixture(0, 2, 2) // r2 config wants 2D+1TB, actual 2D+2TB
		rv.Status.EffectiveLayout.UpToDateVoters = 2
		rec, fresh := buildRec(ctx, rvrs)

		Expect(rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ToCtrl()).NotTo(Requeue())

		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		deleting := 0
		for i := range list.Items {
			if list.Items[i].DeletionTimestamp != nil {
				deleting++
			}
		}
		Expect(deleting).To(Equal(1))
	})

	It("P4: a candidate the API server no longer has is a race, not an error", func(ctx SpecContext) {
		// The decision was made against a stale cache and the replica is already finalized.
		// Deleting what is not there is not a failure: the next pass recomputes.
		rv, rvrs := convergenceFixture(1, 3, 1)
		rv.Status.EffectiveLayout.UpToDateVoters = 3
		rec, fresh := buildRec(ctx, rvrs, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				return apierrors.NewNotFound(
					schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"},
					obj.GetName(),
				)
			},
		})

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).To(Requeue())
	})

	It("P4: a name taken by a newer replica is a race: the newer one is not deleted on a stale cache", func(ctx SpecContext) {
		// The cache still shows the surplus tie-breaker, while the API server already holds a newer
		// replica under the same name (the name is the first free replica ID, reused as soon as the
		// old replica is gone). The delete carries the cached UID and is refused; the next pass
		// decides again about the object that holds the name now.
		rv, rvrs := convergenceFixture(1, 3, 1)
		rv.Status.EffectiveLayout.UpToDateVoters = 3
		tbName := v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 3)
		rvrs[3].UID = "rv-1-3-newer"
		rec, fresh := buildRec(ctx, rvrs, interceptor.Funcs{
			// The fake client checks only the resourceVersion precondition; the UID one is checked
			// here the way the API server checks it.
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				var stored v1alpha1.ReplicatedVolumeReplica
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err != nil {
					return err
				}
				delOpts := client.DeleteOptions{}
				delOpts.ApplyOptions(opts)
				if p := delOpts.Preconditions; p != nil && p.UID != nil && *p.UID != stored.UID {
					return apierrors.NewConflict(
						schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "replicatedvolumereplicas"},
						obj.GetName(), errors.New("UID precondition failed"),
					)
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		findRVRByName(fresh, tbName).UID = "rv-1-3-older" // the stale cache

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())
		Expect(outcome.ToCtrl()).To(Requeue())
		Expect(findRVRByName(fresh, tbName).DeletionTimestamp).To(BeNil())

		var stored v1alpha1.ReplicatedVolumeReplica
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: tbName}, &stored)).To(Succeed())
		Expect(stored.DeletionTimestamp).To(BeNil())

		// The cache catches up: the pass now acts on the object that holds the name.
		fresh, err := rec.getRVRsSorted(ctx, "rv-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil).Error()).NotTo(HaveOccurred())
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: tbName}, &stored)).To(Succeed())
		Expect(stored.DeletionTimestamp).NotTo(BeNil())
	})

	It("is a no-op when the RV is being deleted", func(ctx SpecContext) {
		rv, rvrs := convergenceFixture(0, 3, 0)
		now := metav1.Now()
		rv.DeletionTimestamp = &now
		rec, fresh := buildRec(ctx, rvrs)

		outcome := rec.reconcileLayoutConvergence(ctx, rv, &fresh, nil, nil, nil)
		Expect(outcome.Error()).NotTo(HaveOccurred())
		Expect(outcome.ShouldReturn()).To(BeFalse())
		for _, r := range fresh {
			Expect(r.Spec.Type).To(Equal(v1alpha1.ReplicaTypeDiskful))
		}
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: layout convergence — status of the acting pass reaches the patch
//

var _ = Describe("Root Reconcile layout convergence status persistence", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("persists status.membershipLayout and MembershipLayoutConverged on the pass that performs the retype", func(ctx SpecContext) {
		// 3D at an r2 config: layout convergence retypes one Diskful RVR. A terminal
		// outcome would make the root Reconcile return before patchRVStatus, dropping
		// every status change computed in the same pass.
		cfg := v1alpha1.ReplicatedVolumeConfiguration{
			Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 1,
			GuaranteedMinimumDataRedundancy: 0,
			VolumeAccess:                    v1alpha1.VolumeAccessPreferablyLocal,
			ReplicatedStoragePoolName:       "test-pool",
		}
		rsc := &v1alpha1.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 1},
			Status: v1alpha1.ReplicatedStorageClassStatus{
				ConfigurationGeneration: 1,
				Configuration:           cfg.DeepCopy(),
			},
		}
		rsp := newTestRSP("test-pool")

		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision:                1, // post-formation → normal operation
				ConfigurationGeneration:         1,
				ConfigurationObservedGeneration: 1,
				Configuration:                   cfg.DeepCopy(),
			},
		}
		fixture, rvrs := convergenceFixture(0, 3, 0) // r2 config wants 2D+1TB, actual 3D
		rv.Status.Datamesh = fixture.Status.Datamesh

		objs := []client.Object{rv, rsc, rsp}
		for _, r := range rvrs {
			objs = append(objs, r)
		}
		cl := newClientBuilder(scheme).
			WithObjects(objs...).
			WithStatusSubresource(rv, rsc).
			Build()
		rec := NewReconciler(cl, scheme)

		result, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Requeue())

		// The retype landed...
		var retyped v1alpha1.ReplicatedVolumeReplica
		Expect(cl.Get(ctx, client.ObjectKey{Name: v1alpha1.FormatReplicatedVolumeReplicaName("rv-1", 2)}, &retyped)).
			To(Succeed())
		Expect(retyped.Spec.Type).To(Equal(v1alpha1.ReplicaTypeTieBreaker))

		// ...and so did the status computed in the same pass.
		var updated v1alpha1.ReplicatedVolume
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), &updated)).To(Succeed())
		Expect(updated.Status.MembershipLayout).To(Equal(ptr.To("3D")))
		cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil(), "MembershipLayoutConverged computed in the acting pass must be persisted")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: tie-breaker replacement (strict create-first)
//

var _ = Describe("Root Reconcile tie-breaker replacement", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	// r2 configuration (2D+1TB) shared by the RSC and the RV status.
	r2Config := func() v1alpha1.ReplicatedVolumeConfiguration {
		return v1alpha1.ReplicatedVolumeConfiguration{
			Topology: v1alpha1.TopologyIgnored, FailuresToTolerate: 1,
			GuaranteedMinimumDataRedundancy: 0,
			VolumeAccess:                    v1alpha1.VolumeAccessPreferablyLocal,
			ReplicatedStoragePoolName:       "test-pool",
		}
	}

	// deletingTBCluster builds a formed r2 volume (2D+1TB) whose tie-breaker RVR is being
	// deleted: it carries a deletion timestamp, the RV controller finalizer that holds it,
	// and a Leave request for the datamesh. Everything else is settled (quorum, qmr and
	// system networks match), so the only pending work is the tie-breaker's departure.
	deletingTBCluster := func(ctx context.Context) (*Reconciler, *v1alpha1.ReplicatedVolume) {
		cfg := r2Config()
		rsc := &v1alpha1.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 1},
			Status: v1alpha1.ReplicatedStorageClassStatus{
				ConfigurationGeneration: 1,
				Configuration:           cfg.DeepCopy(),
			},
		}
		fixture, rvrs := convergenceFixture(0, 2, 1)
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision:                1, // post-formation → normal operation
				ConfigurationGeneration:         1,
				ConfigurationObservedGeneration: 1,
				Configuration:                   cfg.DeepCopy(),
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Members:                 fixture.Status.Datamesh.Members,
					Quorum:                  2, // voters/2+1 → the quorum dispatcher stays quiet
					QuorumMinimumRedundancy: 1, // GMDR+1
					SystemNetworkNames:      []string{"Internal"},
				},
			},
		}

		// The tie-breaker RVR is being deleted and asked the datamesh to let it leave.
		now := metav1.Now()
		tb := rvrs[2]
		tb.DeletionTimestamp = &now
		tb.Status.DatameshRequest = &v1alpha1.DatameshMembershipRequest{
			Operation: v1alpha1.DatameshMembershipRequestOperationLeave,
		}

		objs := []client.Object{rv, rsc, newTestRSP("test-pool")}
		for _, r := range rvrs {
			objs = append(objs, r)
		}
		cl := newClientBuilder(scheme).
			WithObjects(objs...).
			WithStatusSubresource(rv, rsc).
			Build()
		rec := NewReconciler(cl, scheme)
		fresh, err := rec.getRV(ctx, "rv-1")
		Expect(err).NotTo(HaveOccurred())
		return rec, fresh
	}

	// tieBreakerRVRs returns the tie-breaker RVRs of rv-1, split into live and deleting.
	tieBreakerRVRs := func(ctx context.Context, rec *Reconciler) (live, deleting []string) {
		var list v1alpha1.ReplicatedVolumeReplicaList
		Expect(rec.cl.List(ctx, &list)).To(Succeed())
		for i := range list.Items {
			if list.Items[i].Spec.Type != v1alpha1.ReplicaTypeTieBreaker {
				continue
			}
			if list.Items[i].DeletionTimestamp != nil {
				deleting = append(deleting, list.Items[i].Name)
			} else {
				live = append(live, list.Items[i].Name)
			}
		}
		return live, deleting
	}

	It("deadlock repro: the last tie-breaker cannot leave, so convergence must create its replacement", func(ctx SpecContext) {
		rec, rv := deletingTBCluster(ctx)

		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolume
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1"}, &updated)).To(Succeed())

		// Fact 1: the datamesh refuses to release the only tie-breaker — no RemoveReplica
		// transition is dispatched and the member stays in the datamesh (the terminating
		// RVR keeps serving as a DRBD peer, held by its finalizer).
		for i := range updated.Status.DatameshTransitions {
			Expect(updated.Status.DatameshTransitions[i].Type).NotTo(
				Equal(v1alpha1.ReplicatedVolumeDatameshTransitionTypeRemoveReplica))
		}
		_, actualTB := computeActualLayout(&updated)
		Expect(actualTB).To(Equal(1), "the deleting tie-breaker must stay a datamesh member")
		Expect(updated.Status.DatameshReplicaRequests).To(HaveLen(1))
		Expect(updated.Status.DatameshReplicaRequests[0].Message).To(ContainSubstring("TieBreaker required"))

		// Fact 2: with the departure blocked, layout convergence must create the replacement
		// tie-breaker (strict create-first) instead of reporting the layout converged.
		live, deleting := tieBreakerRVRs(ctx, rec)
		Expect(deleting).To(HaveLen(1), "the old tie-breaker is still terminating")
		Expect(live).To(HaveLen(1), "a replacement tie-breaker must be created while the old one leaves")

		Expect(updated.Status.MembershipLayout).To(Equal(ptr.To("2D+1TB")), "status.membershipLayout reports the raw member composition")
		cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonConverging))
	})
})

var _ = Describe("reconcileDeletion layout condition", func() {
	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	// deletingRV builds a deleting RV with the given datamesh members, seeded in a fake
	// client together with its RVRs, and returns the reconciler plus the RV re-read from
	// the client (so it carries a resourceVersion for optimistic-lock patches).
	deletingRV := func(ctx context.Context, members []v1alpha1.DatameshMember) (*Reconciler, *v1alpha1.ReplicatedVolume) {
		now := metav1.Now()
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rv-1", DeletionTimestamp: &now,
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 1,
				Datamesh:         v1alpha1.ReplicatedVolumeDatamesh{Members: members},
			},
		}
		cl := newClientBuilder(scheme).WithObjects(rv).WithStatusSubresource(rv).Build()
		rec := NewReconciler(cl, scheme)
		fresh, err := rec.getRV(ctx, "rv-1")
		Expect(err).NotTo(HaveOccurred())
		return rec, fresh
	}

	It("sets MembershipLayoutConverged=Unknown/VolumeDeleting on the early deletion path", func(ctx SpecContext) {
		// An unattached RV goes straight to reconcileDeletion, never through normal
		// operation, so this branch must publish the condition itself.
		rec, rv := deletingRV(ctx, layoutMembers(2, 1))
		var rvrs []*v1alpha1.ReplicatedVolumeReplica

		outcome := rec.reconcileDeletion(ctx, rv, nil, &rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolume
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1"}, &updated)).To(Succeed())
		Expect(updated.Status.Datamesh.Members).To(BeEmpty())
		cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonVolumeDeleting))
		Expect(cond.Message).To(Equal("volume is being deleted; layout convergence suspended"))
	})

	It("publishes the condition even when there are no datamesh members to clear", func(ctx SpecContext) {
		rec, rv := deletingRV(ctx, nil)
		var rvrs []*v1alpha1.ReplicatedVolumeReplica

		outcome := rec.reconcileDeletion(ctx, rv, nil, &rvrs)
		Expect(outcome.Error()).NotTo(HaveOccurred())

		var updated v1alpha1.ReplicatedVolume
		Expect(rec.cl.Get(ctx, client.ObjectKey{Name: "rv-1"}, &updated)).To(Succeed())
		cond := obju.GetStatusCondition(&updated, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedReasonVolumeDeleting))
	})

	It("is idempotent: a second pass reports no change", func(ctx SpecContext) {
		rec, rv := deletingRV(ctx, nil)
		var rvrs []*v1alpha1.ReplicatedVolumeReplica

		Expect(rec.reconcileDeletion(ctx, rv, nil, &rvrs).Error()).NotTo(HaveOccurred())
		before := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType).DeepCopy()

		Expect(rec.reconcileDeletion(ctx, rv, nil, &rvrs).Error()).NotTo(HaveOccurred())
		after := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType)
		Expect(after.LastTransitionTime).To(Equal(before.LastTransitionTime))
	})
})

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: status patch churn
//

var _ = Describe("Root Reconcile status patch churn", func() {
	var (
		scheme *runtime.Scheme
		cl     client.Client
		rec    *Reconciler
		rv     *v1alpha1.ReplicatedVolume

		// rvStatusPatches counts status-subresource patches issued for the RV,
		// including content-free ones a content check cannot see.
		rvStatusPatches int
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

		cfg := v1alpha1.ReplicatedVolumeConfiguration{
			Topology:                        v1alpha1.TopologyIgnored,
			FailuresToTolerate:              1,
			GuaranteedMinimumDataRedundancy: 0,
			VolumeAccess:                    v1alpha1.VolumeAccessPreferablyLocal,
			ReplicatedStoragePoolName:       "test-pool",
		}
		rsc := &v1alpha1.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 1},
			Status: v1alpha1.ReplicatedStorageClassStatus{
				ConfigurationGeneration: 1,
				Configuration:           cfg.DeepCopy(),
			},
		}
		rsp := newTestRSP("test-pool")

		// Converged 2D+1TB at the r2 config above: layout convergence takes no action.
		fixture, rvrs := convergenceFixture(0, 2, 1)

		// Populate the replica observations the status pipeline mirrors, so the
		// pointer-carrying artifacts (effective layout FTT/GMDR, status.size) are
		// actually computed instead of staying nil.
		members := fixture.Status.Datamesh.Members
		for i, r := range rvrs {
			addrs := []v1alpha1.DRBDResourceAddressStatus{{
				SystemNetworkName: "Internal",
				Address:           v1alpha1.DRBDAddress{IPv4: fmt.Sprintf("10.0.0.%d", i+1), Port: 7000},
			}}
			members[i].Addresses = addrs
			r.Status.DatameshRevision = 1
			r.Status.Addresses = addrs
			r.Status.Quorum = ptr.To(true)
			if r.Spec.Type == v1alpha1.ReplicaTypeDiskful {
				r.Status.Size = ptr.To(resource.MustParse("10Gi"))
				r.Status.BackingVolume = &v1alpha1.ReplicatedVolumeReplicaStatusBackingVolume{
					State: v1alpha1.DiskStateUpToDate,
				}
			}
		}
		rv = &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "rv-1",
				Finalizers: []string{v1alpha1.RVControllerFinalizer},
				Labels:     map[string]string{v1alpha1.ReplicatedStorageClassLabelKey: "rsc-1"},
			},
			Spec: v1alpha1.ReplicatedVolumeSpec{
				Size:                       resource.MustParse("10Gi"),
				ReplicatedStorageClassName: "rsc-1",
			},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision:                1, // post-formation → normal operation
				ConfigurationGeneration:         1,
				ConfigurationObservedGeneration: 1,
				Configuration:                   cfg.DeepCopy(),
				Datamesh:                        fixture.Status.Datamesh,
			},
		}

		objs := []client.Object{rv, rsc, rsp}
		for _, r := range rvrs {
			objs = append(objs, r)
		}

		rvStatusPatches = 0
		cl = newClientBuilder(scheme).
			WithObjects(objs...).
			WithStatusSubresource(rv, rsc).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*v1alpha1.ReplicatedVolume); ok && subResourceName == "status" {
						rvStatusPatches++
					}
					return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec = NewReconciler(cl, scheme)
	})

	// settle reconciles until the stored RV status stops changing. Content-free
	// patch churn does not change the content, so this loop terminates even when
	// the churn is present — the patch counter is what exposes it.
	settle := func(ctx context.Context) *v1alpha1.ReplicatedVolume {
		var prev *v1alpha1.ReplicatedVolume
		for range 10 {
			_, err := rec.Reconcile(ctx, RequestFor(rv))
			Expect(err).NotTo(HaveOccurred())

			cur := &v1alpha1.ReplicatedVolume{}
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(rv), cur)).To(Succeed())
			if prev != nil && equality.Semantic.DeepEqual(prev.Status, cur.Status) {
				return cur
			}
			prev = cur
		}
		Fail("RV status did not settle")
		return nil
	}

	It("does not patch the status of a settled volume at all", func(ctx SpecContext) {
		// The settle loop only proves the content stops changing; this guards the
		// write level too — an ensure that mis-reports "changed" on identical data
		// (e.g. a by-pointer comparison) produces a content-free patch every
		// reconcile, invisible to content checks but a constant apiserver load.
		settle(ctx)

		before := rvStatusPatches
		_, err := rec.Reconcile(ctx, RequestFor(rv))
		Expect(err).NotTo(HaveOccurred())
		Expect(rvStatusPatches).To(Equal(before))
	})
})
