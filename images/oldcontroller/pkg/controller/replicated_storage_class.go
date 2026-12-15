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

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/deckhouse/sds-common-lib/fsreserve"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/logger"
	srv "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/oldcontroller/config"
)

const (
	ReplicatedStorageClassControllerName = "replicated-storage-class-controller"
	// TODO
	StorageClassFinalizerName = "storage.deckhouse.io/sds-replicated-volume"
	StorageClassProvisioner   = "replicated.csi.storage.deckhouse.io"
	StorageClassKind          = "StorageClass"
	StorageClassAPIVersion    = "storage.k8s.io/v1"

	ZoneLabel                  = "topology.kubernetes.io/zone"
	StorageClassLabelKeyPrefix = "class.storage.deckhouse.io"

	VolumeAccessLocal           = "Local"
	VolumeAccessEventuallyLocal = "EventuallyLocal"
	VolumeAccessPreferablyLocal = "PreferablyLocal"
	VolumeAccessAny             = "Any"

	ReclaimPolicyRetain = "Retain"
	ReclaimPolicyDelete = "Delete"

	ReplicationNone                       = "None"
	ReplicationAvailability               = "Availability"
	ReplicationConsistencyAndAvailability = "ConsistencyAndAvailability"

	TopologyTransZonal = "TransZonal"
	TopologyZonal      = "Zonal"
	TopologyIgnored    = "Ignored"

	StorageClassPlacementCountKey                 = "replicated.csi.storage.deckhouse.io/placementCount"
	StorageClassAutoEvictMinReplicaCountKey       = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/AutoEvictMinReplicaCount"
	StorageClassStoragePoolKey                    = "replicated.csi.storage.deckhouse.io/storagePool"
	StorageClassParamReplicasOnDifferentKey       = "replicated.csi.storage.deckhouse.io/replicasOnDifferent"
	StorageClassParamReplicasOnSameKey            = "replicated.csi.storage.deckhouse.io/replicasOnSame"
	StorageClassParamAllowRemoteVolumeAccessKey   = "replicated.csi.storage.deckhouse.io/allowRemoteVolumeAccess"
	StorageClassParamAllowRemoteVolumeAccessValue = "- fromSame:\n  - topology.kubernetes.io/zone"
	ReplicatedStorageClassParamNameKey            = "replicated.csi.storage.deckhouse.io/replicatedStorageClassName"

	StorageClassParamFSTypeKey                     = "csi.storage.k8s.io/fstype"
	FsTypeExt4                                     = "ext4"
	StorageClassParamPlacementPolicyKey            = "replicated.csi.storage.deckhouse.io/placementPolicy"
	PlacementPolicyAutoPlaceTopology               = "AutoPlaceTopology"
	StorageClassParamNetProtocolKey                = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/Net/protocol"
	NetProtocolC                                   = "C"
	StorageClassParamNetRRConflictKey              = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/Net/rr-conflict"
	RrConflictRetryConnect                         = "retry-connect"
	StorageClassParamAutoQuorumKey                 = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/auto-quorum"
	SuspendIo                                      = "suspend-io"
	AutoQuorumDisabled                             = "disabled"
	StorageClassParamAutoAddQuorumTieBreakerKey    = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/auto-add-quorum-tiebreaker"
	StorageClassParamOnNoQuorumKey                 = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/Resource/on-no-quorum"
	StorageClassParamOnNoDataAccessibleKey         = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/Resource/on-no-data-accessible"
	StorageClassParamOnSuspendedPrimaryOutdatedKey = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/Resource/on-suspended-primary-outdated"
	PrimaryOutdatedForceSecondary                  = "force-secondary"

	StorageClassParamAutoDiskfulKey             = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/auto-diskful"
	StorageClassParamAutoDiskfulAllowCleanupKey = "property.replicated.csi.storage.deckhouse.io/DrbdOptions/auto-diskful-allow-cleanup"

	ManagedLabelKey   = "storage.deckhouse.io/managed-by"
	ManagedLabelValue = "sds-replicated-volume"

	RSCStorageClassVolumeSnapshotClassAnnotationKey   = "storage.deckhouse.io/volumesnapshotclass"
	RSCStorageClassVolumeSnapshotClassAnnotationValue = "sds-replicated-volume"

	// StorageClassInUseRequeueInterval is how often the controller checks whether PVs or unbound
	// PVCs still block deleting or recreating the StorageClass of a ReplicatedStorageClass.
	StorageClassInUseRequeueInterval = time.Minute

	Created = "Ready"
	Failed  = "InvalidConfiguration"

	DefaultStorageClassAnnotationKey = "storageclass.kubernetes.io/is-default-class"

	// StorageClassParamFSOptsKey reaches LINSTOR as the FileSystem/MkfsParameters
	// property of the resource definition, and the satellite appends it to
	// "mkfs.ext4 -q ... <device>" when it creates the filesystem.
	StorageClassParamFSOptsKey = "replicated.csi.storage.deckhouse.io/fsOpts"
)

