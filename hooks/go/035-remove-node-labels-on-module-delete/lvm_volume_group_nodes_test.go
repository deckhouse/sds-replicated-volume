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
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestNodesWithLVMVolumeGroupsListErrors(t *testing.T) {
	lvgResource := schema.GroupResource{Group: "storage.deckhouse.io", Resource: "lvmvolumegroups"}
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "the kind is not served", err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "storage.deckhouse.io", Kind: "LVMVolumeGroup"}}},
		{name: "the resource is not found", err: apierrors.NewNotFound(lvgResource, "")},
		{name: "listing is forbidden", err: apierrors.NewForbidden(lvgResource, "", nil), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return tc.err },
			}).Build()
			got, err := nodesWithLVMVolumeGroups(context.Background(), cl)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %v, want an error: the labels must not be removed blind", got)
				}
				return
			}
			if err != nil || len(got) != 0 {
				t.Errorf("got %v, %v; want no nodes and no error", got, err)
			}
		})
	}
}
