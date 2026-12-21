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

package hooks_common

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// lvmVolumeGroupListGVK is the list kind of the LVMVolumeGroups of
// sds-node-configurator. It is read as unstructured: the hooks do not depend on
// the sds-node-configurator API.
var lvmVolumeGroupListGVK = schema.GroupVersionKind{Group: "storage.deckhouse.io", Version: "v1alpha1", Kind: "LVMVolumeGroupList"}

// nodesWithLVMVolumeGroups returns the Nodes that still host an
// LVMVolumeGroup, by spec.local.nodeName and status.nodes[].name. The
// sds-node-configurator agent is the only one that removes an LVMVolumeGroup
// and its LVMLogicalVolumes, and the node label of this module is what may be
// scheduling it on such a Node: taking the label away would leave them
// undeletable. A cluster without the LVMVolumeGroup kind has none.
func nodesWithLVMVolumeGroups(ctx context.Context, cl client.Reader) (map[string]bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(lvmVolumeGroupListGVK)
	if err := cl.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return map[string]bool{}, nil
		}
		return nil, fmt.Errorf("list LVMVolumeGroups: %w", err)
	}
	nodes := map[string]bool{}
	for _, item := range list.Items {
		if name, _, _ := unstructured.NestedString(item.Object, "spec", "local", "nodeName"); name != "" {
			nodes[name] = true
		}
		statusNodes, _, _ := unstructured.NestedSlice(item.Object, "status", "nodes")
		for _, entry := range statusNodes {
			if m, ok := entry.(map[string]interface{}); ok {
				if name, ok := m["name"].(string); ok && name != "" {
					nodes[name] = true
				}
			}
		}
	}
	return nodes, nil
}