func NewReplicatedStorageClass(
	mgr manager.Manager,
	cfg *config.Options,
	log logger.Logger,
) (controller.Controller, error) {
	cl := mgr.GetClient()
	// apiReader is uncached and cluster-wide: the in-use check that gates deleting or recreating
	// the StorageClass must see a PV or PVC the instant it is created, not after the cache catches up.
	apiReader := mgr.GetAPIReader()

	c, err := controller.New(ReplicatedStorageClassControllerName, mgr, controller.Options{
		Reconciler: reconcile.Func(func(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
			log := log.Named("ReplicatedStorageClassReconciler")

			log.Info(fmt.Sprintf("get event for ReplicatedStorageClass %s in reconciler", request.Name))
			shouldRequeue, err := ReconcileReplicatedStorageClassEvent(ctx, cl, apiReader, log, cfg, request)
			if inuse.IsInUse(err) {
				log.Info(fmt.Sprintf("StorageClass for ReplicatedStorageClass %s is still in use; will check again in %s: %s", request.Name, StorageClassInUseRequeueInterval, err))
				return reconcile.Result{RequeueAfter: StorageClassInUseRequeueInterval}, nil
			}
			if err != nil {
				log.Error("error in ReconcileReplicatedStorageClassEvent", logger.Err(err))
			}
			if shouldRequeue {
				log.Warn(fmt.Sprintf("ReconcileReplicatedStorageClassEvent should be reconciled again. Add to retry after %d seconds.", cfg.ScanInterval))
				return reconcile.Result{Requeue: true, RequeueAfter: time.Duration(cfg.ScanInterval) * time.Second}, nil
			}

			log.Info(fmt.Sprintf("finish event for ReplicatedStorageClass %s in reconciler. No need to reconcile it again.", request.Name))
			return reconcile.Result{}, nil
		}),
	})

	if err != nil {
		return nil, err
	}

	err = c.Watch(source.Kind(mgr.GetCache(), &srv.ReplicatedStorageClass{}, handler.TypedFuncs[*srv.ReplicatedStorageClass, reconcile.Request]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[*srv.ReplicatedStorageClass], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			log.Named("ReplicatedStorageClassReconciler").Debug(fmt.Sprintf("get CREATE event for ReplicatedStorageClass %s. Add it to queue.", e.Object.GetName()))
			request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: e.Object.GetNamespace(), Name: e.Object.GetName()}}
			q.Add(request)
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[*srv.ReplicatedStorageClass], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			log := log.Named("ReplicatedStorageClassReconciler")

			log.Debug(fmt.Sprintf("get UPDATE event for ReplicatedStorageClass %s. Check if it was changed.", e.ObjectNew.GetName()))
			log.Trace(fmt.Sprintf("old ReplicatedStorageClass: %+v", e.ObjectOld))
			log.Trace(fmt.Sprintf("new ReplicatedStorageClass: %+v", e.ObjectNew))
			if e.ObjectNew.GetDeletionTimestamp() != nil ||
				!reflect.DeepEqual(e.ObjectNew.Spec, e.ObjectOld.Spec) ||
				!reflect.DeepEqual(e.ObjectNew.Annotations, e.ObjectOld.Annotations) ||
				!reflect.DeepEqual(e.ObjectNew.Labels, e.ObjectOld.Labels) {
				log.Debug(fmt.Sprintf("ReplicatedStorageClass %s was changed. Add it to queue.", e.ObjectNew.GetName()))
				request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: e.ObjectNew.GetNamespace(), Name: e.ObjectNew.GetName()}}
				q.Add(request)
			}
		},
	}))
	if err != nil {
		return nil, err
	}

	err = c.Watch(source.Kind(mgr.GetCache(), &srv.ReplicatedStoragePool{}, handler.TypedFuncs[*srv.ReplicatedStoragePool, reconcile.Request]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[*srv.ReplicatedStoragePool], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			rscList := &srv.ReplicatedStorageClassList{}
			if err := cl.List(ctx, rscList); err != nil {
				log.Error("unable to list ReplicatedStorageClasses for a new ReplicatedStoragePool", logger.Err(err))
				return
			}
			for _, rsc := range rscList.Items {
				if rsc.Spec.StoragePool == e.Object.GetName() {
					q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: rsc.Namespace, Name: rsc.Name}})
				}
			}
		},
	}))
	if err != nil {
		return nil, err
	}

	// Watch the controller-config Secret so that a ModuleConfig update to
	// storageClassLabelIgnoredPrefixes re-renders the Secret via Helm and
	// triggers re-reconciliation of every existing ReplicatedStorageClass without
	// requiring a controller restart or an unrelated RSC event.
	err = c.Watch(source.Kind(
		mgr.GetCache(),
		&v1.Secret{},
		handler.TypedEnqueueRequestsFromMapFunc[*v1.Secret, reconcile.Request](
			func(ctx context.Context, s *v1.Secret) []reconcile.Request {
				if s == nil || s.Namespace != cfg.ControllerNamespace || s.Name != cfg.ConfigSecretName {
					return nil
				}
				log.Named("SecretWatcher").Info(fmt.Sprintf("controller-config Secret %s/%s changed; enqueueing all ReplicatedStorageClasses", s.Namespace, s.Name))
				rscList := &srv.ReplicatedStorageClassList{}
				if err := cl.List(ctx, rscList); err != nil {
					log.Error("unable to list ReplicatedStorageClasses for re-reconcile after config Secret change", logger.Err(err))
					return nil
				}
				reqs := make([]reconcile.Request, 0, len(rscList.Items))
				for _, rsc := range rscList.Items {
					reqs = append(reqs, reconcile.Request{
						NamespacedName: types.NamespacedName{Namespace: rsc.Namespace, Name: rsc.Name},
					})
				}
				return reqs
			},
		),
	))
	if err != nil {
		log.Error("unable to watch the controller-config Secret", logger.Err(err))
		return nil, err
	}

	return c, err
}

