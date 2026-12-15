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
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/fsreserve"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/lib/go/common/reconciliation/flow"
)

// ──────────────────────────────────────────────────────────────────────────────
// Wiring / construction
//

type Reconciler struct {
	cl client.Client
	// apiReader is an uncached, cluster-wide reader for the in-use check that gates deleting or
	// recreating the StorageClass: it must see a PV or PVC the instant it is created, not after
	// the cache catches up. BuildController sets it to mgr.GetAPIReader(); NewReconciler defaults
	// it to cl so tests that only wire a single fake client still get correct behavior.
	apiReader client.Reader
	// recorder records an Event on the RSC when a status patch moves its Ready
	// condition. BuildController sets it; nil records nothing.
	recorder             conditions.EventRecorder
	ignoredLabelPrefixes []string
}

// storageClassConflictRequeueInterval is how often an RSC whose name is held by
// a StorageClass of another provisioner checks whether the name is free.
const storageClassConflictRequeueInterval = time.Minute

// storageClassInUseRequeueInterval is how often an RSC whose StorageClass cannot be deleted or
// recreated because PVs or unbound PVCs still reference it checks whether it is still in use.
const storageClassInUseRequeueInterval = time.Minute

var _ reconcile.Reconciler = (*Reconciler)(nil)

func NewReconciler(cl client.Client) *Reconciler {
	return &Reconciler{cl: cl, apiReader: cl}
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile
//

// Reconcile pattern: Pure orchestration
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	rf := flow.BeginRootReconcile(ctx)

	// Get RSC. Returns nil if not found (already deleted).
	rsc, err := r.getRSC(rf.Ctx(), req.Name)
	if err != nil {
		return rf.Fail(err).ToCtrl()
	}

	// Get RVs referencing this RSC.
	rvs, err := r.getSortedRVsByRSC(rf.Ctx(), req.Name)
	if err != nil {
		return rf.Fail(err).ToCtrl()
	}

	// Get all RSPs that reference this RSC (via usedBy).
	usedStoragePoolNames, err := r.getUsedStoragePoolNames(rf.Ctx(), req.Name)
	if err != nil {
		return rf.Fail(err).ToCtrl()
	}

	// If RSC is deleted (or being deleted with no RVs), clean up usedBy and remove finalizer.
	if rscShouldBeDeleted(rsc, rvs) {
		return r.reconcileDeletion(rf.Ctx(), req.Name, rsc, usedStoragePoolNames).ToCtrl()
	}

	// Reconcile migration from RSP (deprecated storagePool field).
	if rsc.Spec.StoragePool != "" { //nolint:staticcheck // SA1019: migration from deprecated StoragePool
		if outcome := r.reconcileMigrationFromRSP(rf.Ctx(), rsc); outcome.ShouldReturn() {
			return outcome.ToCtrl()
		}
	}

	// Validate that Storage is present (after migration had a chance to fill it).
	if rsc.Spec.Storage == nil {
		base := rsc.DeepCopy()
		applyReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondReadyReasonInvalidConfiguration,
			"spec.storage is required")
		phase, message := computePhaseAndMessage(rsc)
		applyPhase(rsc, phase, message)
		if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
			return rf.Fail(err).ToCtrl()
		}
		return rf.Done().ToCtrl()
	}

	// Fill controller-managed defaults for optional spec fields.
	if needsDefaults(rsc) {
		if outcome := r.reconcileDefaults(rf.Ctx(), rsc); outcome.ShouldReturn() {
			return outcome.ToCtrl()
		}
	}

	// Reconcile migration from old configuration format (missing FTT/GMDR/storagePoolName fields).
	if needsConfigurationFormatMigration(rsc) {
		if outcome := r.reconcileMigrationConfigurationFormat(rf.Ctx(), rsc); outcome.ShouldReturn() {
			return outcome.ToCtrl()
		}
	}

	// Reconcile metadata (finalizer management).
	if outcome := r.reconcileMetadata(rf.Ctx(), rsc); outcome.ShouldReturn() {
		return outcome.ToCtrl()
	}

	// Compute target storage pool name (cached if already computed for this generation).
	targetStoragePoolName := computeTargetStoragePool(rsc)

	// Ensure auto-generated RSP exists and is configured.
	rsp, outcome := r.reconcileRSP(rf.Ctx(), rsc, targetStoragePoolName)
	if outcome.ShouldReturn() {
		return outcome.ToCtrl()
	}

	// Reconcile StorageClass (create/update SC alongside RSC lifecycle).
	if outcome := r.reconcileStorageClass(rf.Ctx(), rsc); outcome.ShouldReturn() {
		return outcome.ToCtrl()
	}

	// A terminating RSC keeps the StorageClass while PVs or unbound PVCs still use it.
	inUseMessage, err := r.getTerminatingStorageClassInUseMessage(rf.Ctx(), rsc)
	if err != nil {
		return rf.Fail(err).ToCtrl()
	}

	// Take patch base before mutations.
	base := rsc.DeepCopy()
	prevReady := objutilv1.GetStatusCondition(rsc, v1alpha1.ReplicatedStorageClassCondReadyType)
	if prevReady != nil {
		prevReady = prevReady.DeepCopy()
	}

	eo := flow.MergeEnsures(
		// Ensure storagePool name and condition are up to date.
		ensureStoragePool(rf.Ctx(), rsc, targetStoragePoolName, rsp),

		// Ensure configuration is up to date based on RSP state.
		ensureConfiguration(rf.Ctx(), rsc, rsp),

		// Ensure volume summary and conditions.
		ensureVolumeSummaryAndConditions(rf.Ctx(), rsc, rvs),

		// Report the StorageClass in use by PVs/PVCs while the RSC is terminating.
		ensureStorageClassInUse(rf.Ctx(), rsc, inUseMessage, prevReady),

		// Derive phase and message from conditions (must be last — reads conditions set above).
		ensurePhaseAndMessage(rf.Ctx(), rsc),
	)

	// Patch if changed. ensureConfiguration may set Ready=True and ensureStorageClassInUse set it
	// back, so a pass can report a change that leaves the status as it was.
	if eo.DidChange() && !apiequality.Semantic.DeepEqual(base.Status, rsc.Status) {
		if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
			return rf.Fail(err).ToCtrl()
		}
	}

	// Release storage pools that are no longer used.
	outcome = r.reconcileUnusedRSPs(rf.Ctx(), rsc, usedStoragePoolNames)
	if inUseMessage != "" {
		// PVs and PVCs are not watched: check again later whether the StorageClass is still in use.
		outcome = flow.MergeReconciles(outcome, rf.DoneAndRequeueAfter(storageClassInUseRequeueInterval))
	}
	return outcome.ToCtrl()
}

