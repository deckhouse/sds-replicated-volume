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
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-helpers/storage/ephemeral"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/deckhouse/sds-common-lib/conditions"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/lib/go/common/reconciliation/flow"
)

// ──────────────────────────────────────────────────────────────────────────────
// Wiring / construction
//

type Reconciler struct {
	cl        client.Client
	apiReader client.Reader
	recorder  conditions.EventRecorder
	// now returns the current time; tests replace it to get deterministic timestamps.
	now func() time.Time
}

var _ reconcile.Reconciler = (*Reconciler)(nil)

// NewReconciler creates a Reconciler.
func NewReconciler(cl client.Client) *Reconciler {
	return &Reconciler{cl: cl, apiReader: cl, now: time.Now}
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile
//

// Reconcile pattern: Pure orchestration
//
// Reconciles one ReplicatedNodeEviction: counts the data and voting replicas left on its node
// and publishes progress, blockers and the Completed/Blocked conditions in the status.
// A deleting request instead clears its node's move markers before releasing the finalizer.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	rf := flow.BeginRootReconcile(ctx)

	rne, err := r.getRNE(rf.Ctx(), req.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return rf.Done().ToCtrl()
		}
		return rf.Fail(err).ToCtrl()
	}
	if rne.DeletionTimestamp != nil {
		return r.reconcileDeletion(rf.Ctx(), rne).ToCtrl()
	}

	if outcome := r.reconcileFinalizer(rf.Ctx(), rne); outcome.ShouldReturn() {
		return outcome.ToCtrl()
	}
	return r.reconcileStatus(rf.Ctx(), rne).ToCtrl()
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: deletion
//

// reconcileDeletion waits for placement exclusion to end, clears this node's move
// markers, and releases the request only on a pass that observes no remaining markers.
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileDeletion(ctx context.Context, rne *v1alpha1.ReplicatedNodeEviction) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "deletion")
	defer rf.OnEnd(&outcome)

	if !obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer) {
		return rf.Done()
	}
	rsps, err := r.getRSPsByEligibleNode(rf.Ctx(), rne.Spec.NodeName)
	if err != nil {
		return rf.Failf(err, "listing ReplicatedStoragePools for node %s", rne.Spec.NodeName)
	}
	if slices.ContainsFunc(rsps, func(rsp v1alpha1.ReplicatedStoragePool) bool {
		return slices.ContainsFunc(rsp.Status.EligibleNodes, func(node v1alpha1.ReplicatedStoragePoolEligibleNode) bool {
			return node.NodeName == rne.Spec.NodeName && node.Evicting
		})
	}) {
		// The RSP watch wakes us when the flag clears. Until then RV could restart moves.
		return rf.Done()
	}
	rvs, err := r.getRVsByEvictionMoveNode(rf.Ctx(), rne.Spec.NodeName)
	if err != nil {
		return rf.Failf(err, "listing ReplicatedVolumes with moves off node %s", rne.Spec.NodeName)
	}
	for i := range rvs {
		rv := &rvs[i]
		targetMoves := computeTargetEvictionMoves(rv, rne.Spec.NodeName)
		base := rv.DeepCopy()
		rv.Status.EvictionMoves = targetMoves
		if err := r.patchRVStatus(rf.Ctx(), rv, base); err != nil {
			return rf.Failf(err, "clearing eviction moves on ReplicatedVolume %s", rv.Name)
		}
	}
	if len(rvs) > 0 {
		// The RV watch maps old marker nodes too. Wait for cache observation before
		// checking the index again; a successful write is not a consistent cached read.
		return rf.Done()
	}
	base := rne.DeepCopy()
	obju.RemoveFinalizer(rne, v1alpha1.RNEControllerFinalizer)
	return rf.DoneOrFail(r.patchRNE(rf.Ctx(), rne, base))
}

