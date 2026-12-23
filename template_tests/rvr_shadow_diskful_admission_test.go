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

package templatetests

import (
	"context"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/deckhouse/sds-common-lib/crdtest"
)

func TestRVRShadowDiskfulAdmission(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"../crds/newcontrolplane"}, KubernetesVersion: "1.31.x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	admin := kubernetes.NewForConfigOrDie(env.Config)
	const sa = "system:serviceaccount:" + namespace + ":"
	const controller = sa + "controller"
	const user = "ordinary-user"
	others := []string{
		user, sa + "agent", sa + "control-plane-migrator",
		"system:serviceaccount:other:controller", "system:serviceaccount:d8-system:deckhouse",
	}
	// Give every identity the same RBAC permissions so only admission can distinguish them.
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "rvr-admission-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
	}
	for _, name := range append([]string{controller}, others...) {
		binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: "User", Name: name})
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	as := func(name string) dynamic.ResourceInterface {
		cfg := rest.CopyConfig(env.Config)
		cfg.Impersonate.UserName = name
		return dynamic.NewForConfigOrDie(cfg).Resource(schema.GroupVersionResource{
			Group: "storage.deckhouse.io", Version: "v1alpha1", Resource: "replicatedvolumereplicas",
		})
	}
	replica := func(name, typ string) *unstructured.Unstructured {
		spec := map[string]any{"replicatedVolumeName": "vol", "type": typ, "nodeName": "node"}
		if typ == "Diskful" {
			spec["lvmVolumeGroupName"] = "vg"
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "storage.deckhouse.io/v1alpha1", "kind": "ReplicatedVolumeReplica",
			"metadata": map[string]any{"name": name}, "spec": spec,
		}}
	}
	// Simulate an upgrade with an existing shadow and no controller running.
	client := as(user)
	// No policy exists yet, so Forbidden means the authorizer has not seen the new binding.
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := client.Create(ctx, replica("vol-0", "ShadowDiskful"), metav1.CreateOptions{})
		if apierrors.IsForbidden(err) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		t.Fatalf("creating a shadow replica before the policy: %v", err)
	}
	policy, policyBinding := renderAdmissionPolicy(t, "templates/rvr-shadow-diskful-policy.yaml")
	admission := admin.AdmissionregistrationV1()
	if _, err := admission.ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admission.ValidatingAdmissionPolicyBindings().Create(ctx, policyBinding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	denied := func(err error) bool {
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), policy.Name) && strings.Contains(err.Error(), "Only the sds-replicated-volume controller")
	}
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := client.Create(ctx, replica("vol-1", "ShadowDiskful"), dryRun)
		if denied(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		t.Fatalf("waiting for policy enforcement: %v", err)
	}

	for _, typ := range []string{"Diskful", "Access", "TieBreaker"} {
		if _, err := as(sa+"control-plane-migrator").Create(ctx, replica("vol-1", typ), dryRun); err != nil {
			t.Fatalf("migration CREATE %s: %v", typ, err)
		}
	}
	if _, err := client.Create(ctx, replica("vol-1", "Diskful"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	retype := []byte(`{"spec":{"type":"ShadowDiskful","lvmVolumeGroupName":null}}`)
	for _, name := range others {
		c := as(name)
		if _, err := c.Create(ctx, replica("vol-2", "ShadowDiskful"), dryRun); !denied(err) {
			t.Errorf("%s CREATE without LVG: expected policy denial, got %v", name, err)
		}
		if _, err := c.Patch(ctx, "vol-1", types.MergePatchType, retype, metav1.PatchOptions{}); !denied(err) {
			t.Fatalf("%s retype removing LVG: expected policy denial, got %v", name, err)
		}
	}
	ctrl := as(controller)
	withLVG := replica("vol-2", "ShadowDiskful")
	if err := unstructured.SetNestedField(withLVG.Object, "vg", "spec", "lvmVolumeGroupName"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Create(ctx, withLVG, dryRun); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "lvmVolumeGroupName can only be set for Diskful") {
		t.Fatalf("expected CRD to reject ShadowDiskful with LVG even for controller, got %v", err)
	}
	if _, err := ctrl.Create(ctx, replica("vol-2", "ShadowDiskful"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("controller CREATE: %v", err)
	}
	if _, err := ctrl.Patch(ctx, "vol-1", types.MergePatchType, retype, metav1.PatchOptions{}); err != nil {
		t.Fatalf("controller retype: %v", err)
	}
	if _, err := client.Patch(ctx, "vol-1", types.MergePatchType, []byte(`{"spec":{"type":"Access"}}`), metav1.PatchOptions{}); err != nil {
		t.Fatalf("leaving ShadowDiskful: %v", err)
	}
	metadata := []byte(`{"metadata":{"annotations":{"example.org/note":"ok"},"finalizers":["example.org/cleanup"]}}`)
	if _, err := client.Patch(ctx, "vol-0", types.MergePatchType, metadata, metav1.PatchOptions{}); err != nil {
		t.Fatalf("annotation and finalizer on existing shadow: %v", err)
	}
	if err := client.Delete(ctx, "vol-0", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := client.Patch(ctx, "vol-0", types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{}); err != nil {
		t.Fatalf("remove finalizer during deletion: %v", err)
	}
}