// getTerminatingStorageClassInUseMessage returns the Ready=False/InUse message when the RSC is
// terminating and its StorageClass (of our provisioner) is still used by PVs or unbound PVCs.
// Returns an empty string otherwise.
func (r *Reconciler) getTerminatingStorageClassInUseMessage(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (string, error) {
	if rsc.DeletionTimestamp == nil {
		return "", nil
	}
	sc, err := r.getStorageClass(ctx, rsc.Name)
	if err != nil {
		return "", err
	}
	if sc == nil || sc.Provisioner != v1alpha1.CSIProvisioner {
		return "", nil
	}
	usage, err := inuse.StorageClassUsage(ctx, r.apiReader, sc.Name)
	if err != nil {
		return "", err
	}
	if !usage.InUse() {
		return "", nil
	}
	return fmt.Sprintf("Cannot delete StorageClass %q: %s", sc.Name, usage), nil
}

// ensureStorageClassInUse sets Ready=False (InUse) while the terminating RSC waits for PVs or PVCs
// of its StorageClass. An empty message means the StorageClass is not in use; nothing is changed.
func ensureStorageClassInUse(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	inUseMessage string,
	prevReady *metav1.Condition, // Ready as it was before this pass; may be nil
) (outcome flow.EnsureOutcome) {
	ef := flow.BeginEnsure(ctx, "storageclass-in-use")
	defer ef.OnEnd(&outcome)

	if inUseMessage == "" {
		return ef.Ok()
	}
	msg := inUseMessage
	if total := rsc.Status.Volumes.Total; total != nil && *total > 0 {
		msg = fmt.Sprintf("%s; waiting for %d volume(s) to be deleted", msg, *total)
	}
	changed := applyReadyCondFalse(rsc, v1alpha1.ReplicatedStorageClassCondReadyReasonInUse, msg)

	// ensureConfiguration sets Ready=True on every pass, which moved lastTransitionTime. Ready stays
	// False across this pass, so keep the time the status last changed, whatever the reason or the
	// message are (the contract of objutilv1.SetStatusCondition).
	if prevReady != nil && prevReady.Status == metav1.ConditionFalse {
		for i := range rsc.Status.Conditions {
			if rsc.Status.Conditions[i].Type == v1alpha1.ReplicatedStorageClassCondReadyType {
				rsc.Status.Conditions[i].LastTransitionTime = prevReady.LastTransitionTime
			}
		}
	}
	return ef.Ok().ReportChangedIf(changed)
}

// rscShouldBeDeleted returns true if the RSC is marked for deletion and has no RVs blocking it.
func rscShouldBeDeleted(rsc *v1alpha1.ReplicatedStorageClass, rvs []rvView) bool {
	return rsc == nil || (rsc.DeletionTimestamp != nil && len(rvs) == 0)
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: deletion
//

// reconcileDeletion handles RSC deletion: releases all RSPs from usedBy, then removes the finalizer.
//
// Reconcile pattern: Pure orchestration
func (r *Reconciler) reconcileDeletion(
	ctx context.Context,
	rscName string,
	rsc *v1alpha1.ReplicatedStorageClass, // may be nil if already deleted
	usedStoragePoolNames []string,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "deletion")
	defer rf.OnEnd(&outcome)

	// Clean up StorageClass (may be orphaned if RSC was already deleted from API).
	oldSC, err := r.getStorageClass(rf.Ctx(), rscName)
	if err != nil {
		return rf.Fail(err)
	}
	if oldSC != nil && oldSC.Provisioner == v1alpha1.CSIProvisioner {
		usage, err := inuse.StorageClassUsage(rf.Ctx(), r.apiReader, oldSC.Name)
		if err != nil {
			return rf.Fail(err)
		}
		if usage.InUse() {
			msg := fmt.Sprintf("Cannot delete StorageClass %q: %s", oldSC.Name, usage)
			if rsc != nil {
				base := rsc.DeepCopy()
				changed := applyReadyCondFalse(rsc, v1alpha1.ReplicatedStorageClassCondReadyReasonInUse, msg)
				changed = applyPhase(rsc, v1alpha1.ReplicatedStorageClassPhaseTerminating, msg) || changed
				if changed {
					if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
						return rf.Fail(err)
					}
				}
			}
			return rf.DoneAndRequeueAfter(storageClassInUseRequeueInterval)
		}
		if objutilv1.HasFinalizer(oldSC, v1alpha1.StorageClassFinalizer) {
			base := oldSC.DeepCopy()
			objutilv1.RemoveFinalizer(oldSC, v1alpha1.StorageClassFinalizer)
			if err := r.patchStorageClass(rf.Ctx(), oldSC, base); err != nil {
				return rf.Fail(err)
			}
		}
		if err := r.deleteStorageClass(rf.Ctx(), oldSC); err != nil {
			return rf.Fail(err)
		}
	}

	// Release all RSPs that reference this RSC.
	outcomes := make([]flow.ReconcileOutcome, 0, len(usedStoragePoolNames))
	for _, rspName := range usedStoragePoolNames {
		outcomes = append(outcomes, r.reconcileRSPRelease(rf.Ctx(), rscName, rspName))
	}
	if merged := flow.MergeReconciles(outcomes...); merged.ShouldReturn() {
		return merged
	}

	// All RSPs released. Remove finalizers (including legacy from old controller).
	if rsc != nil {
		hasFinalizer := objutilv1.HasFinalizer(rsc, v1alpha1.RSCControllerFinalizer)
		hasLegacyFinalizer := objutilv1.HasFinalizer(rsc, v1alpha1.RSCControllerFinalizerLegacy)
		if hasFinalizer || hasLegacyFinalizer {
			base := rsc.DeepCopy()
			if hasFinalizer {
				objutilv1.RemoveFinalizer(rsc, v1alpha1.RSCControllerFinalizer)
			}
			if hasLegacyFinalizer {
				objutilv1.RemoveFinalizer(rsc, v1alpha1.RSCControllerFinalizerLegacy)
			}
			if err := r.patchRSC(rf.Ctx(), rsc, base); err != nil {
				return rf.Fail(err)
			}
		}
	}

	return rf.Done()
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: migration-from-rsp
//

// reconcileMigrationFromRSP migrates StoragePool to spec.Storage.
//
// Precondition: rsc.Spec.StoragePool != "" (checked by caller)
//
// Reconcile pattern: Target-state driven
//
// Logic:
//   - If RSP not found → set conditions (Ready=False, StoragePoolReady=False), patch status, return Done
//   - If RSP found and spec.storage is empty → copy type+lvmVolumeGroups to spec.storage, clear storagePool
//   - If RSP found and spec.storage is already set → keep spec.storage (it is authoritative;
//     overwriting it from the deprecated reference would silently move the class to another pool),
//     only clear the deprecated storagePool; on a content conflict, log it and continue
func (r *Reconciler) reconcileMigrationFromRSP(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "migration-from-rsp", "rsp", rsc.Spec.StoragePool) //nolint:staticcheck // SA1019: migration from deprecated StoragePool
	defer rf.OnEnd(&outcome)

	rsp, err := r.getRSP(rf.Ctx(), rsc.Spec.StoragePool) //nolint:staticcheck // SA1019: migration from deprecated StoragePool
	if err != nil {
		return rf.Fail(err)
	}

	// RSP not found - set conditions, phase, and wait.
	if rsp == nil {
		base := rsc.DeepCopy()
		changed := applyReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondReadyReasonWaitingForStoragePool,
			fmt.Sprintf("Cannot migrate from storagePool field: ReplicatedStoragePool %q not found", rsc.Spec.StoragePool)) //nolint:staticcheck // SA1019: migration from deprecated StoragePool
		changed = applyStoragePoolReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondStoragePoolReadyReasonStoragePoolNotFound,
			fmt.Sprintf("ReplicatedStoragePool %q not found", rsc.Spec.StoragePool)) || changed //nolint:staticcheck // SA1019: migration from deprecated StoragePool
		phase, message := computePhaseAndMessage(rsc)
		changed = applyPhase(rsc, phase, message) || changed
		if changed {
			if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
				return rf.Fail(err)
			}
		}
		return rf.Done()
	}

	// RSP found. Build the storage configuration that the deprecated storagePool maps to.
	// Clone LVMVolumeGroups to avoid aliasing.
	lvmVolumeGroups := make([]v1alpha1.ReplicatedStoragePoolLVMVolumeGroups, len(rsp.Spec.LVMVolumeGroups))
	copy(lvmVolumeGroups, rsp.Spec.LVMVolumeGroups)
	migratedStorage := &v1alpha1.ReplicatedStorageClassStorage{
		Type:            rsp.Spec.Type,
		LVMVolumeGroups: lvmVolumeGroups,
	}

	base := rsc.DeepCopy()

	// spec.storage is the authoritative storage configuration. Legacy objects may carry both
	// storagePool and storage (a legacy install admitted them before its RSC webhook started
	// rejecting spec.storage, so that state is reachable). Never overwrite an already populated
	// spec.storage from the deprecated reference: that would silently replace an explicit value
	// and move the class to another storage pool. Keep spec.storage and only drop the deprecated
	// storagePool.
	//
	// A content conflict is reported in the log only, not in status: it is resolved
	// by the patch below, so a status written here would be overwritten by the very next
	// reconcile (the patch bumps the generation and requeues the class). Such a one-pass
	// Ready=False/InvalidConfiguration is invisible to an operator, yet the linstor-migrator may
	// catch it, read the phase as terminal and block the volumes of the class for good.
	if rsc.Spec.Storage != nil {
		conflict := !isStorageInSync(rsc, migratedStorage)
		storagePool := rsc.Spec.StoragePool //nolint:staticcheck // SA1019: reported in the conflict warning below

		rsc.Spec.StoragePool = "" //nolint:staticcheck // SA1019: dropping deprecated field, keeping authoritative spec.storage
		if err := r.patchRSC(rf.Ctx(), rsc, base); err != nil {
			return rf.Fail(err)
		}

		if conflict {
			rf.Log().Info("spec.storagePool and spec.storage were both set with conflicting content; "+
				"the deprecated spec.storagePool was dropped and spec.storage kept unchanged (spec.storage takes precedence)",
				"droppedStoragePool", storagePool,
				"droppedStorage", migratedStorage,
				"keptStorage", rsc.Spec.Storage)
		}

		return rf.Continue()
	}

	// spec.storage not yet set: perform the normal migration.
	rsc.Spec.Storage = migratedStorage
	rsc.Spec.StoragePool = "" //nolint:staticcheck // SA1019: migration from deprecated StoragePool

	if err := r.patchRSC(rf.Ctx(), rsc, base); err != nil {
		return rf.Fail(err)
	}

	return rf.Continue()
}

// isStorageInSync reports whether spec.storage already describes the target storage.
//
// spec.storage.lvmVolumeGroups is a listType=map keyed by name, so element order carries no
// meaning — the apiserver and server-side apply are free to reorder it. A positional comparison
// would therefore report a difference for two lists that describe the same storage, so the
// groups are compared as a set. Clones are sorted to keep both inputs read-only.
func isStorageInSync(rsc *v1alpha1.ReplicatedStorageClass, target *v1alpha1.ReplicatedStorageClassStorage) bool {
	storage := rsc.Spec.Storage
	if storage == nil || target == nil {
		return storage == target
	}
	if storage.Type != target.Type {
		return false
	}

	byName := func(a, b v1alpha1.ReplicatedStoragePoolLVMVolumeGroups) int {
		return strings.Compare(a.Name, b.Name)
	}
	current := slices.Clone(storage.LVMVolumeGroups)
	intended := slices.Clone(target.LVMVolumeGroups)
	slices.SortFunc(current, byName)
	slices.SortFunc(intended, byName)

	return slices.Equal(current, intended)
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: defaults
//

// needsDefaults returns true if any controller-managed optional spec fields are nil.
func needsDefaults(rsc *v1alpha1.ReplicatedStorageClass) bool {
	return rsc.Spec.SystemNetworkNames == nil ||
		rsc.Spec.ConfigurationRolloutStrategy == nil ||
		rsc.Spec.EligibleNodesConflictResolutionStrategy == nil ||
		rsc.Spec.EligibleNodesPolicy == nil
}

// reconcileDefaults fills controller-managed defaults for optional spec fields and persists them.
// After this step, SystemNetworkNames, ConfigurationRolloutStrategy,
// EligibleNodesConflictResolutionStrategy, and EligibleNodesPolicy are guaranteed non-nil.
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileDefaults(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "defaults")
	defer rf.OnEnd(&outcome)

	base := rsc.DeepCopy()
	applySpecDefaults(rsc)

	if err := r.patchRSC(rf.Ctx(), rsc, base); err != nil {
		return rf.Fail(err)
	}

	return rf.Continue()
}

// applySpecDefaults fills nil optional spec fields with default values.
//
// These defaults deliberately live here and NOT as +kubebuilder:default on the CRD. The legacy
// control-plane webhook (validateLegacySpecFields, reached when NEW_CONTROL_PLANE is unset)
// rejects an RSC that has any of these fields set, and schema defaults are applied before that
// webhook runs — so moving them to the schema would break RSC on every legacy installation.
// Revisit once the legacy control plane is gone.
func applySpecDefaults(rsc *v1alpha1.ReplicatedStorageClass) {
	if rsc.Spec.SystemNetworkNames == nil {
		rsc.Spec.SystemNetworkNames = []string{"Internal"}
	}
	if rsc.Spec.ConfigurationRolloutStrategy == nil {
		rsc.Spec.ConfigurationRolloutStrategy = &v1alpha1.ReplicatedStorageClassConfigurationRolloutStrategy{
			Type: v1alpha1.ConfigurationRolloutRollingUpdate,
			RollingUpdate: &v1alpha1.ReplicatedStorageClassConfigurationRollingUpdateStrategy{
				MaxParallel: 5,
			},
		}
	}
	if rsc.Spec.EligibleNodesConflictResolutionStrategy == nil {
		rsc.Spec.EligibleNodesConflictResolutionStrategy = &v1alpha1.ReplicatedStorageClassEligibleNodesConflictResolutionStrategy{
			Type: v1alpha1.EligibleNodesConflictResolutionRollingRepair,
		}
	}
	if rsc.Spec.EligibleNodesPolicy == nil {
		rsc.Spec.EligibleNodesPolicy = &v1alpha1.ReplicatedStoragePoolEligibleNodesPolicy{
			NotReadyGracePeriod: metav1.Duration{Duration: 10 * time.Minute},
		}
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: migration-configuration-format
//

// reconcileMigrationConfigurationFormat migrates old-format status.configuration
// that is missing fields added in the new CRD (failuresToTolerate, guaranteedMinimumDataRedundancy,
// replicatedStoragePoolName). Old-format objects cannot be patched because CEL XValidation
// rules on ReplicatedVolumeConfiguration fail with "no such key" for absent fields.
// Nilling out configuration allows ensureConfiguration to rewrite it from scratch.
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileMigrationConfigurationFormat(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "migration-configuration-format")
	defer rf.OnEnd(&outcome)

	base := rsc.DeepCopy()
	rsc.Status.Configuration = nil
	rsc.Status.ConfigurationGeneration = 0

	if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
		return rf.Fail(err)
	}

	return rf.Continue()
}

// needsConfigurationFormatMigration detects old-format status.configuration
// written by the previous controller version. Old format has only topology and
// volumeAccess; new format always includes replicatedStoragePoolName (MinLength=1).
func needsConfigurationFormatMigration(rsc *v1alpha1.ReplicatedStorageClass) bool {
	return rsc.Status.Configuration != nil &&
		rsc.Status.Configuration.ReplicatedStoragePoolName == ""
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: metadata
//

// reconcileMetadata ensures the controller finalizer is present.
//
// Precondition: RSC exists. A terminating RSC that still has volumes reaches this step too
// (reconcileDeletion handles only a terminating RSC without volumes).
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileMetadata(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "metadata")
	defer rf.OnEnd(&outcome)

	needsPatch := false
	base := rsc.DeepCopy()

	// Migrate legacy finalizer from the old controller to the new one.
	if objutilv1.HasFinalizer(rsc, v1alpha1.RSCControllerFinalizerLegacy) {
		objutilv1.RemoveFinalizer(rsc, v1alpha1.RSCControllerFinalizerLegacy)
		needsPatch = true
	}

	// Ensure the current controller finalizer is set.
	if !objutilv1.HasFinalizer(rsc, v1alpha1.RSCControllerFinalizer) {
		objutilv1.AddFinalizer(rsc, v1alpha1.RSCControllerFinalizer)
		needsPatch = true
	}

	if !needsPatch {
		return rf.Continue()
	}

	if err := r.patchRSC(rf.Ctx(), rsc, base); err != nil {
		return rf.Fail(err)
	}

	return rf.Continue()
}

// --- Ensure helpers ---