// computeTargetEvictionMoves retains only markers belonging to other nodes.
// The result owns its storage and can be assigned directly by the caller.
func computeTargetEvictionMoves(rv *v1alpha1.ReplicatedVolume, nodeName string) []v1alpha1.ReplicatedVolumeEvictionMove {
	return slices.DeleteFunc(slices.Clone(rv.Status.EvictionMoves), func(move v1alpha1.ReplicatedVolumeEvictionMove) bool {
		return move.NodeName == nodeName
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: finalizer
//

// reconcileFinalizer retains live requests for cancellation cleanup.
// Reconcile pattern: Conditional target evaluation
func (r *Reconciler) reconcileFinalizer(ctx context.Context, rne *v1alpha1.ReplicatedNodeEviction) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "finalizer")
	defer rf.OnEnd(&outcome)

	if obju.HasFinalizer(rne, v1alpha1.RNEControllerFinalizer) {
		return rf.Continue()
	}
	base := rne.DeepCopy()
	obju.AddFinalizer(rne, v1alpha1.RNEControllerFinalizer)
	if err := r.patchRNE(rf.Ctx(), rne, base); err != nil {
		return rf.Fail(err)
	}
	return rf.Continue()
}

// ──────────────────────────────────────────────────────────────────────────────
// Reconcile: status
//

// reconcileStatus counts replicas and publishes eviction progress.
// Reconcile pattern: In-place reconciliation
func (r *Reconciler) reconcileStatus(ctx context.Context, rne *v1alpha1.ReplicatedNodeEviction) (outcome flow.ReconcileOutcome) {
	rf := flow.BeginReconcile(ctx, "status")
	defer rf.OnEnd(&outcome)

	rvrs, err := r.getRVRsOnNode(rf.Ctx(), rne.Spec.NodeName)
	if err != nil {
		return rf.Failf(err, "listing ReplicatedVolumeReplicas on node %s", rne.Spec.NodeName)
	}

	// Read each volume once through the cached client, including absent volumes.
	actualVolumes := make(map[string]volumeEvictionObservation)
	var nodePods *corev1.PodList
	excludedByPool := make(map[string]bool)
	blockReports := make(map[string]v1alpha1.EvictionBlockedVolume)
	for i := range rvrs {
		rvr := &rvrs[i]
		if !holdsDataOrVote(rvr) {
			continue
		}
		name := rvr.Spec.ReplicatedVolumeName
		if _, seen := actualVolumes[name]; !seen {
			rv, err := r.getRV(rf.Ctx(), name)
			if err != nil {
				return rf.Failf(err, "getting ReplicatedVolume %s", name)
			}
			actualVolume := volumeEvictionObservation{rv: rv}
			active := isLiveRV(rv) && !rv.IsUnderMaintenance()
			if active && rv.Status.Configuration != nil {
				poolName := rv.Status.Configuration.ReplicatedStoragePoolName
				if poolName != "" {
					if _, seen := excludedByPool[poolName]; !seen {
						excludedByPool[poolName], err = r.getRSPNodeExcluded(rf.Ctx(), poolName, rne.Spec.NodeName)
						if err != nil {
							return rf.Failf(err, "getting ReplicatedStoragePool %s", poolName)
						}
					}
					actualVolume.nodeExcluded = excludedByPool[poolName]
				}
			}
			actualVolumes[name] = actualVolume
		}

		// Workload lookup only enriches an already typed blocker.
		reason, message := computeVolumeBlockReport(rvr, actualVolumes[name])
		if reason == "" {
			continue
		}
		blockReports[rvr.Name] = v1alpha1.EvictionBlockedVolume{Volume: name, Replica: rvr.Name, Reason: reason, Message: message}
		if reason != v1alpha1.EvictionBlockReasonWaitingForPodToLeave {
			continue
		}

		pv, err := r.getPV(rf.Ctx(), name)
		if err != nil {
			return rf.Failf(err, "getting PersistentVolume %s", name)
		}
		if pv == nil || pv.Spec.ClaimRef == nil {
			continue
		}
		var pods []string
		pods, nodePods, err = r.getSortedLocalConsumerPodNames(rf.Ctx(), pv, rne.Spec.NodeName, nodePods)
		if err != nil {
			return rf.Failf(err, "listing Pods on node %s", rne.Spec.NodeName)
		}
		if len(pods) > 0 {
			block := blockReports[rvr.Name]
			block.Message = fmt.Sprintf("waiting for pod %s to leave node %s; %s", strings.Join(pods, ", "), rvr.Spec.NodeName, block.Message)
			blockReports[rvr.Name] = block
		}
	}

	report := computeEvictionProgressReport(rvrs, actualVolumes, blockReports)
	if report.replicas == 0 {
		report.pendingLLVs, err = r.getSortedLLVNamesOnNode(rf.Ctx(), rne.Spec.NodeName)
		if err != nil {
			return rf.Failf(err, "listing backing LVMLogicalVolumes on node %s", rne.Spec.NodeName)
		}
	}
	reportStatus := computeEvictionStatusReport(rne, report, metav1.NewTime(r.now()))
	base := rne.DeepCopy()
	applyEvictionProgress(rne, reportStatus)
	if equality.Semantic.DeepEqual(base.Status, rne.Status) {
		return rf.Done()
	}
	reportEvents := computeEvictionEventsReport(rne, base)
	if err := r.patchRNEStatus(rf.Ctx(), rne, base); err != nil {
		return rf.Fail(err)
	}
	if r.recorder != nil {
		for _, event := range reportEvents {
			r.recorder.Eventf(rne, nil, event.eventType, event.reason, "Evict", "%s", event.note)
		}
	}
	return rf.Done()
}

// ──────────────────────────────────────────────────────────────────────────────
// Helpers: Reconcile (non-I/O)
//

// volumeEvictionObservation contains read-only volume and pool observations for this pass.
type volumeEvictionObservation struct {
	rv           *v1alpha1.ReplicatedVolume
	nodeExcluded bool
}

const maxEvictionReportEntries = 10

// evictionProgressReport counts the data and voting replicas still on the evicted node.
type evictionProgressReport struct {
	replicas         int32
	handedOff        int
	pendingLLVs      []string
	volumes          int32
	inProgress       int32
	blocked          int32
	blockedVolumes   []v1alpha1.EvictionBlockedVolume
	blockedCondition metav1.Condition
}

// computeEvictionProgressReport counts the replicas in rvrs that hold data or a vote, and the
// distinct volumes they belong to. A matching replica and node in its own RV marker counts as
// in progress unless blocked, including a terminating RVR. rvrs are placed on one node.
// The condition and counter cover all blocked volumes; only the displayed list is capped at ten.
func computeEvictionProgressReport(rvrs []v1alpha1.ReplicatedVolumeReplica, actualVolumes map[string]volumeEvictionObservation, blockReports map[string]v1alpha1.EvictionBlockedVolume) evictionProgressReport {
	volumes := make(map[string]struct{}, len(rvrs))
	var out evictionProgressReport
	for i := range rvrs {
		if !holdsDataOrVote(&rvrs[i]) {
			continue
		}
		out.replicas++
		rvr := &rvrs[i]
		volumes[rvr.Spec.ReplicatedVolumeName] = struct{}{}
		actualVolume := actualVolumes[rvr.Spec.ReplicatedVolumeName]
		if block, ok := blockReports[rvr.Name]; ok {
			if block.Reason == v1alpha1.EvictionBlockReasonHandedOffToEvacuation {
				out.handedOff++
			}
			block.Message = v1alpha1.TruncateEvictionMessage(block.Message)
			out.blockedVolumes = append(out.blockedVolumes, block)
		} else if isMovingOff(actualVolume.rv, rvr) {
			out.inProgress++
		}
	}
	out.volumes = int32(len(volumes))
	out.blocked = int32(len(out.blockedVolumes))
	slices.SortFunc(out.blockedVolumes, func(a, b v1alpha1.EvictionBlockedVolume) int {
		return cmp.Compare(a.Volume, b.Volume)
	})
	out.blockedCondition = computeBlockedConditionReport(out.blockedVolumes, out.handedOff)
	out.blockedVolumes = out.blockedVolumes[:min(maxEvictionReportEntries, len(out.blockedVolumes))]
	return out
}

// isLiveRV reports whether the volume exists and is not being deleted.
func isLiveRV(rv *v1alpha1.ReplicatedVolume) bool {
	return rv != nil && rv.DeletionTimestamp == nil
}

// computeVolumeBlockReport classifies a volume's eviction blocker without deciding convergence.
func computeVolumeBlockReport(
	replica *v1alpha1.ReplicatedVolumeReplica,
	volume volumeEvictionObservation,
) (v1alpha1.EvictionBlockReason, string) {
	rv := volume.rv
	if !isLiveRV(rv) {
		return "", ""
	}
	if rv.IsUnderMaintenance() {
		return v1alpha1.EvictionBlockReasonUnderMaintenance,
			fmt.Sprintf("volume is paused by spec.maintenance=%s; the replica will move when maintenance is cleared", rv.Spec.Maintenance)
	}
	if blocker := v1alpha1.FindEvictionBlockerIn(rv.Status.EvictionBlockers, replica.Name); blocker != nil {
		return blocker.Reason, blocker.Message
	}
	if volume.nodeExcluded {
		message := fmt.Sprintf("node %s is not among eligible nodes of pool %s; RV has not handed this replica off to evacuation; automatic evacuation cannot take over with Manual strategy, without an RSC, or while the node is Ready or within the NotReady grace period; return the node to the pool or resolve the conflict manually",
			replica.Spec.NodeName, rv.Status.Configuration.ReplicatedStoragePoolName)
		if cond := obju.GetStatusCondition(rv, v1alpha1.ReplicatedVolumeCondSatisfyEligibleNodesType); cond != nil && cond.Message != "" {
			message += "; " + cond.Message
		}
		return v1alpha1.EvictionBlockReasonGuardBlocked, message
	}
	return "", ""
}

// isMovingOff reports whether rv has a move marker for this replica off its node.
func isMovingOff(rv *v1alpha1.ReplicatedVolume, rvr *v1alpha1.ReplicatedVolumeReplica) bool {
	return rv != nil && slices.ContainsFunc(rv.Status.EvictionMoves, func(move v1alpha1.ReplicatedVolumeEvictionMove) bool {
		return move.ReplicaName == rvr.Name && move.NodeName == rvr.Spec.NodeName
	})
}

// holdsDataOrVote reports whether the replica still keeps data or a vote on its node, that is,
// whether the node is not evicted yet because of it. It answers "is the node clean", not "is
// this replica an evictee to move": it also counts replicas that are already leaving.
//
// Every type but Access holds data or a vote. An Access replica still counts while it keeps a
// backing volume: a replica demoted from Diskful has its spec.type flipped before its LLV is torn
// down. A replica being deleted counts too, until the object is gone: its DRBD resource and LLV
// are still being torn down.
func holdsDataOrVote(rvr *v1alpha1.ReplicatedVolumeReplica) bool {
	return rvr.Spec.Type != v1alpha1.ReplicaTypeAccess || rvr.Status.BackingVolume != nil
}

// computeBlockedConditionReport summarizes all entries before the status list is capped.
// Handoffs are reported separately and do not set Blocked=True.
func computeBlockedConditionReport(blocked []v1alpha1.EvictionBlockedVolume, handedOff int) metav1.Condition {
	cond := metav1.Condition{
		Type: v1alpha1.ReplicatedNodeEvictionCondBlockedType, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReplicatedNodeEvictionCondBlockedReasonNotBlocked,
	}
	if len(blocked) == 0 {
		return cond
	}
	counts := make(map[string]int)
	for _, volume := range blocked {
		if volume.Reason == v1alpha1.EvictionBlockReasonHandedOffToEvacuation {
			continue
		}
		var reason string
		switch volume.Reason {
		case v1alpha1.EvictionBlockReasonGuardBlocked:
			reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonGuardBlocked
		case v1alpha1.EvictionBlockReasonNoEligibleNode:
			reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonNoEligibleNode
		case v1alpha1.EvictionBlockReasonUnderMaintenance:
			reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonUnderMaintenance
		case v1alpha1.EvictionBlockReasonWaitingForPodToLeave:
			reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonWaitingForPodToLeave
		case v1alpha1.EvictionBlockReasonWaitingForResyncSlot:
			reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonWaitingForResyncSlot
		}
		counts[reason]++
	}
	if handedOff == len(blocked) {
		cond.Reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonHandedOffToEvacuation
		cond.Message = fmt.Sprintf("%d volume(s) handed off to evacuation", handedOff)
		return cond
	}
	reasons := slices.Sorted(maps.Keys(counts))
	cond.Status = metav1.ConditionTrue
	cond.Reason = reasons[0]
	if len(reasons) > 1 {
		cond.Reason = v1alpha1.ReplicatedNodeEvictionCondBlockedReasonMultiple
	}
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s: %d", reason, counts[reason]))
	}
	cond.Message = fmt.Sprintf("%d volume(s) blocked: %s", len(blocked)-handedOff, strings.Join(parts, ", "))
	if handedOff > 0 {
		cond.Message += fmt.Sprintf("; %d volume(s) handed off to evacuation", handedOff)
	}
	return cond
}