func ReconcileReplicatedStorageClassEvent(
	ctx context.Context,
	cl client.Client,
	apiReader client.Reader,
	log logger.Logger,
	cfg *config.Options,
	request reconcile.Request,
) (bool, error) {
	log = log.Named("ReconcileReplicatedStorageClassEvent")

	log.Trace(fmt.Sprintf("try to get ReplicatedStorageClass with name: %s",
		request.Name))

	replicatedSC, err := GetReplicatedStorageClass(ctx, cl, request.Namespace, request.Name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			log.Info(fmt.Sprintf("ReplicatedStorageClass with name: %s not found. Finish reconcile.", request.Name))
			return false, nil
		}

		return true, fmt.Errorf("error getting ReplicatedStorageClass: %w", err)
	}

	sc, err := GetStorageClass(ctx, cl, replicatedSC.Name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			log.Info("StorageClass with name: " +
				replicatedSC.Name + " not found.")
		} else {
			return true, fmt.Errorf("error getting StorageClass: %w", err)
		}
	}

	if sc != nil && sc.Provisioner != StorageClassProvisioner {
		err := fmt.Errorf("StorageClass %q already exists with provisioner %q; delete it or recreate the ReplicatedStorageClass under another name", sc.Name, sc.Provisioner)
		if updateErr := updateReplicatedStorageClassStatus(ctx, cl, log, replicatedSC, Failed, err.Error()); updateErr != nil {
			return true, errors.Join(err, updateErr)
		}
		return false, err
	}

	// Handle deletion
	if replicatedSC.DeletionTimestamp != nil {
		log.Named("ReconcileReplicatedStorageClass").Info("ReplicatedStorageClass with name: " +
			replicatedSC.Name + " is marked for deletion. Removing it.")
		shouldRequeue, err := ReconcileDeleteReplicatedStorageClass(ctx, cl, apiReader, log, replicatedSC, sc)
		// An in-use error means ReconcileDeleteReplicatedStorageClass already recorded the correct
		// status itself (Terminating, not Failed); the generic Failed overwrite below must not run.
		if err != nil && !inuse.IsInUse(err) {
			if updateErr := updateReplicatedStorageClassStatus(ctx, cl, log, replicatedSC, Failed, err.Error()); updateErr != nil {
				err = errors.Join(err, updateErr)
				err = fmt.Errorf("[ReconcileReplicatedStorageClassEvent] error after "+
					"ReconcileDeleteReplicatedStorageClass and error after UpdateReplicatedStorageClass: %w", err)
				shouldRequeue = true
			}
		}
		return shouldRequeue, err
	}

	// Normal reconciliation
	shouldRequeue, err := ReconcileReplicatedStorageClass(ctx, cl, apiReader, log, cfg, replicatedSC, sc)
	// An in-use error means ReconcileReplicatedStorageClass already recorded the correct status
	// itself (Degraded, not Failed); the generic Failed overwrite below must not run.
	if err != nil && !inuse.IsInUse(err) {
		if updateErr := updateReplicatedStorageClassStatus(ctx, cl, log, replicatedSC, Failed, err.Error()); updateErr != nil {
			err = errors.Join(err, updateErr)
			err = fmt.Errorf("[ReconcileReplicatedStorageClassEvent] error after ReconcileReplicatedStorageClass"+
				"and error after UpdateReplicatedStorageClass: %w", err)
			shouldRequeue = true
		}
	}

	return shouldRequeue, err
}

func ReconcileReplicatedStorageClass(
	ctx context.Context,
	cl client.Client,
	apiReader client.Reader,
	log logger.Logger,
	cfg *config.Options,
	replicatedSC *srv.ReplicatedStorageClass,
	oldSC *storagev1.StorageClass,
) (bool, error) {
	log = log.Named("ReconcileReplicatedStorageClass")

	log = log.Named("ReconcileReplicatedStorageClassEvent")

	log.Info("validating ReplicatedStorageClass with name: " + replicatedSC.Name)

	zones, err := GetClusterZones(ctx, cl)
	if err != nil {
		err = fmt.Errorf("[ReconcileReplicatedStorageClass] error GetClusterZones: %w", err)
		return true, err
	}

	valid, msg := ValidateReplicatedStorageClass(replicatedSC, zones)
	if !valid {
		err := fmt.Errorf("[ReconcileReplicatedStorageClass] Validation of "+
			"ReplicatedStorageClass %s failed for the following reason: %s", replicatedSC.Name, msg)
		return false, err
	}
	log.Info("ReplicatedStorageClass with name: " +
		replicatedSC.Name + " is valid")

	ignoredLabelPrefixes, err := getStorageClassLabelIgnoredPrefixes(ctx, cl, cfg.ControllerNamespace, cfg.ConfigSecretName)
	if err != nil {
		return true, fmt.Errorf("unable to load storage class label ignored prefixes from secret %s/%s: %w",
			cfg.ControllerNamespace, cfg.ConfigSecretName, err)
	}

	log.Trace("check if virtualization module is enabled and if " +
		"the ReplicatedStorageClass has VolumeAccess set to Local")
	var virtualizationEnabled bool
	if replicatedSC.Spec.VolumeAccess == VolumeAccessLocal {
		virtualizationEnabled, err = GetVirtualizationModuleEnabled(ctx, cl, log,
			types.NamespacedName{Name: ControllerConfigMapName, Namespace: cfg.ControllerNamespace})
		if err != nil {
			err = fmt.Errorf("[ReconcileReplicatedStorageClass] error GetVirtualizationModuleEnabled: %w", err)
			return true, err
		}
		log.Trace(fmt.Sprintf("ReplicatedStorageClass has VolumeAccess set "+
			"to Local and virtualization module is %t", virtualizationEnabled))
	}

	poolType, err := getReplicatedStoragePoolType(ctx, cl, replicatedSC.Spec.StoragePool)
	if err != nil {
		return true, fmt.Errorf("[ReconcileReplicatedStorageClass] error getting ReplicatedStoragePool %s: %w", replicatedSC.Spec.StoragePool, err)
	}

	newSC := GetNewStorageClass(replicatedSC, virtualizationEnabled, ignoredLabelPrefixes, poolType)

	if oldSC == nil {
		log.Info("StorageClass with name: " +
			replicatedSC.Name + " not found. Create it.")
		log.Trace(fmt.Sprintf("create StorageClass %+v", newSC))
		if err = CreateStorageClass(ctx, cl, newSC); err != nil {
			return true, fmt.Errorf("error CreateStorageClass %s: %w", replicatedSC.Name, err)
		}
		log.Info("StorageClass with name: " + replicatedSC.Name + " created.")
	} else {
		log.Info("StorageClass with name: Update " + replicatedSC.Name +
			" storage class if needed.")
		shouldRequeue, err := UpdateStorageClassIfNeeded(ctx, cl, apiReader, log, newSC, oldSC, ignoredLabelPrefixes)
		if err != nil {
			if inuse.IsInUse(err) {
				if statusErr := updateReplicatedStorageClassStatus(ctx, cl, log, replicatedSC,
					string(srv.ReplicatedStorageClassPhaseDegraded), err.Error()); statusErr != nil {
					return true, errors.Join(err, statusErr)
				}
				return true, err
			}
			return shouldRequeue, fmt.Errorf("error updateStorageClassIfNeeded: %w", err)
		}
	}

	replicatedSC.Status.Phase = Created
	replicatedSC.Status.Message = "ReplicatedStorageClass and StorageClass are equal."
	// Persist status via the status subresource first: plain Update would silently drop .status changes
	// because the ReplicatedStorageClass CRD enables subresources.status.
	log.Trace(fmt.Sprintf("update ReplicatedStorageClass status %+v", replicatedSC))
	if err = UpdateReplicatedStorageClassStatus(ctx, cl, replicatedSC); err != nil {
		err = fmt.Errorf("[ReconcileReplicatedStorageClassEvent] error UpdateReplicatedStorageClassStatus: %w", err)
		return true, err
	}

	if !slices.Contains(replicatedSC.Finalizers, srv.RSCControllerFinalizerLegacy) {
		replicatedSC.Finalizers = append(replicatedSC.Finalizers,
			srv.RSCControllerFinalizerLegacy)
		// Finalizer is metadata, so it must go through the regular Update (not the status subresource).
		log.Trace(fmt.Sprintf("update ReplicatedStorageClass finalizers %+v", replicatedSC))
		if err = UpdateReplicatedStorageClass(ctx, cl, replicatedSC); err != nil {
			err = fmt.Errorf("[ReconcileReplicatedStorageClassEvent] error UpdateReplicatedStorageClass: %w", err)
			return true, err
		}
	}

	return false, nil
}