// ensurePhaseAndMessage derives phase and message from conditions, deletion state,
// and rollout strategy state, then applies them to status.
func ensurePhaseAndMessage(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
) (outcome flow.EnsureOutcome) {
	ef := flow.BeginEnsure(ctx, "phase-and-message")
	defer ef.OnEnd(&outcome)

	phase, message := computePhaseAndMessage(rsc)
	changed := applyPhase(rsc, phase, message)
	return ef.Ok().ReportChangedIf(changed)
}

// ensureStoragePool ensures status.storagePoolName and StoragePoolReady condition are up to date.
//
// Logic:
//   - If storagePool not in sync → update status.storagePoolName and status.storagePoolBasedOnGeneration
//   - If rsp == nil → set StoragePoolReady=False (not found)
//   - If rsp != nil → copy Ready condition from RSP to our StoragePoolReady
func ensureStoragePool(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	targetStoragePoolName string,
	rsp *v1alpha1.ReplicatedStoragePool,
) (outcome flow.EnsureOutcome) {
	ef := flow.BeginEnsure(ctx, "storage-pool")
	defer ef.OnEnd(&outcome)

	// Update storagePoolName.
	changed := applyStoragePool(rsc, targetStoragePoolName)

	// Update StoragePoolReady condition based on RSP existence and state.
	if rsp == nil {
		changed = applyStoragePoolReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondStoragePoolReadyReasonStoragePoolNotFound,
			fmt.Sprintf("ReplicatedStoragePool %q not found", targetStoragePoolName)) || changed
	} else {
		changed = applyStoragePoolReadyCondFromRSP(rsc, rsp) || changed
	}

	return ef.Ok().ReportChangedIf(changed)
}

// ensureConfiguration ensures configuration is up to date based on RSP state.
//
// The configuration is accepted when it is in sync with the current generation: that is the
// gate rv_controller uses to hand the configuration to volumes. Ready=False tells the two
// failure modes apart by that gate. While the configuration of the current spec is not
// accepted, new volumes wait for it (WaitingForStoragePool, InsufficientEligibleNodes). Once it
// is accepted, it stays in effect and new volumes keep getting it even if the pool degrades
// later (Degraded).
//
// Algorithm:
//  1. Panic if StoragePoolBasedOnGeneration != Generation (caller bug).
//  2. If StoragePoolReady != True: set Ready=False (Degraded if accepted, otherwise
//     WaitingForStoragePool) and return.
//  3. If RSP.EligibleNodesRevision changed OR configuration is not in sync:
//     - Validate RSP.EligibleNodes against topology/replication requirements.
//     - If invalid: Ready=False (Degraded if accepted, else InsufficientEligibleNodes), return.
//     - Update rsc.status.StoragePoolEligibleNodesRevision if changed.
//  4. If ConfigurationGeneration == Generation: done (configuration already in sync).
//  5. Otherwise: apply new Configuration, set ConfigurationGeneration.
func ensureConfiguration(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	rsp *v1alpha1.ReplicatedStoragePool,
) (outcome flow.EnsureOutcome) {
	ef := flow.BeginEnsure(ctx, "configuration")
	defer ef.OnEnd(&outcome)

	// 1. Panic if StoragePoolBasedOnGeneration != Generation (caller bug).
	if rsc.Status.StoragePoolBasedOnGeneration != rsc.Generation {
		panic(fmt.Sprintf("ensureConfiguration: StoragePoolBasedOnGeneration (%d) != Generation (%d); ensureStoragePool must be called first",
			rsc.Status.StoragePoolBasedOnGeneration, rsc.Generation))
	}

	changed := false

	// Whether the configuration of the current spec is accepted; decided before any change below.
	accepted := isConfigurationInSync(rsc)

	// Compute diff message for use in Ready=False messages.
	pendingDiffMsg := computePendingConfigurationDiffMessage(rsc, rsc.Status.StoragePoolName)

	// 2. If StoragePoolReady != True: set Ready=False and return.
	if !objutilv1.IsStatusConditionPresentAndTrue(rsc, v1alpha1.ReplicatedStorageClassCondStoragePoolReadyType) {
		if accepted {
			changed = applyReadyCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondReadyReasonDegraded,
				fmt.Sprintf("Storage pool %s is not ready (see StoragePoolReady); %s",
					rsc.Status.StoragePoolName, computeConfigurationInEffectMessage(rsc)))
			return ef.Ok().ReportChangedIf(changed)
		}
		msg := "Waiting for ReplicatedStoragePool to become ready"
		if pendingDiffMsg != "" {
			msg = pendingDiffMsg + ". " + msg
		}
		changed = applyReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondReadyReasonWaitingForStoragePool,
			msg)
		return ef.Ok().ReportChangedIf(changed)
	}

	// 3. Validate eligibleNodes if revision changed OR configuration is not in sync
	//    (spec.replication/topology may have changed without RSP revision change).
	needsValidation := rsp.Status.EligibleNodesRevision != rsc.Status.StoragePoolEligibleNodesRevision ||
		!accepted
	if needsValidation {
		if err := validateEligibleNodes(rsp.Status.EligibleNodes, rsc.Spec.Topology, rsc.Spec.GetFTT(), rsc.Spec.GetGMDR()); err != nil {
			if accepted {
				changed = applyReadyCondFalse(rsc,
					v1alpha1.ReplicatedStorageClassCondReadyReasonDegraded,
					err.Error()+"; "+computeConfigurationInEffectMessage(rsc))
				return ef.Ok().ReportChangedIf(changed)
			}
			msg := err.Error()
			if pendingDiffMsg != "" {
				msg = pendingDiffMsg + ". " + msg
			}
			changed = applyReadyCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondReadyReasonInsufficientEligibleNodes,
				msg)
			return ef.Ok().ReportChangedIf(changed)
		}

		// Update StoragePoolEligibleNodesRevision.
		if rsc.Status.StoragePoolEligibleNodesRevision != rsp.Status.EligibleNodesRevision {
			rsc.Status.StoragePoolEligibleNodesRevision = rsp.Status.EligibleNodesRevision
			changed = true
		}
	}

	// 4. If configuration is in sync, re-assert Ready=True (may have been cleared
	//    by a transient StoragePool-not-ready condition) and we're done.
	if accepted {
		changed = applyReadyCondTrue(rsc,
			v1alpha1.ReplicatedStorageClassCondReadyReasonReady,
			"Storage class is ready",
		) || changed
		return ef.Ok().ReportChangedIf(changed)
	}

	// 5. Apply new configuration.
	config := makeConfiguration(rsc, rsc.Status.StoragePoolName)
	rsc.Status.Configuration = &config
	rsc.Status.ConfigurationGeneration = rsc.Generation

	// Set Ready condition.
	applyReadyCondTrue(rsc,
		v1alpha1.ReplicatedStorageClassCondReadyReasonReady,
		"Storage class is ready",
	)

	return ef.Ok().ReportChanged()
}

// ensureVolumeSummaryAndConditions computes and applies volume summary and conditions in-place.
//
// Sets ConfigurationRolledOut and VolumesSatisfyEligibleNodes conditions based on
// volume counters (StaleConfiguration, InConflictWithEligibleNodes, PendingObservation).
//
// ConfigurationRolledOut precedence follows the mutually exclusive volume categories:
// any pending volume → Unknown (we do not know yet); otherwise any stale volume → False;
// otherwise True, which by the category invariant means aligned == tracked volumes.
func ensureVolumeSummaryAndConditions(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	rvs []rvView,
) (outcome flow.EnsureOutcome) {
	ef := flow.BeginEnsure(ctx, "volume-summary-and-conditions")
	defer ef.OnEnd(&outcome)

	// Compute and apply volume summary.
	summary := computeActualVolumesSummary(rsc, rvs)
	changed := applyVolumesSummary(rsc, summary)

	configurationRolloutEnabled := isConfigurationRolloutEnabled(rsc)
	conflictResolutionEnabled := isEligibleNodesConflictResolutionEnabled(rsc)

	// Apply VolumesSatisfyEligibleNodes condition (calculated regardless of acknowledgment).
	if conflicts := *rsc.Status.Volumes.InConflictWithEligibleNodes; conflicts > 0 {
		if conflictResolutionEnabled {
			changed = applyVolumesSatisfyEligibleNodesCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesReasonConflictResolutionInProgress,
				computeEligibleNodesConflictReport(rvs),
			) || changed
		} else {
			changed = applyVolumesSatisfyEligibleNodesCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesReasonManualConflictResolution,
				fmt.Sprintf("%d volume(s) have unresolved replica placement; resolution strategy is Manual", conflicts),
			) || changed
		}
	} else {
		changed = applyVolumesSatisfyEligibleNodesCondTrue(rsc,
			v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesReasonAllVolumesSatisfy,
			"All volumes have replicas on eligible nodes",
		) || changed
	}

	// ConfigurationRolledOut requires all volumes to acknowledge.
	if *rsc.Status.Volumes.PendingObservation > 0 {
		msg := fmt.Sprintf("%d volume(s) pending observation", *rsc.Status.Volumes.PendingObservation)
		changed = applyConfigurationRolledOutCondUnknown(rsc,
			v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutReasonNewConfigurationNotYetObserved,
			msg,
		) || changed
		// Don't process configuration rolling updates until all volumes acknowledge.
		return ef.Ok().ReportChangedIf(changed)
	}

	// Apply ConfigurationRolledOut condition.
	if *rsc.Status.Volumes.StaleConfiguration > 0 {
		staleMsg := fmt.Sprintf("%d volume(s) not yet aligned with the storage class configuration",
			*rsc.Status.Volumes.StaleConfiguration)
		if configurationRolloutEnabled {
			changed = applyConfigurationRolledOutCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutReasonConfigurationRolloutInProgress,
				staleMsg,
			) || changed
		} else {
			changed = applyConfigurationRolledOutCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutReasonConfigurationRolloutDisabled,
				staleMsg+"; automatic rollout is disabled",
			) || changed
		}
	} else {
		changed = applyConfigurationRolledOutCondTrue(rsc,
			v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutReasonRolledOutToAllVolumes,
			"All volumes have configuration matching the storage class",
		) || changed
	}

	return ef.Ok().ReportChangedIf(changed)
}

// computeEligibleNodesConflictReport groups the same conflicts as InConflictWithEligibleNodes
// by the volume's reported reason, including Unknown and stale-generation conditions.
func computeEligibleNodesConflictReport(rvs []rvView) string {
	var resolving, blocked, other int
	for i := range rvs {
		cond := rvs[i].conditions.satisfyEligibleNodes
		if !cond.isPresentAndNotTrue() {
			continue
		}
		switch cond.reason {
		case v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonConflictResolutionInProgress,
			v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionInProgress:
			resolving++
		case v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonConflictResolutionBlocked,
			v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesReasonEvictionBlocked:
			blocked++
		default:
			other++
		}
	}

	return fmt.Sprintf("%d volume(s) have unresolved replica placement: "+
		"%d resolving, %d blocked (needs attention); %d in other conflicts",
		resolving+blocked+other, resolving, blocked, other)
}

// ──────────────────────────────────────────────────────────────────────────────
// View types
//

// rvView is a lightweight projection of ReplicatedVolume fields used by this controller.
type rvView struct {
	name              string
	configurationMode v1alpha1.ReplicatedVolumeConfigurationMode
	// replicatedStoragePoolName is the pool of the configuration the volume currently runs.
	replicatedStoragePoolName string
	// configurationGeneration is the RSC configuration generation the volume has applied.
	configurationGeneration int64
	// configurationObservedGeneration is the newest RSC configuration generation the volume has seen.
	// It runs ahead of configurationGeneration exactly while a newer configuration is held back.
	configurationObservedGeneration int64
	conditions                      rvViewConditions
}

// rvViewCondition projects the parts of a volume condition the aggregation needs.
type rvViewCondition struct {
	present bool
	status  metav1.ConditionStatus
	// reason is projected only for SatisfyEligibleNodes, whose conflicts are grouped by reason.
	reason string
	// current reports that the condition was written for the volume's current generation;
	// a condition left over from an older generation carries no verdict about the volume now.
	current bool
}

