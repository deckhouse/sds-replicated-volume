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
	"testing"

	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

func TestDiskfulToAccessReadiness(t *testing.T) {
	for _, tt := range []struct {
		name                       string
		local, attached, wrongType bool
		gmdr                       byte
		ready                      bool
		message                    string
	}{
		{name: "attached ready", attached: true, ready: true},
		{name: "Local attached", local: true, attached: true, message: "volumeAccess=Local requires Diskful on attached node"},
		{name: "Local unattached", local: true, message: "volumeAccess is Local"},
		{name: "GMDR", gmdr: 1, message: "would violate GMDR (ADR=1, need > 1)"},
		{name: "wrong type", wrongType: true, message: "member and replica must both be Diskful"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rv := &v1alpha1.ReplicatedVolume{}
			rv.Status.Configuration = minimalConfig.DeepCopy()
			rv.Status.Configuration.GuaranteedMinimumDataRedundancy = tt.gmdr
			if tt.local {
				rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessLocal
			}
			rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
				mkMember("rv-0", v1alpha1.DatameshMemberTypeDiskful, "node-0"),
				mkMember("rv-1", v1alpha1.DatameshMemberTypeDiskful, "node-1"),
			}
			rv.Status.Datamesh.Members[0].Attached = tt.attached
			rvrs := []*v1alpha1.ReplicatedVolumeReplica{mkRVRUpToDate("rv-0", "node-0", 0), mkRVRUpToDate("rv-1", "node-1", 0)}
			for _, rvr := range rvrs {
				rvr.Spec.Type = v1alpha1.ReplicaTypeDiskful
			}
			if tt.wrongType {
				rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
			}
			ready, message := DiskfulToAccessReadiness(rv, rvrs, "rv-0")
			if ready != tt.ready || message != tt.message {
				t.Fatalf("got (%t, %q), want (%t, %q)", ready, message, tt.ready, tt.message)
			}
		})
	}
}

func TestTieBreakerToAccessReadiness(t *testing.T) {
	for _, tt := range []struct {
		name                       string
		local, required, wrongType bool
		ready                      bool
		message                    string
	}{
		{name: "attached ready", ready: true},
		{name: "Local", local: true, message: "volumeAccess is Local"},
		{name: "last required TB", required: true, message: "TieBreaker required for quorum (Diskful=2 even, FTT=1): 0 operational TieBreaker(s) would remain, need 1"},
		{name: "wrong type", wrongType: true, message: "member and replica must both be TieBreaker"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rv := &v1alpha1.ReplicatedVolume{}
			rv.Status.Configuration = minimalConfig.DeepCopy()
			if tt.local {
				rv.Status.Configuration.VolumeAccess = v1alpha1.VolumeAccessLocal
			}
			rv.Status.Datamesh.Members = []v1alpha1.DatameshMember{
				mkMemberAttached("rv-0", v1alpha1.DatameshMemberTypeTieBreaker, "node-0"),
				mkMember("rv-1", v1alpha1.DatameshMemberTypeDiskful, "node-1"),
			}
			rvrs := []*v1alpha1.ReplicatedVolumeReplica{mkRVR("rv-0", "node-0", 0), mkRVRUpToDate("rv-1", "node-1", 0)}
			rvrs[0].Spec.Type = v1alpha1.ReplicaTypeTieBreaker
			rvrs[1].Spec.Type = v1alpha1.ReplicaTypeDiskful
			if tt.required {
				rv.Status.Configuration.FailuresToTolerate = 1
				rv.Status.Datamesh.Members = append(rv.Status.Datamesh.Members, mkMember("rv-2", v1alpha1.DatameshMemberTypeDiskful, "node-2"))
				other := mkRVRUpToDate("rv-2", "node-2", 0)
				other.Spec.Type = v1alpha1.ReplicaTypeDiskful
				rvrs = append(rvrs, other)
			}
			if tt.wrongType {
				rvrs[0].Spec.Type = v1alpha1.ReplicaTypeAccess
			}
			ready, message := TieBreakerToAccessReadiness(rv, rvrs, "rv-0")
			if ready != tt.ready || message != tt.message {
				t.Fatalf("got (%t, %q), want (%t, %q)", ready, message, tt.ready, tt.message)
			}
		})
	}
}