func ReconcileDeleteReplicatedStorageClass(
	ctx context.Context,
	cl client.Client,
	apiReader client.Reader,
	log logger.Logger,
	replicatedSC *srv.ReplicatedStorageClass,
	sc *storagev1.StorageClass,
) (bool, error) {
	log = log.Named("ReconcileDeleteReplicatedStorageClass")

	switch replicatedSC.Status.Phase {
	case Failed:
		log.Info("StorageClass with name: " + replicatedSC.Name +
			" was not deleted because the ReplicatedStorageClass is in a Failed state. Deleting only finalizer.")
	// Terminating is this function's own phase for a previous attempt blocked by usage (see
	// below): treat it exactly like Created so a retry keeps checking and deleting the StorageClass.
	case Created, srv.ReplicatedStorageClassPhaseTerminating:
		if sc == nil {
			log.Info("StorageClass with name: " + replicatedSC.Name +
				" no need to delete.")
			break
		}

		usage, err := inuse.StorageClassUsage(ctx, apiReader, sc.Name)
		if err != nil {
			return true, fmt.Errorf("error checking StorageClass %s usage: %w", sc.Name, err)
		}
		if usage.InUse() {
			log.Info("StorageClass with name: " + replicatedSC.Name +
				" cannot be deleted because it is still in use.")
			inUseErr := &inuse.Error{Resource: "StorageClass " + sc.Name, Usage: usage}
			if statusErr := updateReplicatedStorageClassStatus(ctx, cl, log, replicatedSC,
				string(srv.ReplicatedStorageClassPhaseTerminating), inUseErr.Error()); statusErr != nil {
				return true, errors.Join(inUseErr, statusErr)
			}
			return true, inUseErr
		}

		log.Info("StorageClass with name: " + replicatedSC.Name +
			" found. Deleting it.")

		if err := DeleteStorageClass(ctx, cl, sc); err != nil {
			return true, fmt.Errorf("error DeleteStorageClass: %w", err)
		}
		log.Info("StorageClass with name: " + replicatedSC.Name +
			" deleted.")
	}

	log.Info("removing finalizer from ReplicatedStorageClass with name: " +
		replicatedSC.Name)

	replicatedSC.Finalizers = RemoveString(replicatedSC.Finalizers,
		srv.RSCControllerFinalizerLegacy)
	if err := UpdateReplicatedStorageClass(ctx, cl, replicatedSC); err != nil {
		return true, fmt.Errorf("error UpdateReplicatedStorageClass after removing finalizer: %w", err)
	}

	log.Info("finalizer removed from ReplicatedStorageClass with name: " +
		replicatedSC.Name)
	return false, nil
}

func GetClusterZones(ctx context.Context, cl client.Client) (map[string]struct{}, error) {
	nodes := v1.NodeList{}
	if err := cl.List(ctx, &nodes); err != nil {
		return nil, err
	}

	nodeZones := make(map[string]struct{}, len(nodes.Items))

	for _, node := range nodes.Items {
		if zone, exist := node.Labels[ZoneLabel]; exist {
			nodeZones[zone] = struct{}{}
		}
	}

	return nodeZones, nil
}