type rvViewConditions struct {
	satisfyEligibleNodes      rvViewCondition
	configurationReady        rvViewCondition
	membershipLayoutConverged rvViewCondition
}

// hasNoVerdict reports that the condition says nothing about the current state of the volume:
// it is absent, it is Unknown, or it was written for an older generation.
func (c rvViewCondition) hasNoVerdict() bool {
	return !c.present || !c.current || c.status == metav1.ConditionUnknown
}

// isFalse reports that the condition explicitly denies the property it describes.
func (c rvViewCondition) isFalse() bool {
	return c.present && c.status == metav1.ConditionFalse
}

// isPresentAndNotTrue reports that the volume has been evaluated and the property does not hold.
// Unlike hasNoVerdict/isFalse it ignores generation freshness, matching the conflict counter
// semantics: a known conflict stays reported until the volume proves otherwise.
func (c rvViewCondition) isPresentAndNotTrue() bool {
	return c.present && c.status != metav1.ConditionTrue
}

// newRVView creates an rvView from a ReplicatedVolume.
// The unsafeRV may come from cache without DeepCopy; rvView copies only the needed scalar fields.
func newRVView(unsafeRV *v1alpha1.ReplicatedVolume) rvView {
	view := rvView{
		name:                            unsafeRV.Name,
		configurationMode:               unsafeRV.Spec.ConfigurationMode,
		configurationGeneration:         unsafeRV.Status.ConfigurationGeneration,
		configurationObservedGeneration: unsafeRV.Status.ConfigurationObservedGeneration,
		conditions: rvViewConditions{
			satisfyEligibleNodes:      newRVViewCondition(unsafeRV, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType),
			configurationReady:        newRVViewCondition(unsafeRV, v1alpha1.ReplicatedVolumeCondConfigurationReadyType),
			membershipLayoutConverged: newRVViewCondition(unsafeRV, v1alpha1.ReplicatedVolumeCondMembershipLayoutConvergedType),
		},
	}

	if unsafeRV.Status.Configuration != nil {
		view.replicatedStoragePoolName = unsafeRV.Status.Configuration.ReplicatedStoragePoolName
	}

	return view
}

// newRVViewCondition projects a single condition of the volume.
func newRVViewCondition(unsafeRV *v1alpha1.ReplicatedVolume, condType string) rvViewCondition {
	cond := objutilv1.GetStatusCondition(unsafeRV, condType)
	if cond == nil {
		return rvViewCondition{}
	}
	view := rvViewCondition{
		present: true,
		status:  cond.Status,
		current: cond.ObservedGeneration == unsafeRV.Generation,
	}
	if condType == v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType {
		view.reason = cond.Reason
	}
	return view
}

// isConfigurationRolloutEnabled reports whether configuration changes are rolled out to volumes
// that already have a configuration. A strategy the controller has not defaulted yet counts as
// RollingUpdate — the default it is about to write.
func isConfigurationRolloutEnabled(rsc *v1alpha1.ReplicatedStorageClass) bool {
	return rsc.Spec.ConfigurationRolloutStrategy.GetType() == v1alpha1.ConfigurationRolloutRollingUpdate
}

// isEligibleNodesConflictResolutionEnabled reports whether automatic conflict resolution is
// enabled. RollingRepair evacuates diskful and tie-breaker members from non-eligible nodes past
// the not-ready grace period. A strategy the controller has not defaulted yet counts as
// RollingRepair — the default it is about to write.
//
// Both strategies are read by type only. For the configuration rollout that is a deliberate
// narrowing: rv_controller does enforce rollingUpdate.maxParallel, but a throttled volume is
// stale for this aggregate exactly like a volume that has not been reached yet, so the budget
// cannot change the reported state.
func isEligibleNodesConflictResolutionEnabled(rsc *v1alpha1.ReplicatedStorageClass) bool {
	return rsc.Spec.EligibleNodesConflictResolutionStrategy.GetType() == v1alpha1.EligibleNodesConflictResolutionRollingRepair
}

// makeConfiguration computes the intended configuration from RSC spec.
// Resolves the legacy replication field to FTT/GMDR when new fields are not set.
func makeConfiguration(rsc *v1alpha1.ReplicatedStorageClass, storagePoolName string) v1alpha1.ReplicatedVolumeConfiguration {
	return v1alpha1.ReplicatedVolumeConfiguration{
		ReplicatedStoragePoolName:       storagePoolName,
		Topology:                        rsc.Spec.Topology,
		FailuresToTolerate:              rsc.Spec.GetFTT(),
		GuaranteedMinimumDataRedundancy: rsc.Spec.GetGMDR(),
		VolumeAccess:                    rsc.Spec.VolumeAccess,
	}
}

// computePendingConfigurationDiffMessage returns a human-readable description of the differences between
// the current spec-derived configuration and the accepted configuration in status.
// When status.configuration is nil (first configuration), returns "Pending: initial configuration".
// When all fields match (no diff), returns an empty string.
func computePendingConfigurationDiffMessage(rsc *v1alpha1.ReplicatedStorageClass, targetStoragePoolName string) string {
	if rsc.Status.Configuration == nil {
		return "Pending: initial configuration"
	}

	cur := rsc.Status.Configuration
	var diffs []string

	if cur.FailuresToTolerate != rsc.Spec.GetFTT() {
		diffs = append(diffs, fmt.Sprintf("failuresToTolerate %d -> %d", cur.FailuresToTolerate, rsc.Spec.GetFTT()))
	}
	if cur.GuaranteedMinimumDataRedundancy != rsc.Spec.GetGMDR() {
		diffs = append(diffs, fmt.Sprintf("guaranteedMinimumDataRedundancy %d -> %d", cur.GuaranteedMinimumDataRedundancy, rsc.Spec.GetGMDR()))
	}
	if cur.Topology != rsc.Spec.Topology {
		diffs = append(diffs, fmt.Sprintf("topology %s -> %s", cur.Topology, rsc.Spec.Topology))
	}
	if cur.VolumeAccess != rsc.Spec.VolumeAccess {
		diffs = append(diffs, fmt.Sprintf("volumeAccess %s -> %s", cur.VolumeAccess, rsc.Spec.VolumeAccess))
	}
	if cur.ReplicatedStoragePoolName != targetStoragePoolName {
		diffs = append(diffs, fmt.Sprintf("storage: not yet accepted (current pool: %s, pending pool: %s)", cur.ReplicatedStoragePoolName, targetStoragePoolName))
	}

	if len(diffs) == 0 {
		return ""
	}

	return "Pending: " + strings.Join(diffs, ", ")
}

// computeConfigurationInEffectMessage tells the reader of a degraded storage class that its
// accepted configuration still applies, so new volumes keep getting it.
func computeConfigurationInEffectMessage(rsc *v1alpha1.ReplicatedStorageClass) string {
	return fmt.Sprintf("configuration generation %d stays in effect", rsc.Status.ConfigurationGeneration)
}

// applyConfigurationRolledOutCondUnknown sets the ConfigurationRolledOut condition to Unknown.
// Returns true if the condition was changed.
func applyConfigurationRolledOutCondUnknown(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutType,
		Status:  metav1.ConditionUnknown,
		Reason:  reason,
		Message: message,
	})
}

// applyReadyCondTrue sets the Ready condition to True.
// Returns true if the condition was changed.
func applyReadyCondTrue(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondReadyType,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}

// applyReadyCondFalse sets the Ready condition to False.
// Returns true if the condition was changed.
func applyReadyCondFalse(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondReadyType,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// applyStoragePoolReadyCondFalse sets the StoragePoolReady condition to False.
// Returns true if the condition was changed.
func applyStoragePoolReadyCondFalse(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondStoragePoolReadyType,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// applyStoragePoolReadyCondFromRSP copies the Ready condition from RSP to RSC's StoragePoolReady condition.
// Returns true if the condition was changed.
func applyStoragePoolReadyCondFromRSP(rsc *v1alpha1.ReplicatedStorageClass, rsp *v1alpha1.ReplicatedStoragePool) bool {
	readyCond := objutilv1.GetStatusCondition(rsp, v1alpha1.ReplicatedStoragePoolCondReadyType)
	if readyCond == nil {
		// RSP has no Ready condition yet - set StoragePoolReady to Unknown.
		return objutilv1.SetStatusCondition(rsc, metav1.Condition{
			Type:    v1alpha1.ReplicatedStorageClassCondStoragePoolReadyType,
			Status:  metav1.ConditionUnknown,
			Reason:  v1alpha1.ReplicatedStorageClassCondStoragePoolReadyReasonPending,
			Message: "ReplicatedStoragePool has no Ready condition yet",
		})
	}

	// Copy Ready condition from RSP to RSC's StoragePoolReady.
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondStoragePoolReadyType,
		Status:  readyCond.Status,
		Reason:  readyCond.Reason,
		Message: readyCond.Message,
	})
}

// applyConfigurationRolledOutCondTrue sets the ConfigurationRolledOut condition to True.
// Returns true if the condition was changed.
func applyConfigurationRolledOutCondTrue(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutType,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}

