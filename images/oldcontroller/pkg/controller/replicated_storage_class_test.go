/*
Copyright 2025 Flant JSC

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

package controller_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/deckhouse/sds-common-lib/fsreserve"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/logger"
	srv "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/oldcontroller/config"
	"github.com/deckhouse/sds-replicated-volume/images/oldcontroller/pkg/controller"
)

var _ = Describe(controller.ReplicatedStorageClassControllerName, func() {

	var (
		ctx         = context.Background()
		cl          client.WithWatch
		log         = logger.NewNop()
		validCFG, _ = config.NewConfig()

		validZones                    = []string{"first", "second", "third"}
		validSpecReplicatedSCTemplate = srv.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespaceConst,
			},
			Spec: srv.ReplicatedStorageClassSpec{
				StoragePool:   "valid",
				ReclaimPolicy: controller.ReclaimPolicyRetain,
				Replication:   controller.ReplicationConsistencyAndAvailability,
				VolumeAccess:  controller.VolumeAccessLocal,
				Topology:      controller.TopologyTransZonal,
				Zones:         validZones,
			},
		}

		invalidValues               = []string{"first", "second"}
		invalidReplicatedSCTemplate = srv.ReplicatedStorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespaceConst,
			},
			Spec: srv.ReplicatedStorageClassSpec{
				StoragePool:   "",
				ReclaimPolicy: "",
				Replication:   controller.ReplicationConsistencyAndAvailability,
				VolumeAccess:  controller.VolumeAccessLocal,
				Topology:      controller.TopologyTransZonal,
				Zones:         invalidValues,
			},
		}
	)

	BeforeEach(func() {
		cl = newFakeClientWithStatusSubresource()
		Expect(cl.Create(ctx, &srv.ReplicatedStoragePool{
			ObjectMeta: metav1.ObjectMeta{Name: validSpecReplicatedSCTemplate.Spec.StoragePool},
			Spec:       srv.ReplicatedStoragePoolSpec{Type: srv.ReplicatedStoragePoolTypeLVMThin},
		})).To(Succeed())
	})

	It("GenerateStorageClassFromReplicatedStorageClass_Generates_expected_StorageClass", func() {
		var (
			testName               = generateTestName()
			allowVolumeExpansion   = true
			volumeBindingMode      = storagev1.VolumeBindingWaitForFirstConsumer
			reclaimPolicy          = v1.PersistentVolumeReclaimPolicy(validSpecReplicatedSCTemplate.Spec.ReclaimPolicy)
			storageClassParameters = map[string]string{
				controller.ReplicatedStorageClassParamNameKey:             testName,
				controller.StorageClassStoragePoolKey:                     validSpecReplicatedSCTemplate.Spec.StoragePool,
				controller.StorageClassParamFSTypeKey:                     controller.FsTypeExt4,
				controller.StorageClassParamPlacementPolicyKey:            controller.PlacementPolicyAutoPlaceTopology,
				controller.StorageClassParamNetProtocolKey:                controller.NetProtocolC,
				controller.StorageClassParamNetRRConflictKey:              controller.RrConflictRetryConnect,
				controller.StorageClassParamAutoQuorumKey:                 controller.SuspendIo,
				controller.StorageClassParamAutoAddQuorumTieBreakerKey:    "true",
				controller.StorageClassParamOnNoQuorumKey:                 controller.SuspendIo,
				controller.StorageClassParamOnNoDataAccessibleKey:         controller.SuspendIo,
				controller.StorageClassParamOnSuspendedPrimaryOutdatedKey: controller.PrimaryOutdatedForceSecondary,
				controller.StorageClassPlacementCountKey:                  "3",
				controller.StorageClassAutoEvictMinReplicaCountKey:        "3",
				controller.StorageClassParamReplicasOnSameKey:             fmt.Sprintf("class.storage.deckhouse.io/%s", testName),
				controller.StorageClassParamReplicasOnDifferentKey:        controller.ZoneLabel,
				controller.StorageClassParamAllowRemoteVolumeAccessKey:    "false",
				controller.QuorumMinimumRedundancyWithPrefixSCKey:         "2",
				controller.StorageClassParamFSOptsKey:                     "-m0",
			}

			expectedSC = &storagev1.StorageClass{
				TypeMeta: metav1.TypeMeta{
					Kind:       controller.StorageClassKind,
					APIVersion: controller.StorageClassAPIVersion,
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue,
					},
					Name:            testName,
					Namespace:       testNamespaceConst,
					OwnerReferences: nil,
					Finalizers:      []string{controller.StorageClassFinalizerName},
					ManagedFields:   nil,
					Labels: map[string]string{
						"storage.deckhouse.io/managed-by": "sds-replicated-volume",
					},
				},
				Parameters:           storageClassParameters,
				ReclaimPolicy:        &reclaimPolicy,
				AllowVolumeExpansion: &allowVolumeExpansion,
				VolumeBindingMode:    &volumeBindingMode,
				Provisioner:          controller.StorageClassProvisioner,
			}
		)

		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName

		virtualizationEnabled := false
		actualSC := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(actualSC).To(Equal(expectedSC))
	})

	It("GetStorageClass_Returns_storage_class_and_no_error", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		storageClass := controller.GenerateStorageClassFromReplicatedStorageClass(&replicatedSC, nil)

		err := cl.Create(ctx, storageClass)
		if err == nil {
			defer func() {
				if err = cl.Delete(ctx, storageClass); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		sc, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(sc).NotTo(BeNil())
		Expect(sc.Name).To(Equal(testName))
		Expect(sc.Namespace).To(Equal(testNamespaceConst))
	})

	It("DeleteStorageClass_Deletes_needed_one_Returns_no_error", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		storageClass := controller.GenerateStorageClassFromReplicatedStorageClass(&replicatedSC, nil)

		err := cl.Create(ctx, storageClass)
		if err == nil {
			defer func() {
				if err = cl.Delete(ctx, storageClass); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		obj := &storagev1.StorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, obj)
		Expect(err).NotTo(HaveOccurred())
		Expect(obj.Name).To(Equal(testName))
		Expect(obj.Namespace).To(Equal(testNamespaceConst))

		err = controller.DeleteStorageClass(ctx, cl, storageClass)
		Expect(err).NotTo(HaveOccurred())

		sc, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(BeNil())
		Expect(errors.IsNotFound(err)).To(BeTrue())
		Expect(sc).To(BeNil())
	})

	It("CreateStorageClass_Creates_one_Returns_no_error", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		virtualizationEnabled := false
		sc := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err := controller.CreateStorageClass(ctx, cl, sc)
		if err == nil {
			defer func() {
				if err = controller.DeleteStorageClass(ctx, cl, sc); err != nil {
					fmt.Println(err.Error())
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		sc, err = controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(sc).NotTo(BeNil())
		Expect(sc.Name).To(Equal(testName))
		Expect(sc.Namespace).To(Equal(testNamespaceConst))
	})

	It("UpdateReplicatedStorageClass_persists_metadata_and_does_not_clobber_status", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err = cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		oldResource := resources[testName]
		Expect(oldResource.Name).To(Equal(testName))
		Expect(oldResource.Namespace).To(Equal(testNamespaceConst))
		// Create persists the initial status even with the status subresource enabled.
		Expect(oldResource.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		// Seed a status through the status-aware helper so we can detect whether the regular Update clobbers it.
		oldResource.Status.Phase = srv.ReplicatedStorageClassPhaseInvalidConfiguration
		updatedMessage := "new message"
		oldResource.Status.Message = updatedMessage
		Expect(controller.UpdateReplicatedStorageClassStatus(ctx, cl, &oldResource)).To(Succeed())

		// Mutate a non-status field via the plain Update helper.
		oldResource.Labels = map[string]string{"updated": "true"}
		Expect(controller.UpdateReplicatedStorageClass(ctx, cl, &oldResource)).To(Succeed())

		resources, err = getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		updatedResource := resources[testName]
		Expect(updatedResource.Name).To(Equal(testName))
		Expect(updatedResource.Namespace).To(Equal(testNamespaceConst))
		Expect(updatedResource.Labels["updated"]).To(Equal("true"))
		// Status must survive the regular Update: with the status subresource enabled, plain Update
		// does not touch .status. If this assertion ever fails, the controller is again relying on
		// cl.Update to write status, which the status subresource silently discards.
		Expect(updatedResource.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseInvalidConfiguration))
		Expect(updatedResource.Status.Message).To(Equal(updatedMessage))
	})

	It("UpdateReplicatedStorageClassStatus_writes_status_via_the_status_subresource", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName

		Expect(cl.Create(ctx, &replicatedSC)).To(Succeed())
		defer func() {
			if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
				fmt.Println(err.Error())
			}
		}()

		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady
		replicatedSC.Status.Message = "ReplicatedStorageClass and StorageClass are equal."
		// A client built with WithStatusSubresource emulates a real apiserver where the status
		// subresource is enabled: plain Update no longer persists .status. This test reproduces the
		// original bug (status silently dropped) and verifies the Status().Update-based helper fixes it.
		Expect(controller.UpdateReplicatedStorageClassStatus(ctx, cl, &replicatedSC)).To(Succeed())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		persisted := resources[testName]
		Expect(persisted.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))
		Expect(persisted.Status.Message).To(Equal("ReplicatedStorageClass and StorageClass are equal."))
	})

	It("RemoveString_removes_correct_one", func() {
		strs := [][]string{
			{
				"first", "second",
			},
			{
				"first",
			},
		}

		expected := [][]string{
			{"first"},
			{"first"},
		}

		strToRemove := "second"

		for variant := range strs {
			result := controller.RemoveString(strs[variant], strToRemove)
			Expect(result).To(Equal(expected[variant]))
		}
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_not_nil_Status_created_StorageClass_is_absent_Deletes_Resource_Successfully", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSCafterDelete := srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSCafterDelete)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSCafterDelete.Name).To(Equal(testName))
		Expect(replicatedSCafterDelete.Finalizers).To(ContainElement(srv.RSCControllerFinalizerLegacy))
		Expect(replicatedSCafterDelete.ObjectMeta.DeletionTimestamp).NotTo(BeNil())

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(reflect.ValueOf(resources[testName]).IsZero()).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_not_nil_Status_created_StorageClass_exists_Deletes_resource_and_storage_class_successfully", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		virtualizationEnabled := false
		scTemplate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err = controller.CreateStorageClass(ctx, cl, scTemplate)
		if err == nil {
			defer func() {
				if err = controller.DeleteStorageClass(ctx, cl, scTemplate); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSCafterDelete := srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSCafterDelete)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSCafterDelete.Name).To(Equal(testName))
		Expect(replicatedSCafterDelete.Finalizers).To(ContainElement(srv.RSCControllerFinalizerLegacy))
		Expect(replicatedSCafterDelete.ObjectMeta.DeletionTimestamp).NotTo(BeNil())

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(reflect.ValueOf(resources[testName]).IsZero()).To(BeTrue())

		sc, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
		Expect(sc).To(BeNil())
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_not_nil_StorageClass_used_by_bound_PV_keeps_StorageClass_and_finalizer", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		Expect(cl.Create(ctx, &replicatedSC)).To(Succeed())

		virtualizationEnabled := false
		scTemplate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(controller.CreateStorageClass(ctx, cl, scTemplate)).To(Succeed())

		pv := &v1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + testName},
			Spec:       v1.PersistentVolumeSpec{StorageClassName: testName},
		}
		Expect(cl.Create(ctx, pv)).To(Succeed())

		Expect(cl.Delete(ctx, &replicatedSC)).To(Succeed())

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(inuse.IsInUse(err)).To(BeTrue())
		Expect(requeue).To(BeTrue())

		// The StorageClass must survive: it is still in use.
		sc, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(sc).NotTo(BeNil())

		// The ReplicatedStorageClass must keep its finalizer and report the blocker.
		replicatedSCafter := srv.ReplicatedStorageClass{}
		Expect(cl.Get(ctx, client.ObjectKey{Name: testName, Namespace: testNamespaceConst}, &replicatedSCafter)).To(Succeed())
		Expect(replicatedSCafter.Finalizers).To(ContainElement(srv.RSCControllerFinalizerLegacy))
		Expect(replicatedSCafter.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseTerminating))
		Expect(replicatedSCafter.Status.Message).To(ContainSubstring("pv-" + testName))

		// Clean up so other tests are not affected by leftover objects.
		Expect(cl.Delete(ctx, pv)).To(Succeed())
		Expect(controller.DeleteStorageClass(ctx, cl, sc)).To(Succeed())
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_not_nil_StorageClass_used_by_unbound_PVC_keeps_StorageClass_and_finalizer", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		Expect(cl.Create(ctx, &replicatedSC)).To(Succeed())

		virtualizationEnabled := false
		scTemplate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(controller.CreateStorageClass(ctx, cl, scTemplate)).To(Succeed())

		pvc := &v1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-" + testName, Namespace: "default"},
			Spec:       v1.PersistentVolumeClaimSpec{StorageClassName: &testName},
			Status:     v1.PersistentVolumeClaimStatus{Phase: v1.ClaimPending},
		}
		Expect(cl.Create(ctx, pvc)).To(Succeed())

		Expect(cl.Delete(ctx, &replicatedSC)).To(Succeed())

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(inuse.IsInUse(err)).To(BeTrue())
		Expect(requeue).To(BeTrue())

		sc, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(sc).NotTo(BeNil())

		replicatedSCafter := srv.ReplicatedStorageClass{}
		Expect(cl.Get(ctx, client.ObjectKey{Name: testName, Namespace: testNamespaceConst}, &replicatedSCafter)).To(Succeed())
		Expect(replicatedSCafter.Finalizers).To(ContainElement(srv.RSCControllerFinalizerLegacy))
		Expect(replicatedSCafter.Status.Message).To(ContainSubstring("default/pvc-" + testName))

		Expect(cl.Delete(ctx, pvc)).To(Succeed())
		Expect(controller.DeleteStorageClass(ctx, cl, sc)).To(Succeed())
	})

	It("ReconcileReplicatedStorageClassEvent_deletes_StorageClass_and_finalizer_once_blocking_PV_is_gone", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		Expect(cl.Create(ctx, &replicatedSC)).To(Succeed())

		virtualizationEnabled := false
		scTemplate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(controller.CreateStorageClass(ctx, cl, scTemplate)).To(Succeed())

		pv := &v1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + testName},
			Spec:       v1.PersistentVolumeSpec{StorageClassName: testName},
		}
		Expect(cl.Create(ctx, pv)).To(Succeed())

		Expect(cl.Delete(ctx, &replicatedSC)).To(Succeed())

		// First pass: still in use, StorageClass survives.
		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(inuse.IsInUse(err)).To(BeTrue())
		Expect(requeue).To(BeTrue())
		_, err = controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())

		// The PV goes away.
		Expect(cl.Delete(ctx, pv)).To(Succeed())

		// Second pass: deletion completes on its own.
		requeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		_, err = controller.GetStorageClass(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Get(ctx, client.ObjectKey{Name: testName, Namespace: testNamespaceConst}, &srv.ReplicatedStorageClass{})
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_not_nil_Status_failed_StorageClass_exists_Does_NOT_delete_StorageClass_Deletes_resource", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = []string{srv.RSCControllerFinalizerLegacy}
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseInvalidConfiguration

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}

		virtualizationEnabled := false
		sc := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err = controller.CreateStorageClass(ctx, cl, sc)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSCafterDelete := srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSCafterDelete)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSCafterDelete.Name).To(Equal(testName))
		Expect(replicatedSCafterDelete.Finalizers).To(ContainElement(srv.RSCControllerFinalizerLegacy))
		Expect(replicatedSCafterDelete.ObjectMeta.DeletionTimestamp).NotTo(BeNil())

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Name).To(Equal(testName))
		Expect(storageClass.Namespace).To(Equal(testNamespaceConst))

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		Expect(reflect.ValueOf(resources[testName]).IsZero()).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_exists_DeletionTimestamp_is_nil_returns_false_no_error_Doesnt_delete_resource", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}

		requeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		Expect(resources[testName].Name).To(Equal(testName))
		Expect(resources[testName].Namespace).To(Equal(testNamespaceConst))
	})

	It("ReconcileReplicatedStorageClassEvent_StorageClass_of_another_provisioner_exists_Leaves_it_and_sets_Failed_status", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		foreignSC := &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: testName,
			},
			Provisioner: "e2e.example.com/foreign",
		}
		Expect(cl.Create(ctx, foreignSC)).To(Succeed())
		Expect(cl.Create(ctx, &replicatedSC)).To(Succeed())

		requeue, reconcileErr := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(reconcileErr).To(HaveOccurred())
		Expect(reconcileErr.Error()).To(ContainSubstring("e2e.example.com/foreign"))
		Expect(requeue).To(BeFalse())

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass.Provisioner).To(Equal("e2e.example.com/foreign"))
		Expect(storageClass.DeletionTimestamp).To(BeNil())

		updated := srv.ReplicatedStorageClass{}
		Expect(cl.Get(ctx, client.ObjectKey{Name: testName, Namespace: testNamespaceConst}, &updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhase(controller.Failed)))
		Expect(updated.Status.Message).To(Equal(reconcileErr.Error()))
	})

	It("ReconcileReplicatedStorageClassEvent_Resource_does_not_exist_Returns_false_no_error", func() {
		testName := generateTestName()
		req := reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: testNamespaceConst,
			Name:      testName,
		}}

		_, err := controller.GetReplicatedStorageClass(ctx, cl, req.Namespace, req.Name)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(reflect.ValueOf(resources[testName]).IsZero()).To(BeTrue())
	})

	It("ValidateReplicatedStorageClass_Incorrect_spec_Returns_false_and_messages", func() {
		testName := generateTestName()
		replicatedSC := invalidReplicatedSCTemplate
		replicatedSC.Name = testName
		zones := map[string]struct{}{
			"first": {},
		}

		validation, mes := controller.ValidateReplicatedStorageClass(&replicatedSC, zones)
		Expect(validation).Should(BeFalse())
		Expect(mes).To(Equal("Validation of ReplicatedStorageClass failed: StoragePool is empty; ReclaimPolicy is empty; Selected unacceptable amount of zones for replication type: ConsistencyAndAvailability; correct number of zones should be 3; "))
	})

	It("ValidateReplicatedStorageClass_Correct_spec_Returns_true", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		zones := map[string]struct{}{
			"first":  {},
			"second": {},
			"third":  {},
		}

		validation, _ := controller.ValidateReplicatedStorageClass(&replicatedSC, zones)
		Expect(validation).Should(BeTrue())
	})

	It("GetClusterZones_nodes_in_zones_returns_correct_zones", func() {
		const (
			testZone = "zone1"
		)
		nodeInZone := v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nodeInZone",
				Labels: map[string]string{controller.ZoneLabel: testZone},
			},
		}

		nodeNotInZone := v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nodeNotInZone",
				Labels: map[string]string{"custom_label": ""},
			},
		}

		err := cl.Create(ctx, &nodeInZone)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &nodeInZone); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		err = cl.Create(ctx, &nodeNotInZone)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &nodeNotInZone); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		expectedZones := map[string]struct{}{
			testZone: {},
		}

		zones, err := controller.GetClusterZones(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(zones).To(Equal(expectedZones))
	})

	It("GetClusterZones_nodes_NOT_in_zones_returns_correct_zones", func() {
		nodeNotInZone1 := v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nodeNotInZone1",
				Labels: map[string]string{"cus_lbl": "something"},
			},
		}

		nodeNotInZone2 := v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nodeNotInZone2",
				Labels: map[string]string{"custom_label": ""},
			},
		}

		err := cl.Create(ctx, &nodeNotInZone1)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &nodeNotInZone1); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		err = cl.Create(ctx, &nodeNotInZone2)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &nodeNotInZone2); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		zones, err := controller.GetClusterZones(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(zones)).To(Equal(0))
	})

	It("ReconcileReplicatedStorageClass_Validation_failed_Updates_status_to_failed_and_reason", func() {
		testName := generateTestName()
		replicatedSC := invalidReplicatedSCTemplate
		replicatedSC.Name = testName

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		failedMessage := fmt.Sprintf("[ReconcileReplicatedStorageClass] Validation of ReplicatedStorageClass %s failed for the following reason: Validation of ReplicatedStorageClass failed: StoragePool is empty; ReclaimPolicy is empty; Selected unacceptable amount of zones for replication type: ConsistencyAndAvailability; correct number of zones should be 3; ", testName)

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSC.Name).To(Equal(testName))
		Expect(replicatedSC.Finalizers).To(BeNil())
		Expect(replicatedSC.Spec.StoragePool).To(Equal(""))

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).To(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseInvalidConfiguration))
		Expect(replicatedSC.Status.Message).To(Equal(failedMessage))

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		resource := resources[testName]
		Expect(resource.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseInvalidConfiguration))
		Expect(resource.Status.Message).To(Equal(failedMessage))
	})

	It("ReconcileReplicatedStorageClass_Validation_passed_StorageClass_not_found_Creates_one_Adds_finalizers_and_Returns_no_error", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Finalizers = nil

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
		Expect(storageClass).To(BeNil())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		resource := resources[testName]

		Expect(resource.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))
		Expect(resource.Status.Message).To(Equal("ReplicatedStorageClass and StorageClass are equal."))

		Expect(slices.Contains(resource.Finalizers, srv.RSCControllerFinalizerLegacy)).To(BeTrue())

		storageClass, err = controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Name).To(Equal(testName))
		Expect(storageClass.Namespace).To(Equal(testNamespaceConst))

		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_Validation_passed_StorageClass_already_exists_Resource_and_StorageClass_ARE_EQUAL_Resource.Status.Phase_equals_Created", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		virtualizationEnabled := false
		sc := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err = controller.CreateStorageClass(ctx, cl, sc)
		Expect(err).NotTo(HaveOccurred())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())

		resource := resources[testName]
		Expect(resource.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))
		Expect(resource.Status.Message).To(Equal("ReplicatedStorageClass and StorageClass are equal."))

		resFinalizers := strings.Join(resource.Finalizers, "")
		Expect(strings.Contains(resFinalizers, srv.RSCControllerFinalizerLegacy))

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Name).To(Equal(testName))
		Expect(storageClass.Namespace).To(Equal(testNamespaceConst))
	})

	It("ReconcileReplicatedStorageClass_Validation_passed_StorageClass_founded_Resource_and_StorageClass_ARE_NOT_EQUAL_Updates_resource_status_to_failed_and_reason", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady

		anotherReplicatedSC := validSpecReplicatedSCTemplate
		anotherReplicatedSC.Spec.ReclaimPolicy = "not-equal"
		anotherReplicatedSC.Name = testName

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		failedMessage := "error updateStorageClassIfNeeded: " +
			"[recreateStorageClassIfNeeded] The StorageClass cannot be recreated because its parameters are not equal: " +
			"Old StorageClass and New StorageClass are not equal: ReclaimPolicy are not equal " +
			"(Old StorageClass: not-equal, New StorageClass: Retain"

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		virtualizationEnabled := false
		anotherSC := controller.GetNewStorageClass(&anotherReplicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err = controller.CreateStorageClass(ctx, cl, anotherSC)
		Expect(err).NotTo(HaveOccurred())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).To(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())
		Expect(err.Error()).To(Equal(failedMessage))

		replicatedSCafterReconcile := srv.ReplicatedStorageClass{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      testName,
			Namespace: testNamespaceConst,
		}, &replicatedSCafterReconcile)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicatedSCafterReconcile.Name).To(Equal(testName))
		Expect(replicatedSCafterReconcile.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseInvalidConfiguration))

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Name).To(Equal(testName))
		Expect(storageClass.Namespace).To(Equal(testNamespaceConst))
	})

	It("ReconcileReplicatedStorageClass_StorageClass_created_before_fsOpts_Recreates_StorageClass_with_fsOpts", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		virtualizationEnabled := false
		oldSC := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		delete(oldSC.Parameters, controller.StorageClassParamFSOptsKey)
		err = controller.CreateStorageClass(ctx, cl, oldSC)
		Expect(err).NotTo(HaveOccurred())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(resources[testName].Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Parameters).To(HaveKeyWithValue(controller.StorageClassParamFSOptsKey, "-m0"))
	})

	It("ReconcileReplicatedStorageClass_ext4_reserve_annotation_changed_Recreates_StorageClass_with_new_fsOpts", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		virtualizationEnabled := false
		oldSC := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		err := controller.CreateStorageClass(ctx, cl, oldSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC.Annotations = map[string]string{fsreserve.AnnotationKey: "5"}
		err = cl.Create(ctx, &replicatedSC)
		if err == nil {
			defer func() {
				if err := cl.Delete(ctx, &replicatedSC); err != nil {
					fmt.Println(err)
				}
			}()
		}
		Expect(err).NotTo(HaveOccurred())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		resources, err := getTestAPIStorageClasses(ctx, cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(resources[testName].Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass, err := controller.GetStorageClass(ctx, cl, testName)
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).NotTo(BeNil())
		Expect(storageClass.Parameters).To(HaveKeyWithValue(controller.StorageClassParamFSOptsKey, "-m5"))
	})

	It("CompareReplicatedStorageClassAndStorageClass_Resource_and_StorageClass_ARE_equal_Returns_true", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhaseReady
		storageClass := controller.GenerateStorageClassFromReplicatedStorageClass(&replicatedSC, nil)

		equal, _ := controller.CompareStorageClasses(storageClass, storageClass)
		Expect(equal).To(BeTrue())
	})

	It("CompareReplicatedStorageClassAndStorageClass_Resource_and_StorageClass_ARE_NOT_equal_Returns_false_and_message", func() {
		var (
			diffRecPolicy v1.PersistentVolumeReclaimPolicy = "not-equal"
			diffVBM       storagev1.VolumeBindingMode      = "not-equal"
		)

		storageClass1 := &storagev1.StorageClass{
			Provisioner:       "first",
			Parameters:        map[string]string{"not": "equal"},
			ReclaimPolicy:     &diffRecPolicy,
			VolumeBindingMode: &diffVBM,
		}

		storageClass2 := &storagev1.StorageClass{
			Provisioner:       "second",
			Parameters:        map[string]string{"not": "equal"},
			ReclaimPolicy:     &diffRecPolicy,
			VolumeBindingMode: &diffVBM,
		}

		equal, message := controller.CompareStorageClasses(storageClass1, storageClass2)
		Expect(equal).To(BeFalse())
		Expect(message).NotTo(Equal(""))
	})

	It("LabelNodes_set_labels", func() {
		testName := generateTestName()
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		err := cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "node-1",
				Namespace: testNamespaceConst,
				Labels:    map[string]string{controller.ZoneLabel: "first"},
			},
		}

		err = cl.Create(ctx, node)
		if err == nil {
			defer func() {
				if err = cl.Delete(ctx, node); err != nil && !errors.IsNotFound(err) {
					fmt.Println(err.Error())
				}
			}()
		}

		// storageClassLabelKey := fmt.Sprintf("%s/%s", controller.StorageClassLabelKeyPrefix, replicatedSC.Name)
		// err = controller.LabelNodes(ctx, cl, storageClassLabelKey, replicatedSC.Spec.Zones)
		// Expect(err).NotTo(HaveOccurred())
		drbdNodeSelector := map[string]string{controller.SdsReplicatedVolumeNodeSelectorKey: ""}

		replicatedStorageClasses := srv.ReplicatedStorageClassList{}
		err = cl.List(ctx, &replicatedStorageClasses)
		Expect(err).NotTo(HaveOccurred())

		err = controller.ReconcileKubernetesNodeLabels(ctx, cl, log, *node, replicatedStorageClasses, drbdNodeSelector, true)
		Expect(err).NotTo(HaveOccurred())

		updatedNode := &v1.Node{}
		err = cl.Get(ctx, client.ObjectKey{
			Name:      "node-1",
			Namespace: testNamespaceConst,
		}, updatedNode)
		Expect(err).NotTo(HaveOccurred())

		_, exist := updatedNode.Labels[fmt.Sprintf("class.storage.deckhouse.io/%s", replicatedSC.Name)]
		Expect(exist).To(BeTrue())
	})

	// Annotation tests
	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_does_not_exist", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessLocal_ConfigMap_does_not_exist", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_exist_without_data", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).To(BeNil())

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessLocal_ConfigMap_exist_without_data", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).To(BeNil())

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_false", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "false"})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))
	})

	It("ReconcileReplicatedStorageClass_already_exists_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_updated_from_false_to_true", func() {
		testName := testNameForAnnotationTests

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		// Setup: replicate state from ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_false
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal
		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "false"})
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		_, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		configMap.Data[controller.VirtualizationModuleEnabledKey] = "true"
		err = cl.Update(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		configMap, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Spec.VolumeAccess).To(Equal(srv.VolumeAccessPreferablyLocal))
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		var shouldRequeue bool
		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_false", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "false"})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

	})

	It("ReconcileReplicatedStorageClass_already_exists_with_valid_config_VolumeAccessLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_updated_from_false_to_true", func() {
		testName := testNameForAnnotationTests

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		// Setup: replicate state from ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_false
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal
		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "false"})
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		_, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		configMap.Data[controller.VirtualizationModuleEnabledKey] = "true"
		err = cl.Update(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		configMap, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Spec.VolumeAccess).To(Equal(srv.VolumeAccessLocal))
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		var shouldRequeue bool
		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(storageClass.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))
	})

	It("ReconcileReplicatedStorageClass_already_exists_with_valid_config_VolumeAccessPreferablyLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_updated_from_true_to_false", func() {
		testName := testNameForAnnotationTests

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		// Setup: replicate state from ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessPreferablyLocal
		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		_, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		configMap.Data[controller.VirtualizationModuleEnabledKey] = "false"
		err = cl.Update(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		configMap, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Spec.VolumeAccess).To(Equal(srv.VolumeAccessPreferablyLocal))
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		var shouldRequeue bool
		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		virtualizationEnabled, err := controller.GetVirtualizationModuleEnabled(ctx, cl, log, types.NamespacedName{Name: controller.ControllerConfigMapName, Namespace: validCFG.ControllerNamespace})
		Expect(err).NotTo(HaveOccurred())
		Expect(virtualizationEnabled).To(BeTrue())

		scResource := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(scResource).NotTo(BeNil())
		Expect(scResource.Annotations).NotTo(BeNil())
		Expect(scResource.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(storageClass.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))
	})

	It("ReconcileReplicatedStorageClass_already_exists_with_valid_config_VolumeAccessLocal_ConfigMap_exist_with_virtualization_key_and_virtualization_value_updated_from_true_to_false", func() {
		testName := testNameForAnnotationTests

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		// Setup: replicate state from ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal
		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		_, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		configMap.Data[controller.VirtualizationModuleEnabledKey] = "false"
		err = cl.Update(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		configMap, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Spec.VolumeAccess).To(Equal(srv.VolumeAccessLocal))
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		virtualizationEnabled, err := controller.GetVirtualizationModuleEnabled(ctx, cl, log, types.NamespacedName{Name: controller.ControllerConfigMapName, Namespace: validCFG.ControllerNamespace})
		Expect(err).NotTo(HaveOccurred())
		Expect(virtualizationEnabled).To(BeFalse())

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(storageClass.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		scResourceAfterUpdate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		controller.DoUpdateStorageClass(scResourceAfterUpdate, storageClass, nil)
		Expect(scResourceAfterUpdate).NotTo(BeNil())
		Expect(scResourceAfterUpdate.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))

		var shouldRequeue bool
		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass = getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("ReconcileReplicatedStorageClass_new_with_valid_config_VolumeAccessLocal_StorageClass_already_exists_with_default_annotation_only_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true", func() {
		testName := testNameForAnnotationTests
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		storageClassResource := controller.GetNewStorageClass(&replicatedSC, false, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		Expect(storageClassResource).NotTo(BeNil())
		Expect(storageClassResource.Annotations).To(Equal(map[string]string{controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}))
		Expect(storageClassResource.Name).To(Equal(replicatedSC.Name))
		Expect(storageClassResource.Namespace).To(Equal(replicatedSC.Namespace))
		Expect(storageClassResource.Provisioner).To(Equal(controller.StorageClassProvisioner))

		// add default annotation
		storageClassResource.Annotations = map[string]string{controller.DefaultStorageClassAnnotationKey: "true", controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}

		err := cl.Create(ctx, storageClassResource)
		Expect(err).NotTo(HaveOccurred())

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(len(storageClass.Annotations)).To(Equal(2))
		Expect(storageClass.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		err = createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateNotReconciledRSC(ctx, cl, testName)

		virtualizationEnabled, err := controller.GetVirtualizationModuleEnabled(ctx, cl, log, types.NamespacedName{Name: controller.ControllerConfigMapName, Namespace: validCFG.ControllerNamespace})
		Expect(err).NotTo(HaveOccurred())
		Expect(virtualizationEnabled).To(BeTrue())

		scResource := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		controller.DoUpdateStorageClass(scResource, storageClass, nil)
		Expect(scResource).NotTo(BeNil())
		Expect(scResource.Annotations).NotTo(BeNil())
		Expect(len(scResource.Annotations)).To(Equal(3))
		Expect(scResource.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(scResource.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(scResource.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		shouldRequeue, err := controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass = getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(len(storageClass.Annotations)).To(Equal(3))
		Expect(storageClass.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(storageClass.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))
	})

	It("ReconcileReplicatedStorageClass_already_exists_with_valid_config_VolumeAccessLocal_StorageClass_already_exists_with_default_and_vritualization_annotations_ConfigMap_exist_with_virtualization_key_and_virtualization_value_updated_from_true_to_false", func() {
		testName := testNameForAnnotationTests

		request := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: testNamespaceConst,
				Name:      testName,
			},
		}

		// Setup: replicate state from StorageClass_already_exists_with_default_annotation_only_ConfigMap_exist_with_virtualization_key_and_virtualization_value_is_true
		replicatedSC := validSpecReplicatedSCTemplate
		replicatedSC.Name = testName
		replicatedSC.Spec.VolumeAccess = controller.VolumeAccessLocal
		storageClassResource := controller.GetNewStorageClass(&replicatedSC, true, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		storageClassResource.Annotations = map[string]string{controller.DefaultStorageClassAnnotationKey: "true", controller.StorageClassVirtualizationAnnotationKey: controller.StorageClassVirtualizationAnnotationValue, controller.RSCStorageClassVolumeSnapshotClassAnnotationKey: controller.RSCStorageClassVolumeSnapshotClassAnnotationValue}
		err := createConfigMap(ctx, cl, validCFG.ControllerNamespace, map[string]string{controller.VirtualizationModuleEnabledKey: "true"})
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, storageClassResource)
		Expect(err).NotTo(HaveOccurred())
		err = cl.Create(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())
		_, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())

		configMap, err := getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("true"))

		configMap.Data[controller.VirtualizationModuleEnabledKey] = "false"
		err = cl.Update(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		configMap, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(configMap).NotTo(BeNil())
		Expect(configMap.Name).To(Equal(controller.ControllerConfigMapName))
		Expect(configMap.Namespace).To(Equal(validCFG.ControllerNamespace))
		Expect(configMap.Data).NotTo(BeNil())
		Expect(configMap.Data[controller.VirtualizationModuleEnabledKey]).To(Equal("false"))

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Spec.VolumeAccess).To(Equal(srv.VolumeAccessLocal))
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass := getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(len(storageClass.Annotations)).To(Equal(3))
		Expect(storageClass.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(storageClass.Annotations[controller.StorageClassVirtualizationAnnotationKey]).To(Equal(controller.StorageClassVirtualizationAnnotationValue))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		virtualizationEnabled, err := controller.GetVirtualizationModuleEnabled(ctx, cl, log, types.NamespacedName{Name: controller.ControllerConfigMapName, Namespace: validCFG.ControllerNamespace})
		Expect(err).NotTo(HaveOccurred())
		Expect(virtualizationEnabled).To(BeFalse())

		scResourceAfterUpdate := controller.GetNewStorageClass(&replicatedSC, virtualizationEnabled, nil, srv.ReplicatedStoragePoolTypeLVMThin)
		controller.DoUpdateStorageClass(scResourceAfterUpdate, storageClass, nil)
		Expect(scResourceAfterUpdate.Annotations).NotTo(BeNil())
		Expect(len(scResourceAfterUpdate.Annotations)).To(Equal(2))
		Expect(scResourceAfterUpdate.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(scResourceAfterUpdate.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		var shouldRequeue bool
		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.Status.Phase).To(Equal(srv.ReplicatedStorageClassPhaseReady))

		storageClass = getAndValidateSC(ctx, cl, replicatedSC)
		Expect(storageClass.Annotations).NotTo(BeNil())
		Expect(len(storageClass.Annotations)).To(Equal(2))
		Expect(storageClass.Annotations[controller.DefaultStorageClassAnnotationKey]).To(Equal("true"))
		Expect(storageClass.Annotations[controller.RSCStorageClassVolumeSnapshotClassAnnotationKey]).To(Equal(controller.RSCStorageClassVolumeSnapshotClassAnnotationValue))

		// Cleanup
		err = cl.Delete(ctx, &replicatedSC)
		Expect(err).NotTo(HaveOccurred())

		replicatedSC = getAndValidateReconciledRSC(ctx, cl, testName)
		Expect(replicatedSC.DeletionTimestamp).NotTo(BeNil())

		shouldRequeue, err = controller.ReconcileReplicatedStorageClassEvent(ctx, cl, cl, log, validCFG, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldRequeue).To(BeFalse())

		_, err = getRSC(ctx, cl, testName)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		_, err = getSC(ctx, cl, testName, testNamespaceConst)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())

		err = cl.Delete(ctx, configMap)
		Expect(err).NotTo(HaveOccurred())

		_, err = getConfigMap(ctx, cl, validCFG.ControllerNamespace)
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("StorageClassInUseRequeueInterval_is_about_a_minute", func() {
		Expect(controller.StorageClassInUseRequeueInterval).To(Equal(time.Minute))
	})
})