func ValidateReplicatedStorageClass(replicatedSC *srv.ReplicatedStorageClass, zones map[string]struct{}) (bool, string) {
	var (
		failedMsgBuilder strings.Builder
		validationPassed = true
	)

	failedMsgBuilder.WriteString("Validation of ReplicatedStorageClass failed: ")

	if replicatedSC.Spec.StoragePool == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("StoragePool is empty; ")
	}

	if replicatedSC.Spec.ReclaimPolicy == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("ReclaimPolicy is empty; ")
	}

	switch replicatedSC.Spec.Topology {
	case TopologyTransZonal:
		if len(replicatedSC.Spec.Zones) == 0 {
			validationPassed = false
			failedMsgBuilder.WriteString("Topology is set to 'TransZonal', but zones are not specified; ")
		} else {
			switch replicatedSC.Spec.Replication {
			case ReplicationAvailability, ReplicationConsistencyAndAvailability, "":
				if len(replicatedSC.Spec.Zones) != 3 {
					validationPassed = false
					fmt.Fprintf(&failedMsgBuilder, "Selected unacceptable amount of zones for replication type: %s; correct number of zones should be 3; ", replicatedSC.Spec.Replication)
				}
			case ReplicationNone:
			default:
				validationPassed = false
				fmt.Fprintf(&failedMsgBuilder, "Selected unsupported replication type: %s; ", replicatedSC.Spec.Replication)
			}
		}
	case TopologyZonal:
		if len(replicatedSC.Spec.Zones) != 0 {
			validationPassed = false
			failedMsgBuilder.WriteString("Topology is set to 'Zonal', but zones are specified; ")
		}
	case TopologyIgnored:
		if len(zones) > 0 {
			validationPassed = false
			failedMsgBuilder.WriteString("Setting 'topology' to 'Ignored' is prohibited when zones are present in the cluster; ")
		}
		if len(replicatedSC.Spec.Zones) != 0 {
			validationPassed = false
			failedMsgBuilder.WriteString("Topology is set to 'Ignored', but zones are specified; ")
		}
	default:
		validationPassed = false
		fmt.Fprintf(&failedMsgBuilder, "Selected unsupported topology: %s; ", replicatedSC.Spec.Topology)
	}

	return validationPassed, failedMsgBuilder.String()
}

func UpdateReplicatedStorageClass(ctx context.Context, cl client.Client, replicatedSC *srv.ReplicatedStorageClass) error {
	err := cl.Update(ctx, replicatedSC)
	if err != nil {
		return err
	}
	return nil
}

// UpdateReplicatedStorageClassStatus writes only the .status field of a ReplicatedStorageClass via the status subresource.
// The CRD enables the status subresource (subresources.status: {}), so a plain client.Update silently drops .status changes;
// Status().Update is the only way to persist phase/message on a real apiserver.
func UpdateReplicatedStorageClassStatus(ctx context.Context, cl client.Client, replicatedSC *srv.ReplicatedStorageClass) error {
	err := cl.Status().Update(ctx, replicatedSC)
	if err != nil {
		return err
	}
	return nil
}

func CompareStorageClasses(newSC, oldSC *storagev1.StorageClass) (bool, string) {
	var (
		failedMsgBuilder strings.Builder
		equal            = true
	)

	failedMsgBuilder.WriteString("Old StorageClass and New StorageClass are not equal: ")

	if !reflect.DeepEqual(oldSC.Parameters, newSC.Parameters) {
		equal = false
		fmt.Fprintf(&failedMsgBuilder, "Parameters are not equal (ReplicatedStorageClass parameters: %+v, StorageClass parameters: %+v); ", newSC.Parameters, oldSC.Parameters)
	}

	if oldSC.Provisioner != newSC.Provisioner {
		equal = false
		fmt.Fprintf(&failedMsgBuilder, "Provisioner are not equal (Old StorageClass: %s, New StorageClass: %s); ", oldSC.Provisioner, newSC.Provisioner)
	}

	if *oldSC.ReclaimPolicy != *newSC.ReclaimPolicy {
		equal = false
		fmt.Fprintf(&failedMsgBuilder, "ReclaimPolicy are not equal (Old StorageClass: %s, New StorageClass: %s", string(*oldSC.ReclaimPolicy), string(*newSC.ReclaimPolicy))
	}

	if *oldSC.VolumeBindingMode != *newSC.VolumeBindingMode {
		equal = false
		fmt.Fprintf(&failedMsgBuilder, "VolumeBindingMode are not equal (Old StorageClass: %s, New StorageClass: %s); ", string(*oldSC.VolumeBindingMode), string(*newSC.VolumeBindingMode))
	}

	return equal, failedMsgBuilder.String()
}

func CreateStorageClass(ctx context.Context, cl client.Client, newStorageClass *storagev1.StorageClass) error {
	err := cl.Create(ctx, newStorageClass)
	if err != nil {
		return err
	}
	return nil
}