// applyConfigurationRolledOutCondFalse sets the ConfigurationRolledOut condition to False.
// Returns true if the condition was changed.
func applyConfigurationRolledOutCondFalse(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutType,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// applyVolumesSatisfyEligibleNodesCondTrue sets the VolumesSatisfyEligibleNodes condition to True.
// Returns true if the condition was changed.
func applyVolumesSatisfyEligibleNodesCondTrue(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesType,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}

// applyVolumesSatisfyEligibleNodesCondFalse sets the VolumesSatisfyEligibleNodes condition to False.
// Returns true if the condition was changed.
func applyVolumesSatisfyEligibleNodesCondFalse(rsc *v1alpha1.ReplicatedStorageClass, reason, message string) bool {
	return objutilv1.SetStatusCondition(rsc, metav1.Condition{
		Type:    v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesType,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// --- Phase helpers ---

// computePhaseAndMessage derives the RSC phase and human-readable message
// from conditions, deletion state, volume summary, and rollout strategy state.
func computePhaseAndMessage(rsc *v1alpha1.ReplicatedStorageClass) (v1alpha1.ReplicatedStorageClassPhase, string) {
	// 1. Deleting. The finalizer holds the class until its volumes are gone, so say what it waits for.
	if rsc.DeletionTimestamp != nil {
		if c := objutilv1.GetStatusCondition(rsc, v1alpha1.ReplicatedStorageClassCondReadyType); c != nil &&
			c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReplicatedStorageClassCondReadyReasonInUse {
			return v1alpha1.ReplicatedStorageClassPhaseTerminating, c.Message
		}
		if total := rsc.Status.Volumes.Total; total != nil && *total > 0 {
			return v1alpha1.ReplicatedStorageClassPhaseTerminating,
				fmt.Sprintf("Storage class is terminating; waiting for %d volume(s) to be deleted", *total)
		}
		return v1alpha1.ReplicatedStorageClassPhaseTerminating, "Storage class is terminating"
	}

	// 2-3. Ready=False reasons that do not depend on the storage pool readiness. An invalid spec
	// may have no storage pool at all (spec.storage is missing), a StorageClass of another
	// provisioner keeps the name taken whatever the pool reports, and a degraded class keeps working
	// on its accepted configuration whatever the pool reports, so none is "waiting for the pool".
	readyCond := objutilv1.GetStatusCondition(rsc, v1alpha1.ReplicatedStorageClassCondReadyType)
	if readyCond != nil && readyCond.Status == metav1.ConditionFalse {
		switch readyCond.Reason {
		case v1alpha1.ReplicatedStorageClassCondReadyReasonInvalidConfiguration,
			v1alpha1.ReplicatedStorageClassCondReadyReasonStorageClassConflict:
			return v1alpha1.ReplicatedStorageClassPhaseInvalidConfiguration, readyCond.Message
		case v1alpha1.ReplicatedStorageClassCondReadyReasonDegraded,
			v1alpha1.ReplicatedStorageClassCondReadyReasonInUse:
			return v1alpha1.ReplicatedStorageClassPhaseDegraded, readyCond.Message
		}
	}

	// 4. WaitingForStoragePool.
	spCond := objutilv1.GetStatusCondition(rsc, v1alpha1.ReplicatedStorageClassCondStoragePoolReadyType)
	if spCond == nil || spCond.Status != metav1.ConditionTrue {
		msg := "Waiting for storage pool"
		if spCond != nil {
			msg = spCond.Message
		}
		return v1alpha1.ReplicatedStorageClassPhaseWaitingForStoragePool, msg
	}

	// 5-6. Other Ready=False (or not yet set) → InsufficientNodes or InvalidConfiguration.
	if readyCond == nil || readyCond.Status != metav1.ConditionTrue {
		msg := ""
		if readyCond != nil {
			msg = readyCond.Message
		}
		if readyCond != nil && readyCond.Reason == v1alpha1.ReplicatedStorageClassCondReadyReasonInsufficientEligibleNodes {
			return v1alpha1.ReplicatedStorageClassPhaseInsufficientNodes, msg
		}
		return v1alpha1.ReplicatedStorageClassPhaseInvalidConfiguration, msg
	}

	// 7-9. Ready=True → check divergence.
	configRolledOut := objutilv1.IsStatusConditionPresentAndTrue(rsc, v1alpha1.ReplicatedStorageClassCondConfigurationRolledOutType)
	volsSatisfy := objutilv1.IsStatusConditionPresentAndTrue(rsc, v1alpha1.ReplicatedStorageClassCondVolumesSatisfyEligibleNodesType)

	if configRolledOut && volsSatisfy {
		// 9. Ready.
		if rsc.Status.Volumes.Total != nil && *rsc.Status.Volumes.Total > 0 {
			return v1alpha1.ReplicatedStorageClassPhaseReady,
				fmt.Sprintf("Storage class is ready; %d volumes, all aligned", *rsc.Status.Volumes.Total)
		}
		return v1alpha1.ReplicatedStorageClassPhaseReady, "Storage class is ready"
	}

	// Divergence exists. Determine if any auto-fix is active.
	hasActiveAutoFix := false

	hasStaleConfig := rsc.Status.Volumes.StaleConfiguration != nil && *rsc.Status.Volumes.StaleConfiguration > 0
	hasPendingObservation := rsc.Status.Volumes.PendingObservation != nil && *rsc.Status.Volumes.PendingObservation > 0
	hasNodeConflicts := rsc.Status.Volumes.InConflictWithEligibleNodes != nil && *rsc.Status.Volumes.InConflictWithEligibleNodes > 0

	configRolloutEnabled := isConfigurationRolloutEnabled(rsc)
	nodesRepairEnabled := isEligibleNodesConflictResolutionEnabled(rsc)

	if (hasStaleConfig || hasPendingObservation) && configRolloutEnabled {
		hasActiveAutoFix = true
	}
	if hasNodeConflicts && nodesRepairEnabled {
		hasActiveAutoFix = true
	}
	// PendingObservation is always "active" — the system is waiting for volumes to ack.
	if hasPendingObservation {
		hasActiveAutoFix = true
	}

	message := composeRolloutMessage(rsc, hasStaleConfig, hasPendingObservation, hasNodeConflicts, configRolloutEnabled, nodesRepairEnabled)

	if hasActiveAutoFix {
		return v1alpha1.ReplicatedStorageClassPhaseRollingOut, message
	}
	return v1alpha1.ReplicatedStorageClassPhasePartiallyAligned, message
}

// composeRolloutMessage builds a human-readable message from independent divergence parts.
// Each part is included only when the corresponding divergence exists.
func composeRolloutMessage(
	rsc *v1alpha1.ReplicatedStorageClass,
	hasStaleConfig, hasPendingObservation, hasNodeConflicts bool,
	configRolloutEnabled, nodesRepairEnabled bool,
) string {
	var buf strings.Builder

	if hasPendingObservation {
		fmt.Fprintf(&buf, "Waiting for %d volume(s) to observe new configuration",
			*rsc.Status.Volumes.PendingObservation)
	}

	if hasStaleConfig {
		if buf.Len() > 0 {
			buf.WriteString(". ")
		}
		if configRolloutEnabled {
			aligned := int32(0)
			if rsc.Status.Volumes.Aligned != nil {
				aligned = *rsc.Status.Volumes.Aligned
			}
			fmt.Fprintf(&buf, "Configuration rollout in progress: %d/%d volumes aligned, %d stale",
				aligned, *rsc.Status.Volumes.Total, *rsc.Status.Volumes.StaleConfiguration)
		} else {
			fmt.Fprintf(&buf, "%d volume(s) have stale configuration (rollout strategy: NewVolumesOnly)",
				*rsc.Status.Volumes.StaleConfiguration)
		}
	}

	if hasNodeConflicts {
		if buf.Len() > 0 {
			buf.WriteString(". ")
		}
		if nodesRepairEnabled {
			fmt.Fprintf(&buf, "%d volume(s) on non-eligible nodes (resolution strategy: RollingRepair)",
				*rsc.Status.Volumes.InConflictWithEligibleNodes)
		} else {
			fmt.Fprintf(&buf, "%d volume(s) on non-eligible nodes (resolution strategy: Manual)",
				*rsc.Status.Volumes.InConflictWithEligibleNodes)
		}
	}

	if buf.Len() == 0 {
		return "Volumes are not fully aligned"
	}

	return buf.String()
}

// applyPhase sets status.phase and status.message.
// Returns true if any field was changed.
func applyPhase(rsc *v1alpha1.ReplicatedStorageClass, phase v1alpha1.ReplicatedStorageClassPhase, message string) bool {
	changed := false
	if rsc.Status.Phase != phase {
		rsc.Status.Phase = phase
		changed = true
	}
	if rsc.Status.Message != message {
		rsc.Status.Message = message
		changed = true
	}
	return changed
}

// validateEligibleNodes validates that eligible nodes from RSP meet the requirements
// for the given FTT/GMDR layout and topology.
//
// Layout formulas:
//
//	D  = FTT + GMDR + 1   (diskful replicas)
//	TB = 1 if D is even AND FTT == D/2, else 0
//	Total = D + TB
//
// Requirements:
//   - At least D nodes with disks (for diskful replicas)
//   - At least D + TB total nodes (tiebreaker needs a node but no disk)
//
// Additional topology requirements:
//   - TransZonal: zones with disks >= D, total zones >= D + TB
//   - Zonal: each zone must independently meet the node requirements
func validateEligibleNodes(
	eligibleNodes []v1alpha1.ReplicatedStoragePoolEligibleNode,
	topology v1alpha1.ReplicatedStorageClassTopology,
	ftt, gmdr byte,
) error {
	if len(eligibleNodes) == 0 {
		return fmt.Errorf("No nodes available in the storage pool")
	}

	// Compute layout parameters from FTT/GMDR through the single source of truth
	// (v1alpha1.ReplicatedVolumeConfiguration.IntendedLayout), so the D/TB formula
	//   D  = FTT + GMDR + 1   (diskful replicas)
	//   TB = 1 if D is even AND FTT == D/2, else 0
	// is not duplicated here.
	cfg := v1alpha1.ReplicatedVolumeConfiguration{
		FailuresToTolerate:              ftt,
		GuaranteedMinimumDataRedundancy: gmdr,
	}
	d, tb := cfg.IntendedLayout()
	totalReplicas := d + tb

	// Count nodes and nodes with disks.
	totalNodes := len(eligibleNodes)
	nodesWithDisks := 0
	for _, n := range eligibleNodes {
		if len(n.LVMVolumeGroups) > 0 {
			nodesWithDisks++
		}
	}

	nodesWithZone := 0
	for _, n := range eligibleNodes {
		if n.ZoneName != "" {
			nodesWithZone++
		}
	}

	switch topology {
	case v1alpha1.TopologyIgnored:
		if nodesWithZone > 0 {
			return fmt.Errorf("Ignored topology is not allowed while the eligible nodes have zones (%d of %d nodes); use Zonal or TransZonal, or remove the topology.kubernetes.io/zone labels",
				nodesWithZone, totalNodes)
		}
	case v1alpha1.TopologyZonal, v1alpha1.TopologyTransZonal:
		if nodesWithZone == 0 {
			return fmt.Errorf("%s topology is not allowed while the eligible nodes have no zones; use Ignored, or label the nodes with topology.kubernetes.io/zone", topology)
		}
	}

	// Group nodes by zone.
	nodesByZone := make(map[string][]v1alpha1.ReplicatedStoragePoolEligibleNode)
	for _, n := range eligibleNodes {
		nodesByZone[n.ZoneName] = append(nodesByZone[n.ZoneName], n)
	}

	// Count zones with disks.
	zonesWithDisks := 0
	for _, nodes := range nodesByZone {
		for _, n := range nodes {
			if len(n.LVMVolumeGroups) > 0 {
				zonesWithDisks++
				break
			}
		}
	}

	switch topology {
	case v1alpha1.TopologyTransZonal:
		minZones, minZonesWithDisks, ok := computeTransZonalMinZones(ftt, gmdr)
		if !ok {
			// Unreachable through admission (the spec caps FTT/GMDR at 1): RSCs created
			// before the cap on dev stands land here; report them honestly instead of
			// letting the reconciler panic-loop. Recovery is deleting the object.
			return fmt.Errorf("FTT=%d, GMDR=%d is not a supported combination for TransZonal topology", ftt, gmdr)
		}

		if len(nodesByZone) < minZones {
			return fmt.Errorf("FTT=%d, GMDR=%d with TransZonal topology requires at least %d zones, have %d",
				ftt, gmdr, minZones, len(nodesByZone))
		}
		if zonesWithDisks < minZonesWithDisks {
			return fmt.Errorf("FTT=%d, GMDR=%d with TransZonal topology requires at least %d zones with disks, have %d",
				ftt, gmdr, minZonesWithDisks, zonesWithDisks)
		}

	case v1alpha1.TopologyZonal:
		// Per zone: each zone must independently have enough nodes.
		for zone, nodes := range nodesByZone {
			zoneNodesWithDisks := 0
			for _, n := range nodes {
				if len(n.LVMVolumeGroups) > 0 {
					zoneNodesWithDisks++
				}
			}
			if len(nodes) < totalReplicas {
				return fmt.Errorf("FTT=%d, GMDR=%d with Zonal topology requires at least %d nodes in each zone, zone %q has %d",
					ftt, gmdr, totalReplicas, zone, len(nodes))
			}
			if zoneNodesWithDisks < d {
				return fmt.Errorf("FTT=%d, GMDR=%d with Zonal topology requires at least %d nodes with disks in each zone, zone %q has %d",
					ftt, gmdr, d, zone, zoneNodesWithDisks)
			}
		}

	default:
		// Ignored topology or unspecified: global check.
		if totalNodes < totalReplicas {
			return fmt.Errorf("FTT=%d, GMDR=%d requires at least %d nodes, have %d",
				ftt, gmdr, totalReplicas, totalNodes)
		}
		if nodesWithDisks < d {
			return fmt.Errorf("FTT=%d, GMDR=%d requires at least %d nodes with disks, have %d",
				ftt, gmdr, d, nodesWithDisks)
		}
	}

	return nil
}

// computeTransZonalMinZones returns the minimum total zones and minimum zones with disks
// for a TransZonal layout with the given FTT/GMDR combination, and whether the
// combination is supported at all. Only called for TransZonal topology (FTT=0,GMDR=0 is
// not TransZonal — CEL prevents it).
//
// Admission caps FTT/GMDR at 1 (see api/v1alpha1/rsc_types.go), so the higher datamesh
// layouts are unreachable through admission; ok=false covers them together with any
// other unknown combination, which only pre-cap RSCs from dev stands can carry.
//
// Composite mode (multiple replicas per zone) allows fewer zones than pure zone
// mode (1 replica per zone). The minimum values come from the zone distribution
// constraints: max D per zone ≤ D − qmr, TB zone must have ≤ 1D.
//
//	FTT=0, GMDR=1: 2D        → 2 zones, 2 with disks
//	FTT=1, GMDR=0: 2D+1TB    → 3 zones, 2 with disks
//	FTT=1, GMDR=1: 3D        → 3 zones, 3 with disks
func computeTransZonalMinZones(ftt, gmdr byte) (minZones, minZonesWithDisks int, ok bool) {
	switch {
	case ftt == 0 && gmdr == 1:
		return 2, 2, true
	case ftt == 1 && gmdr == 0:
		return 3, 2, true
	case ftt == 1 && gmdr == 1:
		return 3, 3, true
	default:
		return 0, 0, false
	}
}

// isConfigurationInSync checks if the RSC status configuration matches current generation.
func isConfigurationInSync(rsc *v1alpha1.ReplicatedStorageClass) bool {
	// Configuration must exist and generation must match.
	return rsc.Status.Configuration != nil && rsc.Status.ConfigurationGeneration == rsc.Generation
}

// rvConfigurationCategory is the rollout category of a tracked volume.
// The categories are mutually exclusive and exhaustive: every tracked volume falls into
// exactly one of them, so pendingObservation + staleConfiguration + aligned == trackedTotal.
type rvConfigurationCategory int

const (
	// rvConfigurationCategoryPending: the volume has produced no verdict about the current
	// storage class configuration yet.
	rvConfigurationCategoryPending rvConfigurationCategory = iota
	// rvConfigurationCategoryStale: the volume has produced a verdict and it is "not aligned".
	rvConfigurationCategoryStale
	// rvConfigurationCategoryAligned: the volume runs the current configuration and reports
	// every tracked condition as True.
	rvConfigurationCategoryAligned
)

// computeActualRVConfigurationCategory classifies one tracked volume into exactly one category.
//
// The chain is a short-circuit ladder — pending → stale → aligned, first match wins. The order
// is normative: there are two tracked conditions, so a volume with one Unknown and one False
// would otherwise match two categories; pending wins because "we do not know yet" is weaker
// than any verdict. The ladder is exhaustive by construction — a volume that is neither pending
// nor stale has observed the current generation, applied it, and reports both tracked
// conditions present, current and True.
//
// Tracked conditions form the configuration axis only: ConfigurationReady and MembershipLayoutConverged.
// SatisfyEligibleNodes is deliberately NOT part of it — placement conflicts are a separate
// concern with a separate counter, strategy and condition, and a volume can perfectly run the
// current configuration while sitting on a node that is no longer eligible.
//
// Extension point: a new category (for example a maintenance "suspended" one) is added as
// another rung at its precedence position; the counters and the invariant follow automatically.
func computeActualRVConfigurationCategory(rsc *v1alpha1.ReplicatedStorageClass, rv *rvView) rvConfigurationCategory {
	if isRVConfigurationPending(rsc, rv) {
		return rvConfigurationCategoryPending
	}
	if isRVConfigurationStale(rsc, rv) {
		return rvConfigurationCategoryStale
	}
	return rvConfigurationCategoryAligned
}

// isRVConfigurationPending reports that the volume owes a verdict about the current storage
// class configuration: it has not observed that configuration, or one of the tracked conditions
// carries no verdict (absent, Unknown, or written for an older volume generation).
//
// An unset observed generation is NOT treated as acknowledgment: a volume that never recorded
// what it saw has not seen anything, and absence of data must never be read as completion.
func isRVConfigurationPending(rsc *v1alpha1.ReplicatedStorageClass, rv *rvView) bool {
	if rv.configurationObservedGeneration != rsc.Status.ConfigurationGeneration {
		return true
	}
	return rv.conditions.configurationReady.hasNoVerdict() || rv.conditions.membershipLayoutConverged.hasNoVerdict()
}

// isRVConfigurationStale reports that the volume gave its verdict and the verdict is
// "not aligned": it still runs an older configuration (for example one held back by the
// NewVolumesOnly rollout strategy), or a tracked condition is False.
//
// Precondition: the volume is not pending.
func isRVConfigurationStale(rsc *v1alpha1.ReplicatedStorageClass, rv *rvView) bool {
	return rv.configurationGeneration != rsc.Status.ConfigurationGeneration ||
		rv.conditions.configurationReady.isFalse() ||
		rv.conditions.membershipLayoutConverged.isFalse()
}

// isRVTrackedByRSCRollout reports whether the volume takes part in this storage class rollout.
// Manual-mode volumes carry their configuration in their own spec, so the class neither rolls
// anything out to them nor waits for them.
func isRVTrackedByRSCRollout(rv *rvView) bool {
	return rv.configurationMode != v1alpha1.ReplicatedVolumeConfigurationModeManual
}

// computeActualVolumesSummary computes volume statistics from RV state.
//
// Tracked (Auto-mode) volumes are classified into exactly one rollout category each, so all
// three counters are always reported and always sum up to the number of tracked volumes.
// InConflictWithEligibleNodes is a separate axis and is counted for every volume.
func computeActualVolumesSummary(rsc *v1alpha1.ReplicatedStorageClass, rvs []rvView) v1alpha1.ReplicatedStorageClassVolumesSummary {
	total := int32(len(rvs))
	var pendingObservation, aligned, staleConfiguration, inConflictWithEligibleNodes int32
	usedStoragePoolNames := make(map[string]struct{})

	for i := range rvs {
		rv := &rvs[i]

		// Collect used storage pool names.
		if rv.replicatedStoragePoolName != "" {
			usedStoragePoolNames[rv.replicatedStoragePoolName] = struct{}{}
		}

		// Placement conflicts are counted for every volume, tracked or not: a missing
		// condition means the volume has not been evaluated yet and is not a conflict.
		if rv.conditions.satisfyEligibleNodes.isPresentAndNotTrue() {
			inConflictWithEligibleNodes++
		}

		if !isRVTrackedByRSCRollout(rv) {
			continue
		}

		switch computeActualRVConfigurationCategory(rsc, rv) {
		case rvConfigurationCategoryPending:
			pendingObservation++
		case rvConfigurationCategoryStale:
			staleConfiguration++
		case rvConfigurationCategoryAligned:
			aligned++
		}
	}

	// Build sorted list of used storage pool names.
	usedPoolNames := make([]string, 0, len(usedStoragePoolNames))
	for name := range usedStoragePoolNames {
		usedPoolNames = append(usedPoolNames, name)
	}
	slices.Sort(usedPoolNames)

	return v1alpha1.ReplicatedStorageClassVolumesSummary{
		Total:                       &total,
		PendingObservation:          &pendingObservation,
		Aligned:                     &aligned,
		StaleConfiguration:          &staleConfiguration,
		InConflictWithEligibleNodes: &inConflictWithEligibleNodes,
		UsedStoragePoolNames:        usedPoolNames,
	}
}

// applyVolumesSummary applies volume summary to rsc.Status.Volumes.
// Returns true if any counter changed.
func applyVolumesSummary(rsc *v1alpha1.ReplicatedStorageClass, summary v1alpha1.ReplicatedStorageClassVolumesSummary) bool {
	changed := false
	if !ptr.Equal(rsc.Status.Volumes.Total, summary.Total) {
		rsc.Status.Volumes.Total = summary.Total
		changed = true
	}
	if !ptr.Equal(rsc.Status.Volumes.PendingObservation, summary.PendingObservation) {
		rsc.Status.Volumes.PendingObservation = summary.PendingObservation
		changed = true
	}
	if !ptr.Equal(rsc.Status.Volumes.Aligned, summary.Aligned) {
		rsc.Status.Volumes.Aligned = summary.Aligned
		changed = true
	}
	if !ptr.Equal(rsc.Status.Volumes.StaleConfiguration, summary.StaleConfiguration) {
		rsc.Status.Volumes.StaleConfiguration = summary.StaleConfiguration
		changed = true
	}
	if !ptr.Equal(rsc.Status.Volumes.InConflictWithEligibleNodes, summary.InConflictWithEligibleNodes) {
		rsc.Status.Volumes.InConflictWithEligibleNodes = summary.InConflictWithEligibleNodes
		changed = true
	}
	if !slices.Equal(rsc.Status.Volumes.UsedStoragePoolNames, summary.UsedStoragePoolNames) {
		rsc.Status.Volumes.UsedStoragePoolNames = summary.UsedStoragePoolNames
		changed = true
	}
	return changed
}

// --- Compute/Apply helpers: storagePool ---

// computeTargetStoragePool computes the target storagePool name.
// If status already has a value for the current generation, returns it without recomputing.
func computeTargetStoragePool(rsc *v1alpha1.ReplicatedStorageClass) string {
	// Return cached value if already computed for this generation.
	if rsc.Status.StoragePoolBasedOnGeneration == rsc.Generation && rsc.Status.StoragePoolName != "" {
		return rsc.Status.StoragePoolName
	}

	checksum := computeStoragePoolChecksum(rsc)
	return "auto-rsp-" + checksum
}

// computeStoragePoolChecksum computes FNV-128a checksum of RSC spec fields that go into RSP.
// Fields: storage.type, storage.lvmVolumeGroups, zones, nodeLabelSelector, systemNetworkNames,
// eligibleNodesPolicy.notReadyGracePeriod.
//
// The checksum covers every input of the eligible nodes computation, so classes that would get
// different eligible nodes never share a pool.
//
// Precondition: spec.eligibleNodesPolicy is not nil (reconcileDefaults has run).
func computeStoragePoolChecksum(rsc *v1alpha1.ReplicatedStorageClass) string {
	h := fnv.New128a()

	// storage.type
	h.Write([]byte(rsc.Spec.Storage.Type))
	h.Write([]byte{0}) // separator

	// storage.lvmVolumeGroups (sorted for determinism)
	lvgs := make([]string, 0, len(rsc.Spec.Storage.LVMVolumeGroups))
	for _, lvg := range rsc.Spec.Storage.LVMVolumeGroups {
		// Include both name and thinPoolName
		lvgs = append(lvgs, lvg.Name+":"+lvg.ThinPoolName)
	}
	slices.Sort(lvgs)
	for _, lvg := range lvgs {
		h.Write([]byte(lvg))
		h.Write([]byte{0})
	}

	// zones (sorted for determinism)
	zones := slices.Clone(rsc.Spec.Zones)
	slices.Sort(zones)
	for _, z := range zones {
		h.Write([]byte(z))
		h.Write([]byte{0})
	}

	// nodeLabelSelector (JSON of a canonical copy). Requirements are ANDed and the values of a
	// requirement form a set, so their order carries no meaning and must not change the pool
	// name. Sorting both keeps the serialization of an already sorted selector unchanged, so
	// existing pool names stay valid. matchLabels is a map and is serialized sorted anyway.
	if sel := rsc.Spec.NodeLabelSelector; sel != nil {
		canonical := metav1.LabelSelector{MatchLabels: sel.MatchLabels}
		if len(sel.MatchExpressions) > 0 {
			canonical.MatchExpressions = make([]metav1.LabelSelectorRequirement, len(sel.MatchExpressions))
			for i, req := range sel.MatchExpressions {
				req.Values = slices.Clone(req.Values)
				slices.Sort(req.Values)
				canonical.MatchExpressions[i] = req
			}
			// Keys may repeat, so the order falls back to the operator and the values.
			slices.SortFunc(canonical.MatchExpressions, func(a, b metav1.LabelSelectorRequirement) int {
				return cmp.Or(
					cmp.Compare(a.Key, b.Key),
					cmp.Compare(a.Operator, b.Operator),
					slices.Compare(a.Values, b.Values),
				)
			})
		}
		selectorBytes, _ := json.Marshal(&canonical)
		h.Write(selectorBytes)
	}
	h.Write([]byte{0})

	// systemNetworkNames (sorted for determinism)
	networkNames := slices.Clone(rsc.Spec.SystemNetworkNames)
	slices.Sort(networkNames)
	for _, n := range networkNames {
		h.Write([]byte(n))
		h.Write([]byte{0})
	}

	// eligibleNodesPolicy.notReadyGracePeriod in canonical form: the same duration written
	// differently (600s, 10m) must not change the pool name.
	h.Write([]byte(rsc.Spec.EligibleNodesPolicy.NotReadyGracePeriod.Duration.String()))
	h.Write([]byte{0})

	return hex.EncodeToString(h.Sum(nil))
}

// applyStoragePool applies target storagePool fields to status. Returns true if changed.
func applyStoragePool(rsc *v1alpha1.ReplicatedStorageClass, targetName string) bool {
	changed := false
	if rsc.Status.StoragePoolBasedOnGeneration != rsc.Generation {
		rsc.Status.StoragePoolBasedOnGeneration = rsc.Generation
		changed = true
	}
	if rsc.Status.StoragePoolName != targetName {
		rsc.Status.StoragePoolName = targetName
		changed = true
	}
	return changed
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: ReplicatedStoragePool (RSP)
//

// reconcileRSP ensures the auto-generated RSP exists and is properly configured.
// Creates RSP if not found, updates finalizer and usedBy if needed.
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileRSP(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	targetStoragePoolName string,
) (rsp *v1alpha1.ReplicatedStoragePool, outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "rsp", "rsp", targetStoragePoolName)
	defer rf.OnEnd(&outcome)

	// Get existing RSP.
	var err error
	rsp, err = r.getRSP(rf.Ctx(), targetStoragePoolName)
	if err != nil {
		return nil, rf.Fail(err)
	}

	// If RSP doesn't exist, create it.
	if rsp == nil {
		rsp = newRSP(targetStoragePoolName, rsc)
		if err := r.createRSP(rf.Ctx(), rsp); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Another RSC created this RSP concurrently. Requeue to pick it up from cache.
				rf.Log().Info("RSP already exists, requeueing", "rsp", targetStoragePoolName)
				return nil, rf.DoneAndRequeue()
			}
			return nil, rf.Fail(err)
		}
		// Continue to ensure usedBy is set below.
	}

	// Ensure finalizer is set.
	if !objutilv1.HasFinalizer(rsp, v1alpha1.RSCControllerFinalizer) {
		base := rsp.DeepCopy()
		applyRSPFinalizer(rsp, true)
		if err := r.patchRSP(rf.Ctx(), rsp, base); err != nil {
			return nil, rf.Fail(err)
		}
	}

	// Ensure usedBy is set.
	if !slices.Contains(rsp.Status.UsedBy.ReplicatedStorageClassNames, rsc.Name) {
		base := rsp.DeepCopy()
		applyRSPUsedBy(rsp, rsc.Name)
		if err := r.patchRSPStatus(rf.Ctx(), rsp, base); err != nil {
			return nil, rf.Fail(err)
		}
	}

	return rsp, rf.Continue()
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: unused-rsps
//

// reconcileUnusedRSPs releases storage pools that are no longer used by this RSC.
//
// Reconcile pattern: Pure orchestration
func (r *Reconciler) reconcileUnusedRSPs(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	usedStoragePoolNames []string,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "unused-rsps")
	defer rf.OnEnd(&outcome)

	// Filter out RSPs that are still in use.
	unusedStoragePoolNames := slices.DeleteFunc(slices.Clone(usedStoragePoolNames), func(name string) bool {
		if name == rsc.Status.StoragePoolName {
			return true
		}
		_, found := slices.BinarySearch(rsc.Status.Volumes.UsedStoragePoolNames, name)
		return found
	})

	// Release each unused RSP.
	outcomes := make([]flow.ReconcileOutcome, 0, len(unusedStoragePoolNames))
	for _, rspName := range unusedStoragePoolNames {
		outcomes = append(outcomes, r.reconcileRSPRelease(rf.Ctx(), rsc.Name, rspName))
	}

	return flow.MergeReconciles(outcomes...)
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: rsp-release
//

// reconcileRSPRelease releases the RSP from this RSC.
// Removes RSC from usedBy, and if no more users - deletes the RSP.
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileRSPRelease(
	ctx context.Context,
	rscName string,
	rspName string,
) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "rsp-release", "rsp", rspName)
	defer rf.OnEnd(&outcome)

	// Get RSP. If not found - nothing to release.
	rsp, err := r.getRSP(rf.Ctx(), rspName)
	if err != nil {
		return rf.Fail(err)
	}
	if rsp == nil {
		return rf.Continue()
	}

	// Check if this RSC is in usedBy (sorted list).
	if _, found := slices.BinarySearch(rsp.Status.UsedBy.ReplicatedStorageClassNames, rscName); !found {
		return rf.Continue()
	}

	// Remove RSC from usedBy with optimistic lock.
	base := rsp.DeepCopy()
	applyRSPRemoveUsedBy(rsp, rscName)
	if err := r.patchRSPStatus(rf.Ctx(), rsp, base); err != nil {
		return rf.Fail(err)
	}

	// If no more users - delete RSP.
	if len(rsp.Status.UsedBy.ReplicatedStorageClassNames) == 0 {
		// Remove finalizer first (if present).
		if objutilv1.HasFinalizer(rsp, v1alpha1.RSCControllerFinalizer) {
			base := rsp.DeepCopy()
			applyRSPFinalizer(rsp, false)
			if err := r.patchRSP(rf.Ctx(), rsp, base); err != nil {
				return rf.Fail(err)
			}
		}

		// Delete RSP.
		if err := r.deleteRSP(rf.Ctx(), rsp); err != nil {
			return rf.Fail(err)
		}
	}

	return rf.Continue()
}

// --- Helpers: Reconcile (non-I/O) ---

// --- Helpers: ReplicatedStoragePool (RSP) ---

// newRSP constructs a new RSP from RSC spec.
func newRSP(name string, rsc *v1alpha1.ReplicatedStorageClass) *v1alpha1.ReplicatedStoragePool {
	rsp := &v1alpha1.ReplicatedStoragePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Finalizers: []string{v1alpha1.RSCControllerFinalizer},
		},
		Spec: v1alpha1.ReplicatedStoragePoolSpec{
			Type:               rsc.Spec.Storage.Type,
			LVMVolumeGroups:    slices.Clone(rsc.Spec.Storage.LVMVolumeGroups),
			Zones:              slices.Clone(rsc.Spec.Zones),
			SystemNetworkNames: slices.Clone(rsc.Spec.SystemNetworkNames),
			EligibleNodesPolicy: v1alpha1.ReplicatedStoragePoolEligibleNodesPolicy{
				NotReadyGracePeriod: rsc.Spec.EligibleNodesPolicy.NotReadyGracePeriod,
			},
		},
	}

	// Copy NodeLabelSelector if present.
	if rsc.Spec.NodeLabelSelector != nil {
		rsp.Spec.NodeLabelSelector = rsc.Spec.NodeLabelSelector.DeepCopy()
	}

	return rsp
}

