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

package syncbudget_test

import (
	"testing"

	"k8s.io/utils/ptr"

	v1alpha1 "github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/syncbudget"
)

// newRV builds a ReplicatedVolume with the configured FTT/GMDR (which give D) and the effective
// layout D is compared against. Eviction tests add their markers and datamesh members explicitly.
func newRV(ftt, gmdr byte, upToDateVoters int8, effectiveGMDR *int8) *v1alpha1.ReplicatedVolume {
	return &v1alpha1.ReplicatedVolume{
		Status: v1alpha1.ReplicatedVolumeStatus{
			Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
				FailuresToTolerate:              ftt,
				GuaranteedMinimumDataRedundancy: gmdr,
			},
			EffectiveLayout: v1alpha1.ReplicatedVolumeEffectiveLayout{
				UpToDateVoters:                  upToDateVoters,
				GuaranteedMinimumDataRedundancy: effectiveGMDR,
			},
		},
	}
}

// Every rung needs its own stable string and no input may ever yield an empty name.
func TestClassString(t *testing.T) {
	tests := []struct {
		class syncbudget.Class
		want  string
	}{
		{syncbudget.ClassIOBlocked, "IOBlocked"},
		{syncbudget.ClassDeficit, "Deficit"},
		{syncbudget.ClassEviction, "Eviction"},
		{syncbudget.ClassNone, "None"},
	}

	seen := make(map[string]bool, len(tests))
	for _, tt := range tests {
		got := tt.class.String()
		if got != tt.want {
			t.Errorf("Class(%d).String() = %q, want %q", tt.class, got, tt.want)
		}
		if seen[got] {
			t.Errorf("label %q is used by more than one rung", got)
		}
		seen[got] = true
	}

	if got := syncbudget.Class(200).String(); got == "" {
		t.Error("a class outside the ladder produced an empty name")
	}
}

func TestClassOrder(t *testing.T) {
	if syncbudget.ClassIOBlocked >= syncbudget.ClassDeficit ||
		syncbudget.ClassDeficit >= syncbudget.ClassEviction ||
		syncbudget.ClassEviction >= syncbudget.ClassNone {
		t.Fatal("class order must be IOBlocked < Deficit < Eviction < None")
	}
}

func TestTieBreakerEvictionNeedsNoResyncClaim(t *testing.T) {
	rv := newRV(1, 0, 2, new(int8(0)))
	rv.Name = "rv-a"
	rv.Status.DatameshRevision = 1
	rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
		{Name: "rv-a-0", NodeName: "node-a", Type: v1alpha1.DatameshMemberTypeDiskful},
		{Name: "rv-a-1", NodeName: "node-b", Type: v1alpha1.DatameshMemberTypeDiskful},
		{Name: "rv-a-2", NodeName: "node-c", Type: v1alpha1.DatameshMemberTypeTieBreaker},
	}
	rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{ReplicaName: "rv-a-2", NodeName: "node-c"}}
	sender := newRVR("node-a", v1alpha1.ReplicaTypeDiskful, v1alpha1.DiskStateUpToDate)
	sender.Name = "rv-a-0"
	rvrs := []*v1alpha1.ReplicatedVolumeReplica{sender}
	if got := syncbudget.ComputeActualSyncClass(rv); got != syncbudget.ClassNone {
		t.Errorf("TB move class = %v, want None", got)
	}
	if syncbudget.MayClaim(rv) {
		t.Error("a TB move must not enter the resync queue")
	}
	if claim, ok := syncbudget.ComputeActualClaim(rv, rvrs, nil); ok {
		t.Errorf("a TB move claims resync ends: %v", claim)
	}
	if ends := syncbudget.ComputeActualNeededEnds(rv, rvrs); len(ends) != 0 {
		t.Errorf("a TB move needs resync ends: %v", ends)
	}
}