// evictionStatusReport contains the complete progress values to publish on the request.
type evictionStatusReport struct {
	phase              v1alpha1.ReplicatedNodeEvictionPhase
	reason             v1alpha1.ReplicatedNodeEvictionReason
	startedAt          *metav1.Time
	completedAt        *metav1.Time
	replicas           *v1alpha1.ReplicatedNodeEvictionReplicaCounts
	volumes            *v1alpha1.ReplicatedNodeEvictionVolumeCounts
	blockedVolumes     []v1alpha1.EvictionBlockedVolume
	blockedCondition   metav1.Condition
	completedCondition metav1.Condition
}

// computeEvictionStatusReport derives progress from the previous status and this pass's report.
// It retains the first start time, initial count and handoff reason. Completion requires no
// counted replicas or backing LLVs; returning replicas or LLVs clear the completion time.
// The blocker list remains read-only until applyEvictionProgress clones it into status.
func computeEvictionStatusReport(rne *v1alpha1.ReplicatedNodeEviction, report evictionProgressReport, now metav1.Time) evictionStatusReport {
	out := evictionStatusReport{
		phase:     v1alpha1.ReplicatedNodeEvictionPhaseInProgress,
		reason:    rne.Status.Reason,
		startedAt: rne.Status.StartedAt,
		replicas: &v1alpha1.ReplicatedNodeEvictionReplicaCounts{
			Initial: report.replicas, Remaining: report.replicas, InProgress: report.inProgress, Blocked: report.blocked,
		},
		volumes:          &v1alpha1.ReplicatedNodeEvictionVolumeCounts{Remaining: report.volumes},
		blockedVolumes:   report.blockedVolumes,
		blockedCondition: report.blockedCondition,
	}
	if report.handedOff > 0 {
		out.reason = v1alpha1.ReplicatedNodeEvictionReasonHandedOffToEvacuation
	}
	if out.startedAt == nil {
		out.startedAt = &now
	}
	if rne.Status.Replicas != nil {
		out.replicas.Initial = rne.Status.Replicas.Initial
	}
	if report.replicas == 0 && len(report.pendingLLVs) == 0 {
		out.phase = v1alpha1.ReplicatedNodeEvictionPhaseCompleted
		out.completedAt = rne.Status.CompletedAt
		if out.completedAt == nil {
			out.completedAt = &now
		}
		out.completedCondition = metav1.Condition{
			Type:    v1alpha1.ReplicatedNodeEvictionCondCompletedType,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ReplicatedNodeEvictionCondCompletedReasonNodeEvicted,
			Message: fmt.Sprintf("no data or voting replicas left on node %s", rne.Spec.NodeName),
		}
		return out
	}
	message := fmt.Sprintf("%d replica(s) on %d volume(s) left on node %s", report.replicas, report.volumes, rne.Spec.NodeName)
	if len(report.pendingLLVs) > 0 {
		names := strings.Join(report.pendingLLVs[:min(maxEvictionReportEntries, len(report.pendingLLVs))], ", ")
		if len(report.pendingLLVs) > maxEvictionReportEntries {
			names += ", ..."
		}
		message = fmt.Sprintf("no data or voting replicas left on node %s; waiting for deletion of %d backing volume(s): %s", rne.Spec.NodeName, len(report.pendingLLVs), names)
	}
	out.completedCondition = metav1.Condition{
		Type:    v1alpha1.ReplicatedNodeEvictionCondCompletedType,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.ReplicatedNodeEvictionCondCompletedReasonInProgress,
		Message: message,
	}
	return out
}

