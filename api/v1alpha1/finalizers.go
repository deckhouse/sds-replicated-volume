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

package v1alpha1

const AgentFinalizer = "sds-replicated-volume.deckhouse.io/agent"

const RSCControllerFinalizer = "sds-replicated-volume.deckhouse.io/rsc-controller"

const RSCControllerFinalizerLegacy = "replicatedstorageclass.storage.deckhouse.io"

// RNEControllerFinalizer retains an eviction request until cancellation clears its move markers.
const RNEControllerFinalizer = "sds-replicated-volume.deckhouse.io/rne-controller"

const RVControllerFinalizer = "sds-replicated-volume.deckhouse.io/rv-controller"

const RVRControllerFinalizer = "sds-replicated-volume.deckhouse.io/rvr-controller"

// CSIControllerFinalizer is set on ReplicatedVolume and ReplicatedVolumeAttachment
// by the CSI controller when creating or ensuring those resources.
const CSIControllerFinalizer = "sds-replicated-volume.deckhouse.io/csi-controller"

// StorageClassFinalizer is set on Kubernetes StorageClass objects managed by
// the RSC controller. Uses the legacy storage.deckhouse.io prefix for
// backward compatibility with the old controller.
const StorageClassFinalizer = "storage.deckhouse.io/sds-replicated-volume"