// applyRSPFinalizer adds or removes the RSC controller finalizer on RSP.
// Returns true if the finalizer list was changed.
//
//nolint:unparam // Return value might be unused because callers pre-check with HasFinalizer.
func applyRSPFinalizer(rsp *v1alpha1.ReplicatedStoragePool, present bool) bool {
	if present {
		return objutilv1.AddFinalizer(rsp, v1alpha1.RSCControllerFinalizer)
	}
	return objutilv1.RemoveFinalizer(rsp, v1alpha1.RSCControllerFinalizer)
}

// applyRSPUsedBy adds the RSC name to RSP status.usedBy if not already present.
func applyRSPUsedBy(rsp *v1alpha1.ReplicatedStoragePool, rscName string) bool {
	if slices.Contains(rsp.Status.UsedBy.ReplicatedStorageClassNames, rscName) {
		return false
	}
	rsp.Status.UsedBy.ReplicatedStorageClassNames = append(
		rsp.Status.UsedBy.ReplicatedStorageClassNames,
		rscName,
	)
	// Sort for deterministic ordering.
	sort.Strings(rsp.Status.UsedBy.ReplicatedStorageClassNames)
	return true
}

// applyRSPRemoveUsedBy removes the RSC name from RSP status.usedBy.
func applyRSPRemoveUsedBy(rsp *v1alpha1.ReplicatedStoragePool, rscName string) bool {
	idx := slices.Index(rsp.Status.UsedBy.ReplicatedStorageClassNames, rscName)
	if idx < 0 {
		return false
	}
	rsp.Status.UsedBy.ReplicatedStorageClassNames = slices.Delete(
		rsp.Status.UsedBy.ReplicatedStorageClassNames,
		idx, idx+1,
	)
	return true
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: storageclass
//

// reconcileStorageClass creates or updates the Kubernetes StorageClass
// that corresponds to this RSC. SC name = RSC name. When specs differ,
// the SC is deleted and recreated (SC spec fields are immutable).
// A StorageClass of another provisioner is never touched: the RSC is marked
// Ready=False (StorageClassConflict) and checked again later, as nothing
// watches StorageClasses.
//
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileStorageClass(ctx context.Context, rsc *v1alpha1.ReplicatedStorageClass) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "storageclass")
	defer rf.OnEnd(&outcome)

	oldSC, err := r.getStorageClass(rf.Ctx(), rsc.Name)
	if err != nil {
		return rf.Fail(err)
	}

	if oldSC != nil && oldSC.Provisioner != v1alpha1.CSIProvisioner {
		base := rsc.DeepCopy()
		changed := applyReadyCondFalse(rsc,
			v1alpha1.ReplicatedStorageClassCondReadyReasonStorageClassConflict,
			fmt.Sprintf("StorageClass %q already exists with provisioner %q; delete it or recreate the ReplicatedStorageClass under another name",
				oldSC.Name, oldSC.Provisioner))
		phase, message := computePhaseAndMessage(rsc)
		changed = applyPhase(rsc, phase, message) || changed
		if changed {
			if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
				return rf.Fail(err)
			}
		}
		return rf.DoneAndRequeueAfter(storageClassConflictRequeueInterval)
	}

	// A terminating RSC never creates or recreates its StorageClass; reconcileDeletion removes it.
	if rsc.DeletionTimestamp != nil {
		return rf.Continue()
	}

	targetSC, err := computeTargetStorageClass(rsc, oldSC, r.ignoredLabelPrefixes)
	if err != nil {
		return rf.Fail(err)
	}

	if oldSC == nil {
		if err := r.createStorageClass(rf.Ctx(), targetSC); err != nil {
			return rf.Fail(err)
		}
		return rf.Continue()
	}

	if !isStorageClassSpecInSync(targetSC, oldSC) {
		usage, err := inuse.StorageClassUsage(rf.Ctx(), r.apiReader, oldSC.Name)
		if err != nil {
			return rf.Fail(err)
		}
		if usage.InUse() {
			base := rsc.DeepCopy()
			changed := applyReadyCondFalse(rsc,
				v1alpha1.ReplicatedStorageClassCondReadyReasonInUse,
				fmt.Sprintf("Cannot recreate StorageClass %q: %s", oldSC.Name, usage))
			phase, message := computePhaseAndMessage(rsc)
			changed = applyPhase(rsc, phase, message) || changed
			if changed {
				if err := r.patchRSCStatus(rf.Ctx(), rsc, base); err != nil {
					return rf.Fail(err)
				}
			}
			return rf.DoneAndRequeueAfter(storageClassInUseRequeueInterval)
		}
		if objutilv1.HasFinalizer(oldSC, v1alpha1.StorageClassFinalizer) {
			base := oldSC.DeepCopy()
			objutilv1.RemoveFinalizer(oldSC, v1alpha1.StorageClassFinalizer)
			if err := r.patchStorageClass(rf.Ctx(), oldSC, base); err != nil {
				return rf.Fail(err)
			}
		}
		if err := r.deleteStorageClass(rf.Ctx(), oldSC); err != nil {
			return rf.Fail(err)
		}
		if err := r.createStorageClass(rf.Ctx(), targetSC); err != nil {
			return rf.Fail(err)
		}
		return rf.Continue()
	}

	if !isStorageClassMetadataInSync(targetSC, oldSC) {
		base := oldSC.DeepCopy()
		oldSC.Labels = maps.Clone(targetSC.Labels)
		oldSC.Annotations = maps.Clone(targetSC.Annotations)
		oldSC.Finalizers = slices.Clone(targetSC.Finalizers)
		if err := r.patchStorageClass(rf.Ctx(), oldSC, base); err != nil {
			return rf.Fail(err)
		}
	}

	return rf.Continue()
}