func TestComputeActualSyncClassEviction(t *testing.T) {
	tests := []struct {
		name            string
		upToDateVoters  int8
		effectiveGMDR   int8
		evicteeIsMember bool
		replacementName string
		want            syncbudget.Class
	}{
		{
			name:           "marker before replacement creation claims eviction",
			upToDateVoters: 3, effectiveGMDR: 1, evicteeIsMember: true,
			want: syncbudget.ClassEviction,
		},
		{
			name:           "replacement still syncing claims eviction",
			upToDateVoters: 3, effectiveGMDR: 1, evicteeIsMember: true,
			replacementName: "rv-3", want: syncbudget.ClassEviction,
		},
		{
			name:           "replacement up to date needs no slot",
			upToDateVoters: 4, effectiveGMDR: 1, evicteeIsMember: true,
			replacementName: "rv-3", want: syncbudget.ClassNone,
		},
		{
			name:           "evictee no longer a member needs no slot",
			upToDateVoters: 3, effectiveGMDR: 1,
			want: syncbudget.ClassNone,
		},
		{
			name:           "deficit outranks eviction",
			upToDateVoters: 2, effectiveGMDR: 1, evicteeIsMember: true,
			want: syncbudget.ClassDeficit,
		},
		{
			name:           "io blocked outranks deficit and eviction",
			upToDateVoters: 0, effectiveGMDR: -1, evicteeIsMember: true,
			want: syncbudget.ClassIOBlocked,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rv := newRV(1, 1, tt.upToDateVoters, new(tt.effectiveGMDR))
			rv.Status.EvictionMoves = []v1alpha1.ReplicatedVolumeEvictionMove{{
				ReplicaName:     "rv-0",
				ReplacementName: tt.replacementName,
			}}
			if tt.evicteeIsMember {
				rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{{Name: "rv-0", Type: v1alpha1.DatameshMemberTypeDiskful}}
			}
			if got := syncbudget.ComputeActualSyncClass(rv); got != tt.want {
				t.Errorf("ComputeActualSyncClass() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A volume mid-formation has no UpToDate copy by construction, so it lands on the top rung
// alongside a living volume that lost every copy. Keeping formation out of the queue is the
// scheduler's job, not the ladder's — there is deliberately no formation branch here.
func TestComputeActualSyncClassIgnoresFormation(t *testing.T) {
	forming := newRV(1, 1, 0, ptr.To(int8(-1)))
	forming.Status.DatameshRevision = 0

	living := newRV(1, 1, 0, ptr.To(int8(-1)))
	living.Status.DatameshRevision = 7

	if got := syncbudget.ComputeActualSyncClass(forming); got != syncbudget.ClassIOBlocked {
		t.Errorf("forming volume = %v, want %v", got, syncbudget.ClassIOBlocked)
	}
	if got := syncbudget.ComputeActualSyncClass(living); got != syncbudget.ClassIOBlocked {
		t.Errorf("living volume that lost every copy = %v, want %v", got, syncbudget.ClassIOBlocked)
	}
}

func TestComputeActualSyncClass(t *testing.T) {
	tests := []struct {
		name string
		rv   *v1alpha1.ReplicatedVolume
		want syncbudget.Class
	}{
		{
			// FTT1+GMDR1 gives D=3. Three UpToDate voters and a non-negative
			// effective GMDR mean the volume holds every copy it is owed.
			name: "every copy up to date — no slot needed",
			rv:   newRV(1, 1, 3, ptr.To(int8(1))),
			want: syncbudget.ClassNone,
		},
		{
			// FTT0+GMDR0 gives D=1: a single-replica volume holding its one copy. Its
			// effective GMDR is exactly 0, which also pins the rung above — zero is not
			// below zero, so it is not IO-blocked.
			name: "single-replica volume holding its one copy — no slot needed",
			rv:   newRV(0, 0, 1, ptr.To(int8(0))),
			want: syncbudget.ClassNone,
		},
		{
			// D=3 but only two copies carry data. Effective GMDR is still
			// non-negative, so IO runs and this is a deficit, not an outage.
			name: "one copy short of D — deficit",
			rv:   newRV(1, 1, 2, ptr.To(int8(1))),
			want: syncbudget.ClassDeficit,
		},
		{
			// No UpToDate voter left drives effective GMDR below zero, which is
			// what "IO is stopped" means. It outranks a plain deficit.
			name: "no up-to-date copy left — io blocked outranks deficit",
			rv:   newRV(1, 1, 0, ptr.To(int8(-1))),
			want: syncbudget.ClassIOBlocked,
		},
		{
			// A nil effective GMDR means "no fresh agent data", not "bad": a silent agent
			// must not buy the top rung.
			name: "effective gmdr unknown — not io blocked, falls through to deficit",
			rv:   newRV(1, 1, 0, nil),
			want: syncbudget.ClassDeficit,
		},
		{
			name: "effective gmdr unknown but all copies held — no slot needed",
			rv:   newRV(1, 1, 3, nil),
			want: syncbudget.ClassNone,
		},
		{
			// Without a resolved configuration there is no D, so there is no count to
			// fall short of. The scheduler already returns early on such a volume; the
			// ladder must still be total rather than panic.
			name: "no resolved configuration — no claim to make",
			rv:   &v1alpha1.ReplicatedVolume{},
			want: syncbudget.ClassNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := syncbudget.ComputeActualSyncClass(tt.rv); got != tt.want {
				t.Errorf("ComputeActualSyncClass() = %v, want %v", got, tt.want)
			}
		})
	}
}
