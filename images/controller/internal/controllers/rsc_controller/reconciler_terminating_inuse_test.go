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

package rsccontroller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
)

// A terminating RSC that still has volumes must report that PVs or unbound PVCs hold its
// StorageClass, not keep Ready=True while it waits for the volumes.
var _ = Describe("Reconcile of a terminating RSC that still has volumes", func() {
	var (
		ctx    context.Context
		cl     client.WithWatch
		rec    *Reconciler
		req    reconcile.Request
		rv     *v1alpha1.ReplicatedVolume
		pv     *corev1.PersistentVolume
		hasSC  bool
		hasRV  bool
		hasPV  bool
		scheme *runtime.Scheme
	)

	getRSC := func() *v1alpha1.ReplicatedStorageClass {
		var rsc v1alpha1.ReplicatedStorageClass
		Expect(cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &rsc)).To(Succeed())
		return &rsc
	}
	readyCond := func(rsc *v1alpha1.ReplicatedStorageClass) *metav1.Condition {
		c := obju.GetStatusCondition(rsc, v1alpha1.ReplicatedStorageClassCondReadyType)
		Expect(c).NotTo(BeNil())
		return c
	}

	// setup brings an RSC to Ready=True with an accepted configuration, then adds the objects
	// selected by the flag and marks the RSC terminating.
	setup := func(withPV bool) {
		scheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(storagev1.AddToScheme(scheme)).To(Succeed())
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(snc.AddToScheme(scheme)).To(Succeed())

		rsc := &v1alpha1.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rsc-1", Generation: 1},
			Spec: v1alpha1.ReplicatedStorageClassSpec{
				Replication:   v1alpha1.ReplicationNone,
				ReclaimPolicy: v1alpha1.RSCReclaimPolicyDelete,
				Storage: &v1alpha1.ReplicatedStorageClassStorage{
					Type:            v1alpha1.ReplicatedStoragePoolTypeLVM,
					LVMVolumeGroups: []v1alpha1.ReplicatedStoragePoolLVMVolumeGroups{{Name: "lvg-1"}},
				},
			},
		}
		cl = testhelpers.WithRSPByUsedByRSCNameIndex(testhelpers.WithRVByReplicatedStorageClassNameIndex(fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(rsc).
			WithStatusSubresource(rsc, &v1alpha1.ReplicatedStoragePool{}))).
			Build()
		rec = NewReconciler(cl)
		req = reconcile.Request{NamespacedName: client.ObjectKey{Name: "rsc-1"}}

		// First pass creates the RSP and the StorageClass.
		_, err := rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		cur := getRSC()
		var rsp v1alpha1.ReplicatedStoragePool
		Expect(cl.Get(ctx, client.ObjectKey{Name: cur.Status.StoragePoolName}, &rsp)).To(Succeed())
		rsp.Status.EligibleNodesRevision = 1
		rsp.Status.EligibleNodes = []v1alpha1.ReplicatedStoragePoolEligibleNode{{
			NodeName:        "node-1",
			NodeReady:       true,
			AgentReady:      true,
			LVMVolumeGroups: []v1alpha1.ReplicatedStoragePoolEligibleNodeLVMVolumeGroup{{Name: "lvg-1"}},
		}}
		obju.SetStatusCondition(&rsp, metav1.Condition{
			Type: v1alpha1.ReplicatedStoragePoolCondReadyType, Status: metav1.ConditionTrue, Reason: "Ready",
		})
		Expect(cl.Status().Update(ctx, &rsp)).To(Succeed())

		// Second pass accepts the configuration.
		_, err = rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		cur = getRSC()
		Expect(readyCond(cur).Status).To(Equal(metav1.ConditionTrue), readyCond(cur).Message)
		Expect(cur.Status.ConfigurationGeneration).To(Equal(cur.Generation))

		var sc storagev1.StorageClass
		Expect(cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &sc)).To(Succeed())
		Expect(sc.Provisioner).To(Equal(v1alpha1.CSIProvisioner))
		Expect(sc.Finalizers).To(ContainElement(v1alpha1.StorageClassFinalizer))

		rv = &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "rv-1"},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
		}
		pv = &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
			Spec:       corev1.PersistentVolumeSpec{StorageClassName: "rsc-1"},
		}
		hasRV, hasPV, hasSC = true, withPV, true
		Expect(cl.Create(ctx, rv)).To(Succeed())
		if withPV {
			Expect(cl.Create(ctx, pv)).To(Succeed())
		}
		Expect(cl.Delete(ctx, getRSC())).To(Succeed())
		Expect(getRSC().DeletionTimestamp).NotTo(BeNil())
	}

	BeforeEach(func() {
		ctx = context.Background()
		hasRV, hasPV, hasSC = false, false, false
	})

	It("reports Ready=False/InUse while a PV holds the StorageClass and finishes once it is gone", func() {
		setup(true)
		Expect(hasRV && hasPV && hasSC).To(BeTrue())

		result, err := rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(storageClassInUseRequeueInterval))

		rsc := getRSC()
		cond := readyCond(rsc)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedStorageClassCondReadyReasonInUse))
		Expect(cond.Message).To(ContainSubstring("pv-1"))
		Expect(cond.Message).To(ContainSubstring("waiting for 1 volume(s) to be deleted"))
		Expect(rsc.Status.Phase).To(Equal(v1alpha1.ReplicatedStorageClassPhaseTerminating))
		Expect(rsc.Status.Message).To(ContainSubstring("pv-1"))
		Expect(rsc.Finalizers).To(ContainElement(v1alpha1.RSCControllerFinalizer))

		var sc storagev1.StorageClass
		Expect(cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &sc)).To(Succeed())
		Expect(sc.DeletionTimestamp).To(BeNil())

		// A repeated pass does not touch the status.
		first := rsc.ResourceVersion
		firstStatus := rsc.Status.DeepCopy()
		result, err = rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(storageClassInUseRequeueInterval))
		Expect(getRSC().Status).To(Equal(*firstStatus))
		Expect(getRSC().ResourceVersion).To(Equal(first))

		// The volume and the PV go away: the StorageClass and the RSC finalizer follow.
		Expect(cl.Delete(ctx, rv)).To(Succeed())
		Expect(cl.Delete(ctx, pv)).To(Succeed())
		_, err = rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &sc)
		Expect(apierrors.IsNotFound(err) || (err == nil && sc.DeletionTimestamp != nil)).To(BeTrue())
		err = cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &v1alpha1.ReplicatedStorageClass{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	Describe("the Ready condition while the blockers change", func() {
		past := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))

		// firstInUsePass runs the first InUse pass and moves lastTransitionTime into the past,
		// so that a rewrite of it is visible.
		firstInUsePass := func() {
			_, err := rec.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			cur := getRSC()
			Expect(readyCond(cur).Reason).To(Equal(v1alpha1.ReplicatedStorageClassCondReadyReasonInUse))
			for i := range cur.Status.Conditions {
				if cur.Status.Conditions[i].Type == v1alpha1.ReplicatedStorageClassCondReadyType {
					cur.Status.Conditions[i].LastTransitionTime = past
				}
			}
			Expect(cl.Status().Update(ctx, cur)).To(Succeed())
		}

		It("updates observedGeneration and keeps lastTransitionTime when the generation changes", func() {
			setup(true)
			firstInUsePass()

			cur := getRSC()
			cur.Generation++
			Expect(cl.Update(ctx, cur)).To(Succeed())
			_, err := rec.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			cond := readyCond(getRSC())
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedStorageClassCondReadyReasonInUse))
			Expect(cond.ObservedGeneration).To(Equal(cur.Generation))
			Expect(cond.LastTransitionTime.Time).To(BeTemporally("==", past.Time))
		})

		It("updates the message and keeps lastTransitionTime when the PV list changes", func() {
			setup(true)
			firstInUsePass()

			Expect(cl.Create(ctx, &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-2"},
				Spec:       corev1.PersistentVolumeSpec{StorageClassName: "rsc-1"},
			})).To(Succeed())
			_, err := rec.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			rsc := getRSC()
			cond := readyCond(rsc)
			Expect(cond.Reason).To(Equal(v1alpha1.ReplicatedStorageClassCondReadyReasonInUse))
			Expect(cond.Message).To(ContainSubstring("pv-2"))
			Expect(cond.LastTransitionTime.Time).To(BeTemporally("==", past.Time))
			Expect(rsc.Status.Message).To(ContainSubstring("pv-2"))
		})

		It("does not touch the status on a pass with unchanged data", func() {
			setup(true)
			firstInUsePass()
			_, err := rec.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			before := getRSC()
			_, err = rec.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			after := getRSC()
			Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
			Expect(readyCond(after).LastTransitionTime.Time).To(BeTemporally("==", past.Time))
		})
	})

	It("keeps the volume-only behaviour when nothing references the StorageClass", func() {
		setup(false)

		result, err := rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		rsc := getRSC()
		Expect(readyCond(rsc).Reason).NotTo(Equal(v1alpha1.ReplicatedStorageClassCondReadyReasonInUse))
		Expect(rsc.Status.Phase).To(Equal(v1alpha1.ReplicatedStorageClassPhaseTerminating))
		Expect(rsc.Status.Message).To(Equal("Storage class is terminating; waiting for 1 volume(s) to be deleted"))
		Expect(rsc.Finalizers).To(ContainElement(v1alpha1.RSCControllerFinalizer))
	})

	It("does not recreate a missing StorageClass", func() {
		setup(false)
		var sc storagev1.StorageClass
		Expect(cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &sc)).To(Succeed())
		sc.Finalizers = nil
		Expect(cl.Update(ctx, &sc)).To(Succeed())
		Expect(cl.Delete(ctx, &sc)).To(Succeed())

		_, err := rec.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(ctx, client.ObjectKey{Name: "rsc-1"}, &storagev1.StorageClass{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})
