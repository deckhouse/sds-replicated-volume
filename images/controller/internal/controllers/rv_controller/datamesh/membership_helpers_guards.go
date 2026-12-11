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

package datamesh

import (
	"fmt"
	"slices"
	"strings"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	v1alpha1 "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/controllers/rv_controller/dmte"
)

// ──────────────────────────────────────────────────────────────────────────────
// Guard groups
//
// Predefined slices for DRY in plan registration. Plan files use them like:
//
//	addReplica.Plan("access/v1").
//	    Guards(commonAddGuards[:]...).
//	    Guards(guardVolumeAccessNotLocal). // plan-specific
//	    ...

// commonAddGuards are guards shared by all AddReplica plans.
// Typed as []any to be directly spreadable into PlanBuilder.Guards(...any).
//
// AddReplica(D) plans MUST also add defense-in-depth guards explicitly:
//   - Voter parity: guardVotersEven or guardVotersOdd
//   - QMR: guardQMRRaiseNeeded (qmr↑ plans)
//   - Feature: guardShadowDiskfulSupported (sD variants)
var commonAddGuards = []any{
	guardRVNotDeleting,
	guardRSPAvailable,
	guardNodeEligible,
	guardNodeHasAllSystemNetworks,
	guardNoMemberOnSameNode,
	guardAddressesPopulated,
}

// commonRemoveGuards are guards shared by all RemoveReplica plans.
// Typed as []any to be directly spreadable into PlanBuilder.Guards(...any).
var commonRemoveGuards = []any{
	guardNotAttached,
}

// loseVoterGuardsCommon are the lose-voter guards that do not depend on what the
// subject becomes. The zone FTT guard does depend on it and is appended per
// destination below (see loseVoterGuards / loseVoterToTieBreakerGuards).
var loseVoterGuardsCommon = []any{
	guardVolumeAccessLocalForDemotion,
	guardGMDRPreserved,
	guardFTTPreserved,
	guardZoneGMDRPreserved,
}

// loseVoterGuards are guards for transitions where a replica loses voter status and
// does NOT stay a quorum participant (RemoveReplica(D), ChangeReplicaType(D→A),
// ChangeReplicaType(D→sD)).
//
// Plans MUST also add defense-in-depth guards explicitly:
//   - Voter parity: guardVotersEven or guardVotersOdd
//   - QMR: guardQMRLowerNeeded (qmr↓ plans)
//   - Feature: guardShadowDiskfulSupported (sD variants)
var loseVoterGuards = slices.Concat(loseVoterGuardsCommon, []any{guardZoneFTTPreserved})

// loseVoterToTieBreakerGuards are guards for ChangeReplicaType(D→TB): the subject
// loses voter status but stays a quorum participant as a TieBreaker in its own zone,
// so the zone FTT arithmetic uses the retype-aware variant. Everything else is
// identical to loseVoterGuards.
//
// Plans MUST also add the voter-parity guard explicitly (guardVotersEven / guardVotersOdd).
var loseVoterToTieBreakerGuards = slices.Concat(
	loseVoterGuardsCommon, []any{guardZoneFTTPreservedForRetypeToTieBreaker})

// loseTBGuards are guards for transitions where a replica loses TieBreaker status
// (RemoveReplica(TB), ChangeReplicaType(TB→...)).
var loseTBGuards = []any{
	guardTBSufficient,
	guardZoneTBSufficient,
}

// gainVoterGuards are guards for transitions where a replica gains voter status
// (AddReplica(D), ChangeReplicaType(→D)).
var gainVoterGuards = []any{
	guardZonalSameZone,
	guardTransZonalVoterPlacement,
}

// gainTBGuards are guards for transitions where a replica gains TieBreaker status
// (AddReplica(TB), ChangeReplicaType(→TB)).
var gainTBGuards = []any{
	guardZonalSameZone,
	guardTransZonalTBPlacement,
}

// ──────────────────────────────────────────────────────────────────────────────
// Backing volume capacity guard
//

// maxDiskMembers is the maximum number of members with a backing volume.
// DRBD metadata is configured for max 7 peers (8 replicas total, including self).
const maxDiskMembers = 8

