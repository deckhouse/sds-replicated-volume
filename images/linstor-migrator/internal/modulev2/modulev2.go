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

package modulev2

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Served reports whether the API server exposes Module v1beta1. A missing
// group-version is the expected legacy-mode result; other errors are returned
// so callers can retry transient discovery failures.
func Served(discoveryClient discovery.DiscoveryInterface) (bool, error) {
	resources, err := discoveryClient.ServerResourcesForGroupVersion("deckhouse.io/v1beta1")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("discovering Module v1beta1: %w", err)
	}
	for _, resource := range resources.APIResources {
		if resource.Name == "modules" {
			return true, nil
		}
	}
	return false, nil
}

func ReadNewControlPlane(ctx context.Context, reader client.Reader, moduleV2 bool, moduleName string) (bool, error) {
	apiVersion, kind := "deckhouse.io/v1alpha1", "ModuleConfig"
	if moduleV2 {
		apiVersion, kind = "deckhouse.io/v1beta1", "Module"
	}
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(apiVersion)
	object.SetKind(kind)
	if err := reader.Get(ctx, client.ObjectKey{Name: moduleName}, object); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("getting %s %q: %w", kind, moduleName, err)
	}
	value, found, err := unstructured.NestedBool(object.Object, "spec", "settings", "newControlPlane")
	if err != nil {
		return false, fmt.Errorf("reading %s %q newControlPlane: %w", kind, moduleName, err)
	}
	return found && value, nil
}
