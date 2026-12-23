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
	"reflect"
	"testing"

	"github.com/deckhouse/deckhouse/pkg/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestOwnsNodeLabel(t *testing.T) {
	const prefix = "storage.deckhouse.io/sds-replicated-volume-"
	for _, tc := range []struct {
		key, value string
		want       bool
	}{
		{prefix + "node", "", true},
		{prefix + "node", "manual", false},
		{prefix + "drbd", "9.2.19-flant.22", true},
		{prefix + "drbd", "", true},
		{prefix + "hostname", "worker", true},
		{prefix + "hostname", "custom", false},
		{"topology.sds-replicated-volume-csi/node", "worker", true},
		{"topology.sds-local-volume-csi/node", "worker", false},
		{prefix + "sp-fast", "true", true},
		{prefix + "sp-fast", "false", false},
		{prefix + "sp-", "true", false},
		{"linbit.com/sp-fast", "true", false},
		{"storage.deckhouse.io/sds-elastic-node", "", false},
		{"class.storage.deckhouse.io/other", "", false},
	} {
		if got := ownsNodeLabel("worker", tc.key, tc.value); got != tc.want {
			t.Errorf("%s=%q: got %t, want %t", tc.key, tc.value, got, tc.want)
		}
	}
}

func TestAgentLabelStaysWhereAnLVMVolumeGroupRemains(t *testing.T) {
	owns := keepAgentLabelWhereLVMVolumeGroupsRemain(map[string]bool{"with-lvg": true}, log.NewNop())
	for _, tc := range []struct {
		node, key, value string
		want             bool
	}{
		{"with-lvg", agentNodeLabel, "", false},
		{"without-lvg", agentNodeLabel, "", true},
		{"with-lvg", agentNodeLabel, "manual", false},
		{"with-lvg", "topology.sds-replicated-volume-csi/node", "with-lvg", true},
		{"with-lvg", "topology.kubernetes.io/zone", "a", false},
	} {
		if got := owns(tc.node, tc.key, tc.value); got != tc.want {
			t.Errorf("%s %s=%q: got %t, want %t", tc.node, tc.key, tc.value, got, tc.want)
		}
	}
}

func TestNodesWithLVMVolumeGroups(t *testing.T) {
	ctx := context.Background()
	lvg := func(name string, set func(obj map[string]interface{})) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{}}
		u.SetGroupVersionKind(lvmVolumeGroupListGVK.GroupVersion().WithKind("LVMVolumeGroup"))
		u.SetName(name)
		set(u.Object)
		return u
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(lvmVolumeGroupListGVK.GroupVersion().WithKind("LVMVolumeGroup"), meta.RESTScopeRoot)
	cl := fake.NewClientBuilder().WithRESTMapper(mapper).WithObjects(
		lvg("by-spec", func(o map[string]interface{}) {
			_ = unstructured.SetNestedField(o, "node-a", "spec", "local", "nodeName")
		}),
		lvg("by-status", func(o map[string]interface{}) {
			_ = unstructured.SetNestedSlice(o, []interface{}{map[string]interface{}{"name": "node-b"}}, "status", "nodes")
		}),
	).Build()

	got, err := nodesWithLVMVolumeGroups(ctx, cl)
	if err != nil {
		t.Fatalf("nodesWithLVMVolumeGroups: %v", err)
	}
	if want := map[string]bool{"node-a": true, "node-b": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// A cluster without the LVMVolumeGroup kind has none.
	none, err := nodesWithLVMVolumeGroups(ctx, fake.NewClientBuilder().Build())
	if err != nil || len(none) != 0 {
		t.Errorf("without the kind: got %v, %v; want none", none, err)
	}
}

// The hook as a whole keeps the agent label where an LVMVolumeGroup remains and
// removes the rest, so going back to the plain ownsNodeLabel is caught.
func TestRemoveNodeLabelsKeepsTheAgentLabelWhereAnLVMVolumeGroupRemains(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Node"), meta.RESTScopeRoot)
	mapper.Add(lvmVolumeGroupListGVK.GroupVersion().WithKind("LVMVolumeGroup"), meta.RESTScopeRoot)
	lvg := &unstructured.Unstructured{Object: map[string]interface{}{}}
	lvg.SetGroupVersionKind(lvmVolumeGroupListGVK.GroupVersion().WithKind("LVMVolumeGroup"))
	lvg.SetName("lvg-a")
	_ = unstructured.SetNestedField(lvg.Object, "with-lvg", "spec", "local", "nodeName")
	newNode := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{agentNodeLabel: "", "topology.sds-replicated-volume-csi/node": name}}}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithObjects(newNode("with-lvg"), newNode("without-lvg"), lvg).Build()

	if err := removeNodeLabels(ctx, cl, log.NewNop()); err != nil {
		t.Fatalf("removeNodeLabels: %v", err)
	}
	labels := func(name string) map[string]string {
		n := &corev1.Node{}
		if err := cl.Get(ctx, client.ObjectKey{Name: name}, n); err != nil {
			t.Fatalf("get node %s: %v", name, err)
		}
		return n.Labels
	}
	if _, ok := labels("with-lvg")[agentNodeLabel]; !ok {
		t.Errorf("node with-lvg lost %s while it hosts an LVMVolumeGroup", agentNodeLabel)
	}
	if _, ok := labels("with-lvg")["topology.sds-replicated-volume-csi/node"]; ok {
		t.Errorf("node with-lvg kept the CSI topology label")
	}
	if got := labels("without-lvg"); len(got) != 0 {
		t.Errorf("node without-lvg kept %v", got)
	}
}