// guardMaxDiskMembers blocks if adding another disk-bearing member would exceed
// the DRBD limit. Counts current disk-bearing members plus in-flight transitions
// that will produce a disk-bearing member (ChangeType to disk type, or AddReplica
// for a disk type currently in a non-disk vestibule state like A).
func guardMaxDiskMembers(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	var current, pending int
	for i := range gctx.allReplicas {
		rc := &gctx.allReplicas[i]
		if rc.member == nil {
			continue
		}
		if rc.member.Type.HasBackingVolume() ||
			rc.member.Type == v1alpha1.DatameshMemberTypeLiminalDiskful ||
			rc.member.Type == v1alpha1.DatameshMemberTypeLiminalShadowDiskful {
			current++
			continue
		}
		if rc.membershipTransition == nil {
			continue
		}
		// Non-disk member with ChangeType transition to a disk type.
		if rc.membershipTransition.Type == v1alpha1.ReplicatedVolumeDatameshTransitionTypeChangeReplicaType &&
			(rc.membershipTransition.ToReplicaType == v1alpha1.ReplicaTypeDiskful ||
				rc.membershipTransition.ToReplicaType == v1alpha1.ReplicaTypeShadowDiskful) {
			pending++
			continue
		}
		// Non-disk member with AddReplica for a disk type (A vestibule:
		// member created as A, will become D∅ in a later step).
		if rc.membershipTransition.Type == v1alpha1.ReplicatedVolumeDatameshTransitionTypeAddReplica &&
			(rc.membershipTransition.ReplicaType == v1alpha1.ReplicaTypeDiskful ||
				rc.membershipTransition.ReplicaType == v1alpha1.ReplicaTypeShadowDiskful) {
			pending++
		}
	}

	total := current + pending
	if total >= maxDiskMembers {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("maximum disk members reached (%d/%d, %d current + %d pending)",
				total, maxDiskMembers, current, pending),
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Shared Add guards
//

// guardRVNotDeleting blocks membership transitions if the ReplicatedVolume is being deleted.
func guardRVNotDeleting(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	if gctx.deletionTimestamp != nil {
		return dmte.GuardResult{
			Blocked: true,
			Message: "volume is being deleted",
		}
	}
	return dmte.GuardResult{}
}

// guardAddressesPopulated blocks if the replica's RVR has no addresses yet.
func guardAddressesPopulated(_ *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if rctx.rvr == nil || len(rctx.rvr.Status.Addresses) == 0 {
		return dmte.GuardResult{
			Blocked: true,
			Message: "waiting for replica addresses to be populated",
		}
	}
	return dmte.GuardResult{}
}

// guardNoMemberOnSameNode blocks if a datamesh member already exists on the
// same node as the replica.
func guardNoMemberOnSameNode(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	for i := range gctx.allReplicas {
		rc := &gctx.allReplicas[i]
		if rc.member != nil && rc.nodeName == rctx.nodeName {
			return dmte.GuardResult{
				Blocked: true,
				Message: fmt.Sprintf("%s member %s already present on node %s",
					rc.member.Type, rc.member.Name, rc.nodeName),
			}
		}
	}
	return dmte.GuardResult{}
}

// guardRSPAvailable blocks if the ReplicatedStoragePool is not available.
func guardRSPAvailable(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	if gctx.rsp == nil {
		return dmte.GuardResult{
			Blocked: true,
			Message: "waiting for ReplicatedStoragePool to be available",
		}
	}
	return dmte.GuardResult{}
}

// guardNodeEligible blocks if the replica's node is not in the RSP eligible nodes,
// or is evicting and the membership request does not target Access.
// Uses lazy-cached eligibleNode on ReplicaContext.
func guardNodeEligible(_ *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if rctx.gctx.rsp == nil {
		return dmte.GuardResult{
			Blocked: true,
			Message: "waiting for ReplicatedStoragePool to be available",
		}
	}
	node := rctx.getEligibleNode()
	if node == nil {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("node %s is not in eligible nodes", rctx.nodeName),
		}
	}
	if node.Evicting && (rctx.membershipRequest == nil || rctx.membershipRequest.Request.Type != v1alpha1.ReplicaTypeAccess) {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("node %s is being evicted (ReplicatedNodeEviction)", rctx.nodeName),
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Shared Remove guards
//

// guardNotAttached blocks if the member is attached or an Attach/Detach
// transition is in progress. Prevents removal while the attachment state
// is changing (an in-flight Attach would set Attached=true after the
// member is removed, leaving an orphan attachment).
func guardNotAttached(_ *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if rctx.member != nil && rctx.member.Attached {
		return dmte.GuardResult{
			Blocked: true,
			Message: "replica is attached, detach required first",
		}
	}
	if rctx.attachmentTransition != nil {
		return dmte.GuardResult{
			Blocked: true,
			Message: strings.ToLower(string(rctx.attachmentTransition.Type)) + " transition in progress",
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Leaving-D guards
//
// Preconditions for removing a D voter (RemoveReplica(D), ChangeReplicaType(D→...)).

// removeDiskfulGuards are the guards every remove-diskful plan registers, besides
// its voter-parity and QMR guards. DiskfulRemovalReadiness evaluates this list.
var removeDiskfulGuards = slices.Concat(commonRemoveGuards, loseVoterGuards)

// DiskfulRemovalReadiness checks the RemoveReplica(D) safety guards against the
// current configuration without mutating inputs. Layout convergence uses the same
// guards as dispatch, so it cannot delete an RVR whose removal is already known
// to violate redundancy or zone quorum. The caller also checks active RVAs.
// upToDate reports whether the replica counts as an UpToDate copy (isUpToDateDiskful).
func DiskfulRemovalReadiness(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
) (ready, upToDate bool, message string) {
	gctx, rctx, message := findRemovalSubject(rv, rvrs, name,
		v1alpha1.DatameshMemberTypeDiskful, v1alpha1.ReplicaTypeDiskful)
	if rctx == nil {
		return false, false, message
	}
	upToDate = isUpToDateDiskful(rctx)
	if result := firstBlockedPlanGuard(gctx, rctx, removeDiskfulGuards); result.Blocked {
		if upToDate && upToDateDiskfulCount(gctx) == 1 && result.Message == guardGMDRPreserved(gctx, rctx).Message {
			result.Message = "would lose the last UpToDate copy; " + result.Message
		}
		return false, upToDate, result.Message
	}
	return true, upToDate, ""
}

// diskfulToAccessGuards is shared by both D→A plans and their readiness check.
// Voter parity is selected by dispatch and remains a plan-specific guard.
var diskfulToAccessGuards = slices.Concat(loseVoterGuards, []any{guardVolumeAccessNotLocal})

// DiskfulToAccessReadiness checks the D→A safety guards without mutating inputs.
// Attachment is allowed: Access preserves the pod's network access to the volume.
func DiskfulToAccessReadiness(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
) (ready bool, message string) {
	return planGuardsReadiness(rv, rvrs, name, v1alpha1.DatameshMemberTypeDiskful, v1alpha1.ReplicaTypeDiskful, diskfulToAccessGuards)
}

// planGuardsReadiness checks the first blocking guard for the exact member and replica types.
func planGuardsReadiness(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
	memberType v1alpha1.DatameshMemberType,
	replicaType v1alpha1.ReplicaType,
	guards []any,
) (bool, string) {
	gctx, rctx, message := findRemovalSubject(rv, rvrs, name, memberType, replicaType)
	if rctx == nil {
		return false, message
	}
	if result := firstBlockedPlanGuard(gctx, rctx, guards); result.Blocked {
		return false, result.Message
	}
	return true, ""
}

// findRemovalSubject builds the contexts for a readiness check and returns the named
// replica's context, or a nil context and the refusal when it is missing or not of the
// exact member and replica type the removal plan expects.
func findRemovalSubject(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
	memberType v1alpha1.DatameshMemberType,
	replicaType v1alpha1.ReplicaType,
) (*globalContext, *ReplicaContext, string) {
	p := buildContexts(rv, nil, rvrs, nil, FeatureFlags{}, nil)
	gctx := p.Global()
	for i := range gctx.allReplicas {
		rctx := &gctx.allReplicas[i]
		if rctx.name != name {
			continue
		}
		if rctx.member == nil || rctx.member.Type != memberType || rctx.rvr == nil || rctx.rvr.Spec.Type != replicaType {
			return gctx, nil, fmt.Sprintf("member and replica must both be %s", replicaType)
		}
		return gctx, rctx, ""
	}
	return gctx, nil, fmt.Sprintf("%s replica is missing", strings.ToLower(string(replicaType)))
}

// firstBlockedPlanGuard is firstBlockedGuard over a plan's guard list ([]any, as the plan
// builder takes it); a replica-scoped plan accepts only the replica-guard shape.
func firstBlockedPlanGuard(gctx *globalContext, rctx *ReplicaContext, guards []any) dmte.GuardResult {
	for _, guard := range guards {
		if result := guard.(func(*globalContext, *ReplicaContext) dmte.GuardResult)(gctx, rctx); result.Blocked {
			return result
		}
	}
	return dmte.GuardResult{}
}

// guardVolumeAccessLocalForDemotion blocks if the member is attached and
// volumeAccess is Local (Diskful must stay on attached node in Local mode).
func guardVolumeAccessLocalForDemotion(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if rctx.member != nil && rctx.member.Attached &&
		gctx.configuration.VolumeAccess == v1alpha1.VolumeAccessLocal {
		return dmte.GuardResult{
			Blocked: true,
			Message: "volumeAccess=Local requires Diskful on attached node",
		}
	}
	return dmte.GuardResult{}
}

// guardGMDRPreserved blocks if removing this voter would violate the GMDR guarantee.
// Condition: ADR > target_GMDR, where ADR is the UpToDate_D_count that survives the removal.
//
// The subject is subtracted from the count only when it is itself an UpToDate data copy
// (isUpToDateDiskful): removing a replica that carries no UpToDate copy does not reduce
// redundancy, and pretending otherwise blocks exactly the transitions that have nothing to lose
// (a degraded replica is the best retype candidate). For an UpToDate subject the arithmetic is
// unchanged.
func guardGMDRPreserved(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	targetGMDR := gctx.configuration.GuaranteedMinimumDataRedundancy
	adr := upToDateDiskfulCount(gctx)
	if isUpToDateDiskful(rctx) && adr > 0 {
		adr--
	}
	if adr <= targetGMDR {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("would violate GMDR (ADR=%d, need > %d)", adr, targetGMDR),
		}
	}
	return dmte.GuardResult{}
}

// guardFTTPreserved blocks if removing this voter would violate the FTT guarantee.
// Condition: D_count > D_min, where D_min = target_FTT + target_GMDR + 1.
func guardFTTPreserved(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	targetFTT := gctx.configuration.FailuresToTolerate
	targetGMDR := gctx.configuration.GuaranteedMinimumDataRedundancy
	dMin := v1alpha1.IntendedDiskfulCount(targetFTT, targetGMDR)
	voters := voterCount(gctx)
	if int(voters) <= dMin {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("would violate FTT (Diskful=%d, need > %d)", voters, dMin),
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Zonal guards
//

// guardZonalSameZone blocks if the replica is in a zone that is not the
// primary zone for Zonal topology. The primary zone is the zone with the
// maximum number of voter members. If multiple zones tie for the maximum,
// all are acceptable. Only applies to Zonal topology.
func guardZonalSameZone(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyZonal {
		return dmte.GuardResult{}
	}

	// Find primary zone(s): zone(s) with max voter count.
	perZone := voterCountPerZone(gctx)
	if len(perZone) == 0 {
		return dmte.GuardResult{} // no voters yet, any zone OK
	}

	var maxCount byte
	for _, zc := range perZone {
		if zc.Count > maxCount {
			maxCount = zc.Count
		}
	}

	// Determine replica zone: from member (ChangeType) or RSP (AddReplica).
	replicaZone := ""
	if rctx.member != nil {
		replicaZone = rctx.member.Zone
	} else if en := rctx.getEligibleNode(); en != nil {
		replicaZone = en.ZoneName
	} else {
		return dmte.GuardResult{} // RSP/node guards will block
	}

	// Check if replica's zone is among primary zones (max count).
	for _, zc := range perZone {
		if zc.Zone == replicaZone && zc.Count == maxCount {
			return dmte.GuardResult{}
		}
	}

	return dmte.GuardResult{
		Blocked: true,
		Message: fmt.Sprintf("zone %q is not the primary zone for Zonal topology", replicaZone),
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// TransZonal placement guards (gain)
//

// guardTransZonalVoterPlacement blocks adding a voter (D) into a zone if,
// after the addition, losing any zone would violate quorum (FTT) or data
// redundancy (GMDR). Only applies to TransZonal topology.
//
// For each zone z (including the added zone):
//
//	votersInZ = current voters in z (+ 1 if z == addedZone)
//	dSurviving = votersAfter - votersInZ
//	FTT: dSurviving >= qAfter, or dSurviving == qAfter-1 with TB tiebreaker
//	GMDR: dSurviving >= qmr
func guardTransZonalVoterPlacement(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyTransZonal {
		return dmte.GuardResult{}
	}

	// Determine added zone.
	addedZone := ""
	if rctx.member != nil {
		addedZone = rctx.member.Zone
	} else if en := rctx.getEligibleNode(); en != nil {
		addedZone = en.ZoneName
	} else {
		return dmte.GuardResult{} // RSP/node guards will block
	}

	voters := voterCount(gctx)
	votersAfter := voters + 1
	qAfter := computeTargetQ(votersAfter)
	qmr := gctx.datamesh.quorumMinimumRedundancy

	votersPerZone := voterCountPerZone(gctx)
	tbPerZone := tbCountPerZone(gctx)
	totalTB := tbCount(gctx)

	// Check every zone (including addedZone which may be new).
	checked := false
	for _, zc := range votersPerZone {
		zone := zc.Zone
		votersInZ := zc.Count
		if zone == addedZone {
			votersInZ++
			checked = true
		}

		dSurviving := votersAfter - votersInZ
		tbSurviving := totalTB - findZoneCount(tbPerZone, zone)

		// FTT check.
		if dSurviving < qAfter {
			if dSurviving != qAfter-1 || tbSurviving == 0 {
				return dmte.GuardResult{
					Blocked: true,
					Message: fmt.Sprintf(
						"adding to zone %q would violate zone FTT (losing zone %q would leave %d Diskful voters, q=%d, TB=%d)",
						addedZone, zone, dSurviving, qAfter, tbSurviving),
				}
			}
		}

		// GMDR check.
		if dSurviving < qmr {
			return dmte.GuardResult{
				Blocked: true,
				Message: fmt.Sprintf(
					"adding to zone %q would violate zone GMDR (losing zone %q would leave %d Diskful voters, need >= %d)",
					addedZone, zone, dSurviving, qmr),
			}
		}
	}

	// If addedZone is new (not in votersPerZone), check it separately.
	if !checked {
		// New zone with 1 voter after addition. Losing it: dSurviving = votersAfter - 1 = voters.
		// This is always safe (we had `voters` before, adding 1 to a fresh zone can't hurt others).
		// But still check for completeness.
		dSurviving := votersAfter - 1
		if dSurviving < qAfter {
			tbSurviving := totalTB - findZoneCount(tbPerZone, addedZone)
			if dSurviving != qAfter-1 || tbSurviving == 0 {
				return dmte.GuardResult{
					Blocked: true,
					Message: fmt.Sprintf(
						"adding to new zone %q would violate zone FTT (losing it would leave %d Diskful voters, q=%d)",
						addedZone, dSurviving, qAfter),
				}
			}
		}
		if dSurviving < qmr {
			return dmte.GuardResult{
				Blocked: true,
				Message: fmt.Sprintf(
					"adding to new zone %q would violate zone GMDR (losing it would leave %d Diskful voters, need >= %d)",
					addedZone, dSurviving, qmr),
			}
		}
	}

	return dmte.GuardResult{}
}

// guardTransZonalTBPlacement blocks adding a TB to a zone that already has
// more than 1 D voter. If TB shares a zone with 2D, losing that zone removes
// 2D + TB — the tiebreaker is gone precisely when it's most needed.
// Only applies to TransZonal topology.
func guardTransZonalTBPlacement(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyTransZonal {
		return dmte.GuardResult{}
	}

	// Determine TB zone.
	tbZone := ""
	if rctx.member != nil {
		tbZone = rctx.member.Zone
	} else if en := rctx.getEligibleNode(); en != nil {
		tbZone = en.ZoneName
	} else {
		return dmte.GuardResult{} // RSP/node guards will block
	}

	votersInTBZone := findZoneCount(voterCountPerZone(gctx), tbZone)
	if votersInTBZone > 1 {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf(
				"zone %q already has %d Diskful voters (TB zone must have at most 1)",
				tbZone, votersInTBZone),
		}
	}

	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// TransZonal guards (lose)
//

// guardZoneGMDRPreserved blocks if removing this voter would cause any zone
// loss to violate the GMDR guarantee. Only applies to TransZonal topology.
//
// For each zone z:
//
//	UpToDate_surviving = UpToDate_D_count_after_removal − UpToDate_in_zone(z)_after_removal
//	if UpToDate_surviving <= target_GMDR → blocked
//
// The subject is excluded exactly once and only when it is itself an UpToDate data copy
// (isUpToDateDiskful): it is then counted both in the total and in its own zone, so both are
// decremented; a subject that carries no UpToDate copy is in neither count and leaves both
// untouched. Subtracting it from the total unconditionally punished a degraded subject twice —
// and, when every UpToDate copy sat in one foreign zone, made the byte subtraction below
// underflow into a false pass.
func guardZoneGMDRPreserved(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyTransZonal {
		return dmte.GuardResult{}
	}

	targetGMDR := gctx.configuration.GuaranteedMinimumDataRedundancy
	totalUTD := upToDateDiskfulCount(gctx)
	perZone := upToDateDiskfulCountPerZone(gctx)
	subjectIsUTD := isUpToDateDiskful(rctx)
	removedZone := ""
	if rctx.member != nil {
		removedZone = rctx.member.Zone
	}

	adjustedTotal := totalUTD
	if subjectIsUTD && adjustedTotal > 0 {
		adjustedTotal--
	}

	for _, zc := range perZone {
		zone, zoneUTD := zc.Zone, zc.Count
		adjustedZoneUTD := zoneUTD
		if subjectIsUTD && zone == removedZone && adjustedZoneUTD > 0 {
			adjustedZoneUTD--
		}
		surviving := adjustedTotal - adjustedZoneUTD
		if surviving <= targetGMDR {
			return dmte.GuardResult{
				Blocked: true,
				Message: fmt.Sprintf(
					"would violate zone GMDR (losing zone %q after removal would leave %d UpToDate Diskful, need > %d)",
					zone, surviving, targetGMDR),
			}
		}
	}
	return dmte.GuardResult{}
}

// guardZoneFTTPreserved blocks if removing this voter would cause any zone
// loss to violate quorum. Only applies to TransZonal topology.
//
// Use for transitions after which the subject is no longer a quorum participant:
// RemoveReplica(D), ChangeReplicaType(D→A), ChangeReplicaType(D→sD).
// For D→TB use guardZoneFTTPreservedForRetypeToTieBreaker instead.
//
// For each zone z:
//
//	D_surviving = (D_count − 1) − D_in_zone(z)
//	  (adjusted if z is the zone of the removed D)
//	TB_surviving = TB_count − TB_in_zone(z)
//	q_after = floor((D_count − 1) / 2) + 1
//	Quorum holds if D_surviving >= q_after, or D_surviving == q_after−1 with TB_surviving > 0
func guardZoneFTTPreserved(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	return evaluateZoneFTT(gctx, rctx, false)
}

// guardZoneFTTPreservedForRetypeToTieBreaker is the ChangeReplicaType(D→TB) variant of
// guardZoneFTTPreserved. The subject does not disappear: it stays a quorum participant
// as a TieBreaker in its own zone. Modelling the retype as a plain D removal blocks
// legitimate TransZonal r3→r2 migrations (3D in three zones becomes 2D+1TB, which
// survives the loss of any zone) — the volume would stay Converging forever.
//
// Difference from the generic variant: for every zone z other than the subject's zone
// the surviving TieBreaker count includes the subject (+1). For the subject's own zone
// it does not — that future TieBreaker dies together with its zone.
func guardZoneFTTPreservedForRetypeToTieBreaker(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	return evaluateZoneFTT(gctx, rctx, true)
}

// evaluateZoneFTT is the shared zone-loss quorum arithmetic behind the two zone FTT
// guards. When subjectBecomesTieBreaker is true the subject is counted as a surviving
// TieBreaker for every zone except its own (see guardZoneFTTPreservedForRetypeToTieBreaker).
func evaluateZoneFTT(gctx *globalContext, rctx *ReplicaContext, subjectBecomesTieBreaker bool) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyTransZonal {
		return dmte.GuardResult{}
	}

	voters := voterCount(gctx)
	if voters == 0 {
		return dmte.GuardResult{}
	}
	votersAfter := voters - 1
	qAfter := computeTargetQ(votersAfter)

	votersPerZone := voterCountPerZone(gctx)
	tbPerZone := tbCountPerZone(gctx)
	totalTB := tbCount(gctx)
	removedZone := ""
	if rctx.member != nil {
		removedZone = rctx.member.Zone
	}

	for _, zc := range votersPerZone {
		zone, zoneVoters := zc.Zone, zc.Count
		adjustedZoneVoters := zoneVoters
		if zone == removedZone && adjustedZoneVoters > 0 {
			adjustedZoneVoters--
		}
		dSurviving := votersAfter - adjustedZoneVoters
		tbSurviving := totalTB - findZoneCount(tbPerZone, zone)
		if subjectBecomesTieBreaker && zone != removedZone {
			tbSurviving++
		}

		if dSurviving >= qAfter {
			continue
		}
		if dSurviving == qAfter-1 && tbSurviving > 0 {
			continue
		}
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf(
				"would violate zone FTT (losing zone %q would leave %d Diskful voters, q=%d, TB=%d)",
				zone, dSurviving, qAfter, tbSurviving),
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Leaving-TB guards
//
// Preconditions for removing a TB (RemoveReplica(TB), ChangeReplicaType(TB→...)).

// removeTieBreakerGuards is shared by readiness checks and RemoveReplica(TB).
var removeTieBreakerGuards = slices.Concat(commonRemoveGuards, loseTBGuards)

// tieBreakerToAccessGuards preserves the TB→A plan's guard order for readiness.
var tieBreakerToAccessGuards = slices.Concat([]any{guardVolumeAccessNotLocal}, loseTBGuards)

// TieBreakerToAccessReadiness checks the TB→A safety guards without mutating inputs.
// An attached TB can remain as Access once the other TB members cover quorum.
func TieBreakerToAccessReadiness(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
) (ready bool, message string) {
	return planGuardsReadiness(rv, rvrs, name, v1alpha1.DatameshMemberTypeTieBreaker, v1alpha1.ReplicaTypeTieBreaker, tieBreakerToAccessGuards)
}

// TieBreakerRemovalReadiness checks the RemoveReplica(TB) safety guards without
// mutating inputs. The caller also checks active RVAs and replacement readiness.
func TieBreakerRemovalReadiness(
	rv *v1alpha1.ReplicatedVolume,
	rvrs []*v1alpha1.ReplicatedVolumeReplica,
	name string,
) (ready bool, message string) {
	return planGuardsReadiness(rv, rvrs, name, v1alpha1.DatameshMemberTypeTieBreaker, v1alpha1.ReplicaTypeTieBreaker, removeTieBreakerGuards)
}

// guardTBSufficient blocks if releasing this TB would leave fewer OPERATIONAL TBs than
// required. TB_min is derived from the current voter count and target FTT via the shared
// v1alpha1.TieBreakersForDiskful formula (single source of truth for the D/TB layout).
// Note: this uses the current (actual) voter count, not the intended diskful count, so it
// stays correct during transitions where the two differ.
//
// The count is deliberately restricted to OPERATIONAL tie-breakers (isTieBreakerOperational)
// and excludes the subject. This is what makes replacing a tie-breaker strictly create-first:
// the old one is released only once its replacement actually provides tiebreak protection —
// completing AddReplica(TB) proves that the agents applied the revision, not that DRBD
// connections exist. Until then the terminating tie-breaker stays a working datamesh member
// (its finalizer holds it), so the protection is never lost for a moment. The layout
// convergence loop in rv_controller creates the replacement; if no free eligible node exists
// it reports CannotConverge and the old tie-breaker keeps working (see the rv_controller
// README, "tie-breaker replacement").
//
// The comparison is strict (`<`, not `<=`): the subject is already excluded from the count,
// so operationalAfterRemoval is exactly what the datamesh keeps, and blocking at equality
// would refuse a legitimate release when the remaining tie-breakers are exactly sufficient.
func guardTBSufficient(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	voters := voterCount(gctx)
	targetFTT := gctx.configuration.FailuresToTolerate

	tbMin := byte(v1alpha1.TieBreakersForDiskful(int(voters), int(targetFTT)))
	if tbMin == 0 {
		return dmte.GuardResult{}
	}

	operationalAfterRemoval, notOperational := operationalTieBreakerCount(gctx, rctx.ID())
	if operationalAfterRemoval < tbMin {
		msg := fmt.Sprintf(
			"TieBreaker required for quorum (Diskful=%d even, FTT=%d): %d operational TieBreaker(s) would remain, need %d",
			voters, targetFTT, operationalAfterRemoval, tbMin)
		if len(notOperational) > 0 {
			msg += "; " + strings.Join(notOperational, "; ")
		}
		return dmte.GuardResult{Blocked: true, Message: msg}
	}
	return dmte.GuardResult{}
}

// guardZoneTBSufficient blocks if removing this TB would violate zone-level TB
// coverage in TransZonal topology. After removal, each zone that needs TB
// coverage must still have it.
func guardZoneTBSufficient(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if gctx.configuration.Topology != v1alpha1.TopologyTransZonal {
		return dmte.GuardResult{}
	}

	voters := voterCount(gctx)
	targetFTT := gctx.configuration.FailuresToTolerate

	// TB is only required when D is even and FTT == D/2; TieBreakersForDiskful encodes that rule
	// (returns 1 exactly in that case), so an early exit when it returns 0 means "no TB needed".
	if v1alpha1.TieBreakersForDiskful(int(voters), int(targetFTT)) == 0 {
		return dmte.GuardResult{}
	}

	// Check that after removing this TB, at least one TB remains.
	tbs := tbCount(gctx)
	if tbs > 1 {
		// Multiple TBs: removing one still leaves coverage.
		return dmte.GuardResult{}
	}

	// Last TB — cannot remove without a replacement already in place.
	removedZone := ""
	if rctx.member != nil {
		removedZone = rctx.member.Zone
	}
	return dmte.GuardResult{
		Blocked: true,
		Message: fmt.Sprintf("would violate zone TB coverage (zone %q)", removedZone),
	}
}

// forceRemoveGuards retain the cancel-before-guards semantics for manual ForceLeave
// and orphan removal. Automatic evacuation is checked by membershipDispatcher
// (guardEvacuation), before it yields a decision that can cancel an active transition.
var forceRemoveGuards = []any{guardEmergencyForceRemove}

func guardEmergencyForceRemove(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	if isAutomaticEvacuation(gctx, rctx) {
		return dmte.GuardResult{} // Already checked by membershipDispatcher.
	}
	return firstBlockedGuard(gctx, rctx, guardNotAttached, guardMemberUnreachable)
}

// guardEvacuation is the ordered check for automatic evacuation: the emergency guards
// plus the live-copy guards that manual ForceLeave and orphan removal do not apply.
func guardEvacuation(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	return firstBlockedGuard(gctx, rctx,
		guardNotAttached,
		guardMemberUnreachable,
		guardEvacuationLiveQuorum,
		guardEvacuationLiveUpToDate,
	)
}

func firstBlockedGuard(
	gctx *globalContext,
	rctx *ReplicaContext,
	guards ...func(*globalContext, *ReplicaContext) dmte.GuardResult,
) dmte.GuardResult {
	for _, guard := range guards {
		if result := guard(gctx, rctx); result.Blocked {
			return result
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// ForceRemove guards
//

// guardEvacuationLiveQuorum checks the post-removal majority against live voters.
func guardEvacuationLiveQuorum(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	voters := voterCount(gctx)
	if rctx.member.Type.IsVoter() {
		voters--
	}
	quorum := computeTargetQ(voters)
	live := 0
	for i := range gctx.allReplicas {
		if isLiveEvacuationVoter(gctx, &gctx.allReplicas[i], rctx) {
			live++
		}
	}
	if live < int(quorum) {
		return dmte.GuardResult{Blocked: true, Message: fmt.Sprintf(
			"evacuation would leave %d live voter(s), quorum after removal needs %d", live, quorum)}
	}
	return dmte.GuardResult{}
}

func guardEvacuationLiveUpToDate(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	for i := range gctx.allReplicas {
		rc := &gctx.allReplicas[i]
		if isLiveEvacuationVoter(gctx, rc, rctx) && isUpToDateDiskful(rc) {
			return dmte.GuardResult{}
		}
	}
	return dmte.GuardResult{Blocked: true, Message: "no live UpToDate diskful replica would remain"}
}

// isLiveEvacuationVoter uses the same stale-agent signal as guardMemberUnreachable.
// Tie-breakers are not voters and deliberately cannot satisfy either evacuation guard.
func isLiveEvacuationVoter(gctx *globalContext, rc, subject *ReplicaContext) bool {
	if rc == subject || rc.member == nil || !rc.member.Type.IsVoter() || rc.rvr == nil {
		return false
	}
	if _, evacuating := gctx.evacuees[rc.name]; evacuating {
		return false
	}
	return isAgentReady(rc.rvr)
}

// guardMemberUnreachable blocks force-removal if any member with a ready agent
// reports a Connected DRBD connection to the subject. Prevents accidental
// force-removal of a member that is actually alive and participating.
func guardMemberUnreachable(gctx *globalContext, rctx *ReplicaContext) dmte.GuardResult {
	memberName := rctx.Name()
	var connectedFrom []string

	for i := range gctx.allReplicas {
		rc := &gctx.allReplicas[i]
		if rc.member == nil || rc.rvr == nil || rc.id == rctx.ID() {
			continue
		}

		// Skip replicas with stale status (agent not ready — Peers may be outdated).
		if obju.StatusCondition(rc.rvr, v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredType).
			ReasonEqual(v1alpha1.ReplicatedVolumeReplicaCondDRBDConfiguredReasonAgentNotReady).Eval() {
			continue
		}

		for _, peer := range rc.rvr.Status.Peers {
			if peer.Name == memberName && peer.ConnectionState == v1alpha1.ConnectionStateConnected {
				connectedFrom = append(connectedFrom, rc.name)
				break
			}
		}
	}

	if len(connectedFrom) > 0 {
		slices.Sort(connectedFrom)
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("member is reachable over DRBD (Connected from %d replica(s): [%s])",
				len(connectedFrom), strings.Join(connectedFrom, ", ")),
		}
	}

	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Defense-in-depth guards
//
// These guards verify dispatch decisions. They should never fire in normal
// operation — dispatch already guarantees correct plan selection. They exist
// as safety nets against dispatch bugs or future refactoring regressions.

// guardVotersEven blocks if the current voter count is not even.
// Defense: plans without q↑/q↓ expect even voters (even→odd transition).
func guardVotersEven(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	voters := voterCount(gctx)
	if voters%2 != 0 {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("internal check: expected even voter count, got %d", voters),
		}
	}
	return dmte.GuardResult{}
}

// guardVotersOdd blocks if the current voter count is not odd.
// Defense: plans with q↑/q↓ expect odd voters (odd→even transition).
func guardVotersOdd(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	voters := voterCount(gctx)
	if voters%2 == 0 {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("internal check: expected odd voter count, got %d", voters),
		}
	}
	return dmte.GuardResult{}
}

// guardQMRRaiseNeeded blocks if qmr is already at or above the target (config.GMDR + 1).
// Defense: plans with qmr↑ expect qmr < config.GMDR + 1.
func guardQMRRaiseNeeded(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	targetQMR := gctx.configuration.QuorumMinimumRedundancy()
	if gctx.datamesh.quorumMinimumRedundancy >= targetQMR {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("internal check: qmr raise not needed (qmr=%d >= target %d)",
				gctx.datamesh.quorumMinimumRedundancy, targetQMR),
		}
	}
	return dmte.GuardResult{}
}

// guardQMRLowerNeeded blocks if qmr is already at or below the target (config.GMDR + 1).
// Defense: plans with qmr↓ expect qmr > config.GMDR + 1.
func guardQMRLowerNeeded(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	targetQMR := gctx.configuration.QuorumMinimumRedundancy()
	if gctx.datamesh.quorumMinimumRedundancy <= targetQMR {
		return dmte.GuardResult{
			Blocked: true,
			Message: fmt.Sprintf("internal check: qmr lower not needed (qmr=%d <= target %d)",
				gctx.datamesh.quorumMinimumRedundancy, targetQMR),
		}
	}
	return dmte.GuardResult{}
}

// ──────────────────────────────────────────────────────────────────────────────
// Feature flag guards
//

// guardShadowDiskfulSupported blocks if the ShadowDiskful feature is not available.
// Requires the Flant DRBD kernel extension with the non-voting disk option.
// Used by AddReplica(sD) and AddReplica(D) via sD paths.
func guardShadowDiskfulSupported(gctx *globalContext, _ *ReplicaContext) dmte.GuardResult {
	if !gctx.features.ShadowDiskful {
		return dmte.GuardResult{
			Blocked: true,
			Message: "ShadowDiskful not supported: not all agents have reported support",
		}
	}
	return dmte.GuardResult{}
}
