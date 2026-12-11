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
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

func TestStorageClassPolicyInBothControlPlanes(t *testing.T) {
	for _, newControlPlane := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "new"}[newControlPlane], func(t *testing.T) {
			c, err := loader.LoadDir("..")
			if err != nil {
				t.Fatal(err)
			}
			c.Templates = slices.DeleteFunc(c.Templates, func(file *chart.File) bool {
				return file.Name != "templates/storageclass-policy.yaml" && !strings.HasPrefix(file.Name, "templates/_")
			})
			values := object{
				"global": object{"deckhouseVersion": "1.74.0"},
				"sdsReplicatedVolume": object{
					"internal": object{"newControlPlane": newControlPlane},
				},
			}
			renderValues, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{
				Name: c.Name(), Namespace: namespace, IsInstall: true,
			}, chartutil.DefaultCapabilities)
			if err != nil {
				t.Fatal(err)
			}
			files, err := engine.Render(c, renderValues)
			if err != nil {
				t.Fatal(err)
			}
			var policy, binding bool
			for _, manifest := range releaseutil.SplitManifests(files[c.Name()+"/templates/storageclass-policy.yaml"]) {
				var obj object
				if err := yaml.Unmarshal([]byte(manifest), &obj); err != nil {
					t.Fatal(err)
				}
				switch obj["kind"] {
				case "ValidatingAdmissionPolicy":
					policy = true
					if name(obj) != "d8-sds-replicated-volume-storage-class-guard" {
						t.Errorf("unexpected policy name: %s", name(obj))
					}
					conditions, _ := field(obj, "spec", "matchConditions").([]any)
					if len(conditions) != 2 {
						t.Errorf("match conditions: %v", conditions)
					}
				case "ValidatingAdmissionPolicyBinding":
					binding = true
					if field(obj, "spec", "policyName") != "d8-sds-replicated-volume-storage-class-guard" {
						t.Errorf("binding references %v", field(obj, "spec", "policyName"))
					}
				}
			}
			if !policy || !binding {
				t.Fatalf("policy rendered: %t, binding rendered: %t", policy, binding)
			}
		})
	}
}