func GenerateStorageClassFromReplicatedStorageClass(replicatedSC *srv.ReplicatedStorageClass, ignoredLabelPrefixes []string) *storagev1.StorageClass {
	allowVolumeExpansion := true
	reclaimPolicy := v1.PersistentVolumeReclaimPolicy(replicatedSC.Spec.ReclaimPolicy)

	// A value the webhook would have rejected can only appear here on an object
	// that predates the webhook, and this deprecated controller has nowhere to
	// report it: fall back to the module default rather than to ext4's 5%.
	reservedPercent, err := fsreserve.FromMap(replicatedSC.Annotations)
	if err != nil {
		reservedPercent = fsreserve.Default
	}

	storageClassParameters := map[string]string{
		StorageClassParamFSTypeKey:                     FsTypeExt4,
		StorageClassStoragePoolKey:                     replicatedSC.Spec.StoragePool,
		StorageClassParamPlacementPolicyKey:            PlacementPolicyAutoPlaceTopology,
		StorageClassParamNetProtocolKey:                NetProtocolC,
		StorageClassParamNetRRConflictKey:              RrConflictRetryConnect,
		StorageClassParamOnNoDataAccessibleKey:         SuspendIo,
		StorageClassParamOnSuspendedPrimaryOutdatedKey: PrimaryOutdatedForceSecondary,
		ReplicatedStorageClassParamNameKey:             replicatedSC.Name,
	}

	// LINSTOR formats with a bare "mkfs.ext4 -q", which leaves ext4 with its
	// default 5% reserved for the superuser. State the module default of 0%
	// explicitly, and let a StorageClass ask for a different share.
	storageClassParameters[StorageClassParamFSOptsKey] = fmt.Sprintf("-m%d", reservedPercent)

	switch replicatedSC.Spec.Replication {
	case ReplicationNone:
		storageClassParameters[StorageClassPlacementCountKey] = "1"
		storageClassParameters[StorageClassAutoEvictMinReplicaCountKey] = "1"
		storageClassParameters[StorageClassParamAutoQuorumKey] = AutoQuorumDisabled
		storageClassParameters[StorageClassParamAutoAddQuorumTieBreakerKey] = "false"
	case ReplicationAvailability:
		storageClassParameters[StorageClassPlacementCountKey] = "2"
		storageClassParameters[StorageClassAutoEvictMinReplicaCountKey] = "2"
		storageClassParameters[StorageClassParamAutoQuorumKey] = SuspendIo
		storageClassParameters[StorageClassParamAutoAddQuorumTieBreakerKey] = "true"
		storageClassParameters[StorageClassParamOnNoQuorumKey] = SuspendIo
	case ReplicationConsistencyAndAvailability, "":
		storageClassParameters[StorageClassPlacementCountKey] = "3"
		storageClassParameters[StorageClassAutoEvictMinReplicaCountKey] = "3"
		storageClassParameters[StorageClassParamAutoQuorumKey] = SuspendIo
		storageClassParameters[StorageClassParamAutoAddQuorumTieBreakerKey] = "true"
		storageClassParameters[StorageClassParamOnNoQuorumKey] = SuspendIo
		storageClassParameters[QuorumMinimumRedundancyWithPrefixSCKey] = "2"
	}

	var volumeBindingMode storagev1.VolumeBindingMode
	switch replicatedSC.Spec.VolumeAccess {
	case VolumeAccessLocal:
		storageClassParameters[StorageClassParamAllowRemoteVolumeAccessKey] = "false"
		volumeBindingMode = "WaitForFirstConsumer"
	case VolumeAccessEventuallyLocal:
		storageClassParameters[StorageClassParamAutoDiskfulKey] = "30"
		storageClassParameters[StorageClassParamAutoDiskfulAllowCleanupKey] = "true"
		storageClassParameters[StorageClassParamAllowRemoteVolumeAccessKey] = StorageClassParamAllowRemoteVolumeAccessValue
		volumeBindingMode = "WaitForFirstConsumer"
	case VolumeAccessPreferablyLocal:
		storageClassParameters[StorageClassParamAllowRemoteVolumeAccessKey] = StorageClassParamAllowRemoteVolumeAccessValue
		volumeBindingMode = "WaitForFirstConsumer"
	case VolumeAccessAny:
		storageClassParameters[StorageClassParamAllowRemoteVolumeAccessKey] = StorageClassParamAllowRemoteVolumeAccessValue
		volumeBindingMode = "Immediate"
	}

	switch replicatedSC.Spec.Topology {
	case TopologyTransZonal:
		storageClassParameters[StorageClassParamReplicasOnSameKey] = fmt.Sprintf("%s/%s", StorageClassLabelKeyPrefix, replicatedSC.Name)
		storageClassParameters[StorageClassParamReplicasOnDifferentKey] = ZoneLabel
	case TopologyZonal:
		storageClassParameters[StorageClassParamReplicasOnSameKey] = ZoneLabel
		storageClassParameters[StorageClassParamReplicasOnDifferentKey] = "kubernetes.io/hostname"
	case TopologyIgnored:
		storageClassParameters[StorageClassParamReplicasOnDifferentKey] = "kubernetes.io/hostname"
	}

	newStorageClass := &storagev1.StorageClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       StorageClassKind,
			APIVersion: StorageClassAPIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            replicatedSC.Name,
			Namespace:       replicatedSC.Namespace,
			OwnerReferences: nil,
			Finalizers:      []string{StorageClassFinalizerName},
			ManagedFields:   nil,
			Annotations:     map[string]string{RSCStorageClassVolumeSnapshotClassAnnotationKey: RSCStorageClassVolumeSnapshotClassAnnotationValue},
		},
		AllowVolumeExpansion: &allowVolumeExpansion,
		Parameters:           storageClassParameters,
		Provisioner:          StorageClassProvisioner,
		ReclaimPolicy:        &reclaimPolicy,
		VolumeBindingMode:    &volumeBindingMode,
	}

	applyPropagatedLabelsToStorageClass(newStorageClass, replicatedSC.Labels, ignoredLabelPrefixes)

	return newStorageClass
}

func GetReplicatedStorageClass(ctx context.Context, cl client.Client, namespace, name string) (*srv.ReplicatedStorageClass, error) {
	replicatedSC := &srv.ReplicatedStorageClass{}
	err := cl.Get(ctx, client.ObjectKey{
		Name:      name,
		Namespace: namespace,
	}, replicatedSC)

	if err != nil {
		return nil, err
	}

	return replicatedSC, err
}

func GetStorageClass(ctx context.Context, cl client.Client, name string) (*storagev1.StorageClass, error) {
	sc := &storagev1.StorageClass{}
	err := cl.Get(ctx, client.ObjectKey{
		Name: name,
	}, sc)

	if err != nil {
		return nil, err
	}

	return sc, nil
}