// computeTargetStorageClass builds the target StorageClass from RSC spec.
// The labels are those of the RSC without the ignored prefixes, plus managed-by,
// which the RSC cannot override; a label dropped from the RSC leaves the StorageClass.
// If oldSC is non-nil, existing annotations/finalizers are preserved
// (our values are added on top).
func computeTargetStorageClass(
	rsc *v1alpha1.ReplicatedStorageClass,
	oldSC *storagev1.StorageClass,
	ignoredLabelPrefixes []string,
) (*storagev1.StorageClass, error) {
	allowVolumeExpansion := true
	reclaimPolicy := corev1.PersistentVolumeReclaimPolicy(rsc.Spec.ReclaimPolicy)

	var volumeBindingMode storagev1.VolumeBindingMode
	switch rsc.Spec.VolumeAccess {
	case v1alpha1.VolumeAccessLocal,
		v1alpha1.VolumeAccessEventuallyLocal,
		v1alpha1.VolumeAccessPreferablyLocal:
		volumeBindingMode = storagev1.VolumeBindingWaitForFirstConsumer
	case v1alpha1.VolumeAccessAny:
		volumeBindingMode = storagev1.VolumeBindingImmediate
	}

	sc := &storagev1.StorageClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       "StorageClass",
			APIVersion: "storage.k8s.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: rsc.Name,
		},
		AllowVolumeExpansion: &allowVolumeExpansion,
		Parameters: map[string]string{
			v1alpha1.CSIParamRSCNameKey:           rsc.Name,
			v1alpha1.CSIParamVolumeBindingModeKey: string(volumeBindingMode),
		},
		Provisioner:       v1alpha1.CSIProvisioner,
		ReclaimPolicy:     &reclaimPolicy,
		VolumeBindingMode: &volumeBindingMode,
	}

	// A CSI driver never sees the annotations of a StorageClass, so the share of
	// the filesystem to keep for the superuser travels as a parameter, which the
	// driver receives as the volume context of NodeStageVolume.
	reservedPercent, err := fsreserve.FromMap(rsc.Annotations)
	if err != nil {
		return nil, err
	}
	if reservedPercent != fsreserve.Default {
		sc.Parameters[fsreserve.ParameterKey] = strconv.Itoa(reservedPercent)
	}

	// The CSI driver records the method in the spec of every volume it creates, which
	// is what fixes it for the volume: a later change recreates the StorageClass and
	// reaches only the volumes created from then on.
	if rsc.Spec.VolumeCleanup != "" {
		sc.Parameters[v1alpha1.CSIParamVolumeCleanupKey] = string(rsc.Spec.VolumeCleanup)
	}

	sc.Labels = filterLabelsForStorageClass(rsc.Labels, ignoredLabelPrefixes)
	if oldSC != nil {
		sc.Annotations = maps.Clone(oldSC.Annotations)
		sc.Finalizers = slices.Clone(oldSC.Finalizers)
	}

	objutilv1.AddFinalizer(sc, v1alpha1.StorageClassFinalizer)
	objutilv1.SetLabel(sc, v1alpha1.ManagedByLabelKey, v1alpha1.ManagedByLabelValue)
	// The storage-foundation VolumeSnapshot webhook takes the class of a snapshot
	// from this annotation. As in the LINSTOR control plane, the module's value
	// replaces one set by hand.
	if rsc.Spec.Storage != nil && rsc.Spec.Storage.Type == v1alpha1.ReplicatedStoragePoolTypeLVMThin {
		objutilv1.SetAnnotation(sc, v1alpha1.StorageClassVolumeSnapshotClassAnnotationKey, v1alpha1.VolumeSnapshotClassName)
	} else {
		objutilv1.RemoveAnnotation(sc, v1alpha1.StorageClassVolumeSnapshotClassAnnotationKey)
	}

	return sc, nil
}