// applyEvictionProgress writes the computed progress values and conditions to status.
func applyEvictionProgress(rne *v1alpha1.ReplicatedNodeEviction, report evictionStatusReport) {
	st := &rne.Status
	st.Phase = report.phase
	st.Reason = report.reason
	st.StartedAt = report.startedAt
	st.CompletedAt = report.completedAt
	st.Replicas = report.replicas
	st.Volumes = report.volumes
	st.BlockedVolumes = slices.Clone(report.blockedVolumes)
	obju.SetStatusCondition(rne, report.blockedCondition)
	obju.SetStatusCondition(rne, report.completedCondition)
}

const (
	eventReasonEvictionStarted   = "EvictionStarted"
	eventReasonEvictionCompleted = "EvictionCompleted"
	eventReasonVolumeBlocked     = "VolumeBlocked"
)

// evictionEventReport describes an event to record after the status patch succeeds.
type evictionEventReport struct {
	eventType string
	reason    string
	note      string
}

// computeEvictionEventsReport compares the new status with its patch base.
// Events follow the ten-volume display limit and ignore changes to blocker messages alone.
func computeEvictionEventsReport(rne, base *v1alpha1.ReplicatedNodeEviction) []evictionEventReport {
	var report []evictionEventReport
	if base.Status.StartedAt == nil {
		report = append(report, evictionEventReport{
			eventType: corev1.EventTypeNormal, reason: eventReasonEvictionStarted,
			note: fmt.Sprintf("Evicting %d replica(s) on %d volume(s) from node %s", rne.Status.Replicas.Initial, rne.Status.Volumes.Remaining, rne.Spec.NodeName),
		})
	}
	if rne.Status.Phase == v1alpha1.ReplicatedNodeEvictionPhaseCompleted && base.Status.Phase != rne.Status.Phase {
		report = append(report, evictionEventReport{
			eventType: corev1.EventTypeNormal, reason: eventReasonEvictionCompleted,
			note: fmt.Sprintf("No data or voting replicas left on node %s", rne.Spec.NodeName),
		})
	}
	for _, blocked := range rne.Status.BlockedVolumes {
		if slices.ContainsFunc(base.Status.BlockedVolumes, func(previous v1alpha1.EvictionBlockedVolume) bool {
			return previous.Volume == blocked.Volume && previous.Reason == blocked.Reason
		}) {
			continue
		}
		note := fmt.Sprintf("Volume %s, replica %s: %s: %s", blocked.Volume, blocked.Replica, blocked.Reason, blocked.Message)
		report = append(report, evictionEventReport{
			eventType: corev1.EventTypeWarning, reason: eventReasonVolumeBlocked,
			note: v1alpha1.TruncateEvictionMessage(note),
		})
	}
	return report
}