func DeleteStorageClass(ctx context.Context, cl client.Client, sc *storagev1.StorageClass) error {
	finalizers := sc.Finalizers
	switch len(finalizers) {
	case 0:
		return cl.Delete(ctx, sc)
	case 1:
		if finalizers[0] != StorageClassFinalizerName {
			return fmt.Errorf("deletion of StorageClass with finalizer %s is not allowed", finalizers[0])
		}
		sc.Finalizers = nil
		if err := cl.Update(ctx, sc); err != nil {
			return fmt.Errorf("error updating StorageClass to remove finalizer %s: %w",
				StorageClassFinalizerName, err)
		}
		return cl.Delete(ctx, sc)
	}
	// The finalizers list contains more than one element — return an error
	return fmt.Errorf("deletion of StorageClass with multiple(%v) finalizers is not allowed", finalizers)
}

// areSlicesEqualIgnoreOrder compares two slices as sets, ignoring order
func areSlicesEqualIgnoreOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	set := make(map[string]struct{}, len(a))
	for _, item := range a {
		set[item] = struct{}{}
	}

	for _, item := range b {
		if _, found := set[item]; !found {
			return false
		}
	}

	return true
}

func updateStorageClassMetaDataIfNeeded(
	ctx context.Context,
	cl client.Client,
	newSC, oldSC *storagev1.StorageClass,
) error {
	needsUpdate := !maps.Equal(oldSC.Labels, newSC.Labels) ||
		!maps.Equal(oldSC.Annotations, newSC.Annotations) ||
		!areSlicesEqualIgnoreOrder(newSC.Finalizers, oldSC.Finalizers)

	if !needsUpdate {
		return nil
	}

	oldSC.Labels = maps.Clone(newSC.Labels)
	oldSC.Annotations = maps.Clone(newSC.Annotations)
	oldSC.Finalizers = slices.Clone(newSC.Finalizers)

	return cl.Update(ctx, oldSC)
}

func canRecreateStorageClass(newSC, oldSC *storagev1.StorageClass) (bool, string) {
	newSCCopy := newSC.DeepCopy()
	oldSCCopy := oldSC.DeepCopy()

	// We can recreate StorageClass only if the following parameters are not equal.
	// If other parameters are not equal, we can't recreate StorageClass and
	// users must delete ReplicatedStorageClass resource and create it again manually.
	// fsOpts is among them: a StorageClass created before fsOpts was introduced
	// lacks it, and the ext4 reserve annotation may change it at any time. It is
	// read only when a volume is formatted, so existing volumes are unaffected.
	delete(newSCCopy.Parameters, QuorumMinimumRedundancyWithPrefixSCKey)
	delete(newSCCopy.Parameters, ReplicatedStorageClassParamNameKey)
	delete(newSCCopy.Parameters, StorageClassParamFSOptsKey)
	delete(newSCCopy.Parameters, StorageClassParamAutoQuorumKey)
	delete(newSCCopy.Parameters, StorageClassParamAutoAddQuorumTieBreakerKey)
	delete(newSCCopy.Parameters, StorageClassParamOnNoQuorumKey)
	delete(oldSCCopy.Parameters, QuorumMinimumRedundancyWithPrefixSCKey)
	delete(oldSCCopy.Parameters, ReplicatedStorageClassParamNameKey)
	delete(oldSCCopy.Parameters, StorageClassParamFSOptsKey)
	delete(oldSCCopy.Parameters, StorageClassParamAutoQuorumKey)
	delete(oldSCCopy.Parameters, StorageClassParamAutoAddQuorumTieBreakerKey)
	delete(oldSCCopy.Parameters, StorageClassParamOnNoQuorumKey)
	return CompareStorageClasses(newSCCopy, oldSCCopy)
}

func recreateStorageClassIfNeeded(
	ctx context.Context,
	cl client.Client,
	apiReader client.Reader,
	log logger.Logger,
	newSC, oldSC *storagev1.StorageClass,
) (isRecreated, shouldRequeue bool, err error) {
	log = log.Named("recreateStorageClassIfNeeded")

	equal, msg := CompareStorageClasses(newSC, oldSC)
	log.Trace(fmt.Sprintf("msg after compare: %s", msg))
	if equal {
		log.Info("old and new StorageClass are equal." +
			"No need to recreate StorageClass.")
		return false, false, nil
	}

	log.Info("ReplicatedStorageClass and StorageClass are not equal." +
		"Check if StorageClass can be recreated.")
	canRecreate, msg := canRecreateStorageClass(newSC, oldSC)
	if !canRecreate {
		err := fmt.Errorf("[recreateStorageClassIfNeeded] The StorageClass cannot be recreated because "+
			"its parameters are not equal: %s", msg)
		return false, false, err
	}

	usage, err := inuse.StorageClassUsage(ctx, apiReader, oldSC.Name)
	if err != nil {
		return false, true, fmt.Errorf("[recreateStorageClassIfNeeded] error checking StorageClass %s usage: %w", oldSC.Name, err)
	}
	if usage.InUse() {
		log.Info("StorageClass with name: " + oldSC.Name + " cannot be recreated because it is still in use.")
		return false, true, &inuse.Error{Resource: "StorageClass " + oldSC.Name, Usage: usage}
	}

	log.Info("StorageClass will be recreated.")
	if err := DeleteStorageClass(ctx, cl, oldSC); err != nil {
		err = fmt.Errorf("[recreateStorageClassIfNeeded] error DeleteStorageClass: %w", err)
		return false, true, err
	}

	log.Info("StorageClass with name: " + oldSC.Name + " deleted. Recreate it.")
	if err := CreateStorageClass(ctx, cl, newSC); err != nil {
		err = fmt.Errorf("[recreateStorageClassIfNeeded] error CreateStorageClass: %w", err)
		return false, true, err
	}
	log.Info("StorageClass with name: " + newSC.Name + " recreated.")
	return true, false, nil
}

