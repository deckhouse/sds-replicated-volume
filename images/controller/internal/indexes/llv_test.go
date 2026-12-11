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

package indexes_test

import (
	"testing"

	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
)

func TestExtractLLVReplicatedVolumeNodeName(t *testing.T) {
	labelled := func(status *snc.LVMLogicalVolumeStatus) *snc.LVMLogicalVolume {
		llv := &snc.LVMLogicalVolume{Status: status}
		obju.SetLabel(llv, v1alpha1.ReplicatedVolumeLabelKey, "")
		return llv
	}
	for _, tt := range []struct {
		name string
		obj  client.Object
		want []string
	}{
		{name: "labelled on node", obj: labelled(&snc.LVMLogicalVolumeStatus{NodeName: "node-1"}), want: []string{"node-1"}},
		{name: "another node", obj: labelled(&snc.LVMLogicalVolumeStatus{NodeName: "node-2"}), want: []string{"node-2"}},
		{name: "no label", obj: &snc.LVMLogicalVolume{Status: &snc.LVMLogicalVolumeStatus{NodeName: "node-1"}}},
		{name: "no status", obj: labelled(nil)},
		{name: "no node", obj: labelled(&snc.LVMLogicalVolumeStatus{})},
		{name: "wrong type", obj: &v1alpha1.ReplicatedVolume{}},
		{name: "nil object"},
		{name: "typed nil", obj: (*snc.LVMLogicalVolume)(nil)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(indexes.ExtractLLVReplicatedVolumeNodeName(tt.obj)).To(Equal(tt.want))
		})
	}
}