// ──────────────────────────────────────────────────────────────────────────────
// Single-call I/O helper categories
//

// --- RNE ---

// getRNE fetches a ReplicatedNodeEviction by name.
func (r *Reconciler) getRNE(ctx context.Context, name string) (*v1alpha1.ReplicatedNodeEviction, error) {
	var rne v1alpha1.ReplicatedNodeEviction
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &rne); err != nil {
		return nil, err
	}
	return &rne, nil
}

// patchRNE patches request metadata with an optimistic lock.
func (r *Reconciler) patchRNE(ctx context.Context, rne, base *v1alpha1.ReplicatedNodeEviction) error {
	return r.cl.Patch(ctx, rne, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// patchRNEStatus patches status with an optimistic lock.
func (r *Reconciler) patchRNEStatus(ctx context.Context, rne, base *v1alpha1.ReplicatedNodeEviction) error {
	return r.cl.Status().Patch(ctx, rne, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// --- RSP ---

// getRSPNodeExcluded reports whether an existing pool excludes the node; NotFound returns false.
// Uses UnsafeDisableDeepCopy: the pool is read-only and not retained past this pass.
func (r *Reconciler) getRSPNodeExcluded(ctx context.Context, name, nodeName string) (bool, error) {
	var rsp v1alpha1.ReplicatedStoragePool
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &rsp, client.UnsafeDisableDeepCopy); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return !slices.ContainsFunc(rsp.Status.EligibleNodes, func(node v1alpha1.ReplicatedStoragePoolEligibleNode) bool {
		return node.NodeName == nodeName
	}), nil
}

// getRSPsByEligibleNode lists pools containing this node, in unspecified order.
// Uses UnsafeDisableDeepCopy: pools are only read and never retained past this pass.
func (r *Reconciler) getRSPsByEligibleNode(ctx context.Context, nodeName string) ([]v1alpha1.ReplicatedStoragePool, error) {
	var list v1alpha1.ReplicatedStoragePoolList
	if err := r.cl.List(ctx, &list, client.MatchingFields{indexes.IndexFieldRSPByEligibleNodeName: nodeName}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// --- RV ---

// getRV fetches a volume through the cached client. NotFound means no move is in progress.
// Uses UnsafeDisableDeepCopy: the volume is only read, never mutated or retained past the pass.
func (r *Reconciler) getRV(ctx context.Context, name string) (*v1alpha1.ReplicatedVolume, error) {
	var rv v1alpha1.ReplicatedVolume
	if err := r.cl.Get(ctx, client.ObjectKey{Name: name}, &rv, client.UnsafeDisableDeepCopy); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &rv, nil
}

// getRVsByEvictionMoveNode lists volumes with markers for this node, in unspecified order.
// Keeps the default deep copy: callers mutate the returned list elements during cleanup.
func (r *Reconciler) getRVsByEvictionMoveNode(ctx context.Context, nodeName string) ([]v1alpha1.ReplicatedVolume, error) {
	var list v1alpha1.ReplicatedVolumeList
	if err := r.cl.List(ctx, &list, client.MatchingFields{indexes.IndexFieldRVByEvictionMoveNodeName: nodeName}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// patchRVStatus patches the ReplicatedVolume status subresource with an optimistic lock.
func (r *Reconciler) patchRVStatus(ctx context.Context, rv, base *v1alpha1.ReplicatedVolume) error {
	return r.cl.Status().Patch(ctx, rv, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// --- RVR ---

// getRVRsOnNode lists the ReplicatedVolumeReplicas placed on the node in unspecified order.
// Uses UnsafeDisableDeepCopy: the replicas are only read, never mutated or retained.
func (r *Reconciler) getRVRsOnNode(ctx context.Context, nodeName string) ([]v1alpha1.ReplicatedVolumeReplica, error) {
	var list v1alpha1.ReplicatedVolumeReplicaList
	if err := r.cl.List(ctx, &list,
		client.MatchingFields{indexes.IndexFieldRVRByNodeName: nodeName},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// --- LVMLogicalVolume ---

// getSortedLLVNamesOnNode lists names of volume-labelled LLVs on their actual node, sorted.
// Uses UnsafeDisableDeepCopy: LLVs are read-only and not retained past this pass.
func (r *Reconciler) getSortedLLVNamesOnNode(ctx context.Context, nodeName string) ([]string, error) {
	var list snc.LVMLogicalVolumeList
	if err := r.cl.List(ctx, &list, client.MatchingFields{indexes.IndexFieldLLVByReplicatedVolumeNodeName: nodeName}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for _, llv := range list.Items {
		names = append(names, llv.Name)
	}
	slices.Sort(names)
	return names, nil
}

// --- PersistentVolume ---

// getPV reads a PV through the uncached API reader. NotFound means no pod names are available.
func (r *Reconciler) getPV(ctx context.Context, name string) (*corev1.PersistentVolume, error) {
	var pv corev1.PersistentVolume
	if err := r.apiReader.Get(ctx, client.ObjectKey{Name: name}, &pv); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &pv, nil
}

// --- Pod ---

// getSortedLocalConsumerPodNames returns sorted consumer names for a PV with a claimRef.
// It lazily reads all pods on node through the uncached API reader when nodePods is nil,
// returning the unordered snapshot for reuse during this reconcile pass. The manager's
// cache contains only agent pods; ResourceVersion=0 permits the API server's watch cache.
func (r *Reconciler) getSortedLocalConsumerPodNames(ctx context.Context, pv *corev1.PersistentVolume, node string, nodePods *corev1.PodList) ([]string, *corev1.PodList, error) {
	if nodePods == nil {
		nodePods = &corev1.PodList{}
		if err := r.apiReader.List(ctx, nodePods,
			client.MatchingFields{indexes.IndexFieldPodByNodeName: node},
			&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: "0"}},
		); err != nil {
			return nil, nil, err
		}
	}
	var names []string
	for _, pod := range nodePods.Items {
		if pod.Namespace != pv.Spec.ClaimRef.Namespace || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			if (volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == pv.Spec.ClaimRef.Name) ||
				(volume.Ephemeral != nil && ephemeral.VolumeClaimName(&pod, &volume) == pv.Spec.ClaimRef.Name) {
				names = append(names, pod.Namespace+"/"+pod.Name)
				break
			}
		}
	}
	slices.Sort(names)
	return names, nodePods, nil
}