func getReplicatedStoragePoolType(ctx context.Context, cl client.Client, name string) (srv.ReplicatedStoragePoolType, error) {
	if name == "" {
		return "", nil
	}
	rsp := &srv.ReplicatedStoragePool{}
	if err := cl.Get(ctx, client.ObjectKey{Name: name}, rsp); err != nil {
		if k8serrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return rsp.Spec.Type, nil
}

func GetNewStorageClass(replicatedSC *srv.ReplicatedStorageClass, virtualizationEnabled bool, ignoredLabelPrefixes []string, poolType srv.ReplicatedStoragePoolType) *storagev1.StorageClass {
	newSC := GenerateStorageClassFromReplicatedStorageClass(replicatedSC, ignoredLabelPrefixes)
	if poolType != srv.ReplicatedStoragePoolTypeLVMThin {
		delete(newSC.Annotations, RSCStorageClassVolumeSnapshotClassAnnotationKey)
	}
	// Do NOT add the virtualization annotation `virtualdisk.virtualization.deckhouse.io/access-mode: ReadWriteOnce` if the source ReplicatedStorageClass
	// has  replicatedstorageclass.storage.deckhouse.io/ignore-local: "true".
	ignoreLocal, _ := strconv.ParseBool(
		replicatedSC.Annotations[StorageClassIgnoreLocalAnnotationKey],
	)

	if replicatedSC.Spec.VolumeAccess == VolumeAccessLocal && virtualizationEnabled && !ignoreLocal {
		if newSC.Annotations == nil {
			newSC.Annotations = make(map[string]string, 1)
		}
		newSC.Annotations[StorageClassVirtualizationAnnotationKey] = StorageClassVirtualizationAnnotationValue
	}
	return newSC
}

func DoUpdateStorageClass(
	newSC *storagev1.StorageClass,
	oldSC *storagev1.StorageClass,
	ignoredLabelPrefixes []string,
) {
	// Copy labels from oldSC that are not managed from the ReplicatedStorageClass
	// (e.g. operational labels set by the RSC watcher), but never re-add labels
	// whose keys match ignoredLabelPrefixes.
	if len(oldSC.Labels) > 0 {
		if newSC.Labels == nil {
			newSC.Labels = make(map[string]string)
		}
		for k, v := range oldSC.Labels {
			if isIgnoredLabelKey(k, ignoredLabelPrefixes) {
				continue
			}
			if _, exists := newSC.Labels[k]; !exists {
				newSC.Labels[k] = v
			}
		}
	}

	copyAnnotations := maps.Clone(oldSC.Annotations)
	delete(copyAnnotations, StorageClassVirtualizationAnnotationKey)
	if _, ok := newSC.Annotations[RSCStorageClassVolumeSnapshotClassAnnotationKey]; !ok {
		delete(copyAnnotations, RSCStorageClassVolumeSnapshotClassAnnotationKey)
	}

	// Copy relevant Annotations from oldSC to newSC, excluding StorageClassVirtualizationAnnotationKey
	if len(copyAnnotations) > 0 {
		if newSC.Annotations == nil {
			newSC.Annotations = copyAnnotations
		} else {
			updateMap(newSC.Annotations, copyAnnotations)
		}
	}

	// Copy Finalizers from oldSC to newSC, avoiding duplicates
	if len(oldSC.Finalizers) > 0 {
		finalizersSet := make(map[string]struct{}, len(newSC.Finalizers))
		for _, f := range newSC.Finalizers {
			finalizersSet[f] = struct{}{}
		}
		for _, f := range oldSC.Finalizers {
			if _, exists := finalizersSet[f]; !exists {
				newSC.Finalizers = append(newSC.Finalizers, f)
				finalizersSet[f] = struct{}{}
			}
		}
	}
}

func UpdateStorageClassIfNeeded(
	ctx context.Context,
	cl client.Client,
	apiReader client.Reader,
	log logger.Logger,
	newSC *storagev1.StorageClass,
	oldSC *storagev1.StorageClass,
	ignoredLabelPrefixes []string,
) (bool, error) {
	log = log.Named("UpdateStorageClassIfNeeded")

	DoUpdateStorageClass(newSC, oldSC, ignoredLabelPrefixes)
	log.Trace(fmt.Sprintf("old StorageClass %+v", oldSC))
	log.Trace(fmt.Sprintf("updated StorageClass %+v", newSC))

	isRecreated, shouldRequeue, err := recreateStorageClassIfNeeded(ctx, cl, apiReader, log, newSC, oldSC)
	if err != nil || isRecreated {
		return shouldRequeue, err
	}

	if err := updateStorageClassMetaDataIfNeeded(ctx, cl, newSC, oldSC); err != nil {
		return true, err
	}

	return shouldRequeue, nil
}

func RemoveString(slice []string, s string) (result []string) {
	for _, value := range slice {
		if value != s {
			result = append(result, value)
		}
	}
	return
}

func updateReplicatedStorageClassStatus(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	replicatedSC *srv.ReplicatedStorageClass,
	phase string,
	reason string,
) error {
	replicatedSC.Status.Phase = srv.ReplicatedStorageClassPhase(phase)
	replicatedSC.Status.Message = reason
	log.Named("updateReplicatedStorageClassStatus").Trace(fmt.Sprintf("update ReplicatedStorageClass %+v", replicatedSC))
	return UpdateReplicatedStorageClassStatus(ctx, cl, replicatedSC)
}

func updateMap(dst, src map[string]string) {
	for k, v := range src {
		if _, exists := dst[k]; !exists {
			dst[k] = v
		}
	}
}
