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

// Package syncbudget decides which volumes may start a resync and which must wait,
// so that no node is asked to serve more resync ends than it can carry.
//
// Everything here is pure: no Kubernetes client, no DeepCopy, no time, no randomness.
// The package holds no state between calls — occupancy is derived from the observed
// state of replicas, and queue order from a total sort.
// Claims prioritize stopped IO, configured-copy deficits, then planned eviction moves.
// Eviction uses the same resync ends as healing; there is no separate eviction concurrency limit.
package syncbudget

import (
	v1alpha1 "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

// Class is the priority of a volume's claim on a resync slot.
//
// The ladder is the declaration order below: a smaller Class outranks a larger one.
// A configured-copy deficit outranks eviction even when both occur on the same volume.
type Class uint8

const (
	// ClassIOBlocked is a volume with no UpToDate copy left, so its IO is stopped.
	ClassIOBlocked Class = iota
	// ClassDeficit is a volume holding fewer UpToDate copies than it is owed. A lost copy and a
	// freshly widened configuration are one state here: by the numbers they are identical.
	ClassDeficit
	// ClassEviction is a volume whose configured copies are UpToDate but which still needs
	// data copied to replacements for evictees that remain datamesh members.
	ClassEviction
	// ClassNone is a volume that needs no resync slot. It is not the lowest priority:
	// a ClassNone volume never enters the queue at all.
	ClassNone
)

// String names the class for a log line. A value outside the ladder is named rather than left
// blank, so a bug upstream cannot produce an empty name.
func (c Class) String() string {
	switch c {
	case ClassIOBlocked:
		return "IOBlocked"
	case ClassDeficit:
		return "Deficit"
	case ClassEviction:
		return "Eviction"
	case ClassNone:
		return "None"
	default:
		return "Unknown"
	}
}

// ComputeActualSyncClass reports the priority of rv's claim on a resync slot.
//
// It reads only rv: the configured count comes from status.configuration, held copies from
// status.effectiveLayout, and pending eviction copies from status.evictionMoves whose evictees
// are Diskful or LiminalDiskful members in status.datamesh. No replica list is needed.
func ComputeActualSyncClass(rv *v1alpha1.ReplicatedVolume) Class {
	deficit, short, ok := computeActualCopiesShort(rv)
	if !ok {
		return ClassNone
	}

	// 1. Effective GMDR below zero means not one UpToDate copy is left and the
	// volume's IO is stopped. Nothing outranks that.
	if gmdr := rv.Status.EffectiveLayout.GuaranteedMinimumDataRedundancy; gmdr != nil && *gmdr < 0 {
		return ClassIOBlocked
	}

	// 2. A volume short of configured copies is in deficit, even during an eviction.
	if deficit > 0 {
		return ClassDeficit
	}

	// 3. Each D/D∅ evictee needs an additional UpToDate copy before it leaves.
	if short > 0 {
		return ClassEviction
	}

	return ClassNone
}

// computeActualCopiesShort reports the configured-copy deficit (owed - upToDateVoters) and the
// total shortfall (owed + moves - upToDateVoters). moves counts eviction markers whose evictees
// are still Diskful or LiminalDiskful members, even before a replacement is created.
// TB moves need no data resync and add no demand. Markers retained after an
// evictee leaves add nothing. Without a resolved configuration there is no owed count, so ok is false.
//
// Both the class ladder and the per-sender charge read it, and they must agree exactly: a volume
// the class calls short but the charge calls satisfied would queue forever without asking for
// anything.
//
// The held count is upToDateVoters and not the member count, because members are joined before
// data is copied into them. Both counts may be negative; only the total shortfall charges senders,
// while the configured-copy deficit distinguishes Deficit from Eviction in the class ladder.
func computeActualCopiesShort(rv *v1alpha1.ReplicatedVolume) (deficit, short int, ok bool) {
	cfg := rv.Status.Configuration
	if cfg == nil {
		// No resolved configuration means no D, so there is no count to fall short of.
		return 0, 0, false
	}

	// Through IntendedDiskfulCount, the single source of the FTT+GMDR+1 formula.
	owed := v1alpha1.IntendedDiskfulCount(cfg.FailuresToTolerate, cfg.GuaranteedMinimumDataRedundancy)

	deficit = owed - int(rv.Status.EffectiveLayout.UpToDateVoters)
	short = deficit + ComputeActualPendingEvictionCopies(rv)
	return deficit, short, true
}

// ComputeActualPendingEvictionCopies counts the extra data copies owed by marked moves
// whose evictees are still Diskful or LiminalDiskful datamesh members. TB moves and
// markers retained after an evictee leaves the voting layout add no resync demand.
// Both the limiter and rv_controller's progress report use this count.
func ComputeActualPendingEvictionCopies(rv *v1alpha1.ReplicatedVolume) int {
	pending := 0
	for _, move := range rv.Status.EvictionMoves {
		if member := rv.Status.Datamesh.FindMemberByName(move.ReplicaName); member != nil && member.Type.IsVoter() {
			pending++
		}
	}
	return pending
}
