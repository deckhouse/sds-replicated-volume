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

package indexes

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

const (
	// IndexFieldLLVByRVROwner is used to quickly list
	// LVMLogicalVolume objects owned by a specific ReplicatedVolumeReplica.
	IndexFieldLLVByRVROwner = "metadata.ownerReferences.rvr"
)

// RegisterLLVByRVROwner registers the index for listing
// LVMLogicalVolume objects by ownerReference to ReplicatedVolumeReplica.
func RegisterLLVByRVROwner(mgr manager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&snc.LVMLogicalVolume{},
		IndexFieldLLVByRVROwner,
		func(obj client.Object) []string {
			llv, ok := obj.(*snc.LVMLogicalVolume)
			if !ok {
				return nil
			}
			ownerRef := metav1.GetControllerOf(llv)
			if ownerRef == nil || ownerRef.Kind != "ReplicatedVolumeReplica" {
				return nil
			}
			return []string{ownerRef.Name}
		},
	); err != nil {
		return fmt.Errorf("index LVMLogicalVolume by ownerReference to RVR: %w", err)
	}
	return nil
}

// IndexFieldLLVByReplicatedVolumeNodeName indexes volume-labelled backing LLVs by their actual node.
const IndexFieldLLVByReplicatedVolumeNodeName = "status.nodeName.replicatedVolume"

// RegisterLLVByReplicatedVolumeNodeName registers the index used to wait for backing LV deletion.
func RegisterLLVByReplicatedVolumeNodeName(mgr manager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &snc.LVMLogicalVolume{},
		IndexFieldLLVByReplicatedVolumeNodeName, ExtractLLVReplicatedVolumeNodeName); err != nil {
		return fmt.Errorf("index LVMLogicalVolume by replicated volume node: %w", err)
	}
	return nil
}

// ExtractLLVReplicatedVolumeNodeName returns the actual LV node only for volume-labelled LLVs.
func ExtractLLVReplicatedVolumeNodeName(obj client.Object) []string {
	llv, ok := obj.(*snc.LVMLogicalVolume)
	if !ok || llv == nil || llv.Status == nil || llv.Status.NodeName == "" || !obju.HasLabel(llv, v1alpha1.ReplicatedVolumeLabelKey) {
		return nil
	}
	return []string{llv.Status.NodeName}
}