func filterLabelsForStorageClass(rscLabels map[string]string, ignoredLabelPrefixes []string) map[string]string {
	out := make(map[string]string, len(rscLabels)+1)
	for k, v := range rscLabels {
		if hasIgnoredLabelPrefix(k, ignoredLabelPrefixes) {
			continue
		}
		out[k] = v
	}
	return out
}

func hasIgnoredLabelPrefix(key string, ignoredLabelPrefixes []string) bool {
	for _, prefix := range ignoredLabelPrefixes {
		if prefix != "" && strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func isStorageClassSpecInSync(targetSC, oldSC *storagev1.StorageClass) bool {
	return maps.Equal(oldSC.Parameters, targetSC.Parameters) &&
		oldSC.Provisioner == targetSC.Provisioner &&
		ptr.Equal(oldSC.ReclaimPolicy, targetSC.ReclaimPolicy) &&
		ptr.Equal(oldSC.VolumeBindingMode, targetSC.VolumeBindingMode)
}

func isStorageClassMetadataInSync(targetSC, oldSC *storagev1.StorageClass) bool {
	return maps.Equal(oldSC.Labels, targetSC.Labels) &&
		maps.Equal(oldSC.Annotations, targetSC.Annotations) &&
		slices.Equal(oldSC.Finalizers, targetSC.Finalizers)
}

// ──────────────────────────────────────────────────────────────────────────────
// Single-call I/O helper categories
//

// getRSC fetches an RSC by name. Returns (nil, nil) if not found.
func (r *Reconciler) getRSC(ctx context.Context, name string) (*v1alpha1.ReplicatedStorageClass, error) {
	var rsc v1alpha1.ReplicatedStorageClass
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &rsc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &rsc, nil
}

// getRSP fetches an RSP by name. Returns (nil, nil) if not found.
func (r *Reconciler) getRSP(ctx context.Context, name string) (*v1alpha1.ReplicatedStoragePool, error) {
	var rsp v1alpha1.ReplicatedStoragePool
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &rsp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &rsp, nil
}

// getUsedStoragePoolNames returns names of RSPs used by this RSC.
// Uses the index for efficient lookup and UnsafeDisableDeepCopy for performance.
func (r *Reconciler) getUsedStoragePoolNames(ctx context.Context, rscName string) ([]string, error) {
	var unsafeList v1alpha1.ReplicatedStoragePoolList
	if err := r.cl.List(ctx, &unsafeList,
		client.MatchingFields{indexes.IndexFieldRSPByUsedByRSCName: rscName},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return nil, err
	}

	names := make([]string, len(unsafeList.Items))
	for i := range unsafeList.Items {
		names[i] = unsafeList.Items[i].Name
	}
	return names, nil
}

// getSortedRVsByRSC fetches RVs referencing a specific RSC using the index, sorted by name.
func (r *Reconciler) getSortedRVsByRSC(ctx context.Context, rscName string) ([]rvView, error) {
	var unsafeList v1alpha1.ReplicatedVolumeList
	if err := r.cl.List(ctx, &unsafeList,
		client.MatchingFields{indexes.IndexFieldRVByReplicatedStorageClassName: rscName},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return nil, err
	}

	rvs := make([]rvView, len(unsafeList.Items))
	for i := range unsafeList.Items {
		rvs[i] = newRVView(&unsafeList.Items[i])
	}

	sort.Slice(rvs, func(i, j int) bool {
		return rvs[i].name < rvs[j].name
	})

	return rvs, nil
}

// patchRSC patches the RSC main resource.
func (r *Reconciler) patchRSC(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	base *v1alpha1.ReplicatedStorageClass,
) error {
	return r.cl.Patch(ctx, rsc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// patchRSCStatus patches the RSC status subresource.
//
// A patch that moves the Ready condition away from what base holds records one
// Event on the RSC: Warning when Ready turns False, Normal otherwise, with the
// reason of the condition. The Event follows the patch, so a patch that fails
// on a conflict announces nothing, and a pass that only re-words the message
// records nothing.
func (r *Reconciler) patchRSCStatus(
	ctx context.Context,
	rsc *v1alpha1.ReplicatedStorageClass,
	base *v1alpha1.ReplicatedStorageClass,
) error {
	if err := r.cl.Status().Patch(ctx, rsc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if cur := conditions.Get(rsc.Status.Conditions, v1alpha1.ReplicatedStorageClassCondReadyType); cur != nil {
		prev := conditions.Get(base.Status.Conditions, v1alpha1.ReplicatedStorageClassCondReadyType)
		conditions.RecordTransition(r.recorder, rsc, prev, *cur)
	}
	return nil
}

// createRSP creates an RSP.
func (r *Reconciler) createRSP(ctx context.Context, rsp *v1alpha1.ReplicatedStoragePool) error {
	return r.cl.Create(ctx, rsp)
}

// patchRSP patches the RSP main resource.
func (r *Reconciler) patchRSP(
	ctx context.Context,
	rsp *v1alpha1.ReplicatedStoragePool,
	base *v1alpha1.ReplicatedStoragePool,
) error {
	return r.cl.Patch(ctx, rsp, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// patchRSPStatus patches the RSP status subresource.
func (r *Reconciler) patchRSPStatus(
	ctx context.Context,
	rsp *v1alpha1.ReplicatedStoragePool,
	base *v1alpha1.ReplicatedStoragePool,
) error {
	return r.cl.Status().Patch(ctx, rsp, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// deleteRSP deletes an RSP.
func (r *Reconciler) deleteRSP(ctx context.Context, rsp *v1alpha1.ReplicatedStoragePool) error {
	if rsp.DeletionTimestamp != nil {
		return nil
	}
	if err := client.IgnoreNotFound(r.cl.Delete(ctx, rsp, client.Preconditions{
		UID:             &rsp.UID,
		ResourceVersion: &rsp.ResourceVersion,
	})); err != nil {
		return err
	}
	rsp.DeletionTimestamp = ptr.To(metav1.Now())
	return nil
}

// --- StorageClass ---

// getStorageClass fetches a StorageClass by name. Returns (nil, nil) if not found.
func (r *Reconciler) getStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	var sc storagev1.StorageClass
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &sc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &sc, nil
}

// createStorageClass creates a StorageClass.
func (r *Reconciler) createStorageClass(ctx context.Context, sc *storagev1.StorageClass) error {
	return r.cl.Create(ctx, sc)
}

// patchStorageClass patches a StorageClass (main resource).
func (r *Reconciler) patchStorageClass(ctx context.Context, sc *storagev1.StorageClass, base *storagev1.StorageClass) error {
	return r.cl.Patch(ctx, sc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// deleteStorageClass deletes a StorageClass.
func (r *Reconciler) deleteStorageClass(ctx context.Context, sc *storagev1.StorageClass) error {
	if sc.DeletionTimestamp != nil {
		return nil
	}
	if err := client.IgnoreNotFound(r.cl.Delete(ctx, sc)); err != nil {
		return err
	}
	sc.DeletionTimestamp = ptr.To(metav1.Now())
	return nil
}
