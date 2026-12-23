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
	"strings"

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/kubeclient"
	"github.com/deckhouse/sds-common-lib/modulehooks"
)

var _ = registry.RegisterFunc(&pkg.HookConfig{
	OnAfterDeleteHelm: &pkg.OrderedConfig{Order: 20},
}, handlerRemoveNodeLabelsOnModuleDelete)

var nodeLabels = modulehooks.NodeLabels{
	"storage.deckhouse.io/sds-replicated-volume-node": "",
	"storage.deckhouse.io/sds-replicated-volume-drbd": "",
}

// agentNodeLabel is the label of this module that schedules the
// sds-node-configurator agent on a Node.
const agentNodeLabel = "storage.deckhouse.io/sds-replicated-volume-node"

func handlerRemoveNodeLabelsOnModuleDelete(ctx context.Context, input *pkg.HookInput) error {
	cl, err := kubeclient.New(clientgoscheme.AddToScheme)
	if err != nil {
		return fmt.Errorf("initialize Kubernetes client: %w", err)
	}
	return removeNodeLabels(ctx, cl, input.Logger)
}

// removeNodeLabels removes the node labels of the module, keeping agentNodeLabel
// on the Nodes that still host an LVMVolumeGroup.
func removeNodeLabels(ctx context.Context, cl client.Client, logger pkg.Logger) error {
	withLVG, err := nodesWithLVMVolumeGroups(ctx, cl)
	if err != nil {
		return err
	}
	return modulehooks.RemoveNodeLabels(ctx, cl, keepAgentLabelWhereLVMVolumeGroupsRemain(withLVG, logger))
}

// keepAgentLabelWhereLVMVolumeGroupsRemain is ownsNodeLabel that leaves
// agentNodeLabel on a Node that still hosts an LVMVolumeGroup: the label may be
// what keeps the sds-node-configurator agent there, and only the agent removes
// an LVMVolumeGroup and its LVMLogicalVolumes. It is taken off by hand after the
// cleanup. The other labels of the module go as before.
func keepAgentLabelWhereLVMVolumeGroupsRemain(withLVG map[string]bool, logger pkg.Logger) func(nodeName, key, value string) bool {
	return func(nodeName, key, value string) bool {
		if !ownsNodeLabel(nodeName, key, value) {
			return false
		}
		if key == agentNodeLabel && withLVG[nodeName] {
			logger.Info(fmt.Sprintf("keeping the %s label on node %s: it still hosts an LVMVolumeGroup, which only the sds-node-configurator agent can remove; "+
				"after the cleanup run: d8 k label node %s %s-", key, nodeName, nodeName, key))
			return false
		}
		return true
	}
}

func ownsNodeLabel(nodeName, key, value string) bool {
	if key == "storage.deckhouse.io/sds-replicated-volume-drbd" {
		return true
	}
	if key == "topology.sds-replicated-volume-csi/node" {
		return value == nodeName
	}

	// The legacy LINSTOR CSI driver reports the node name and a "true"
	// segment for each accessible storage pool.
	if key == "storage.deckhouse.io/sds-replicated-volume-hostname" {
		return value == nodeName
	}
	if pool, ok := strings.CutPrefix(key, "storage.deckhouse.io/sds-replicated-volume-sp-"); ok {
		return pool != "" && value == "true"
	}
	return nodeLabels.Owns(nodeName, key, value)
}
