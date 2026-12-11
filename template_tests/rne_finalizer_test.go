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
	"testing"
)

func TestControllerCanCancelNodeEviction(t *testing.T) {
	for _, tc := range renders() {
		t.Run(tc.name, func(t *testing.T) {
			role := find(t, render(t, tc.version, tc.migration), controllerRole)
			assertVerbs(t, role, "replicatednodeevictions", []string{"get", "list", "watch", "patch"})
			if slices.Contains(granted(role, "replicatednodeevictions"), "update") {
				t.Error("node eviction finalizers only need patch, not update")
			}
			assertVerbs(t, role, "replicatedvolumes/status", []string{"patch"})
			assertVerbs(t, role, "replicatedstoragepools", readVerbs)
		})
	}
}

func TestControllerCannotDeleteNodes(t *testing.T) {
	for _, tc := range renders() {
		t.Run(tc.name, func(t *testing.T) {
			role := find(t, render(t, tc.version, tc.migration), controllerRole)
			rules, ok := role["rules"].([]any)
			if !ok || len(rules) == 0 {
				t.Fatal("controller ClusterRole has no rules")
			}
			for _, r := range rules {
				rule := r.(object)
				groups, _ := rule["apiGroups"].([]any)
				resources, _ := rule["resources"].([]any)
				if (!slices.Contains(groups, any("")) && !slices.Contains(groups, any("*"))) ||
					(!slices.Contains(resources, any("nodes")) && !slices.Contains(resources, any("*"))) {
					continue
				}
				verbs, _ := rule["verbs"].([]any)
				for _, forbidden := range []string{"delete", "deletecollection", "*"} {
					if slices.Contains(verbs, any(forbidden)) {
						t.Errorf("controller must not grant %s on core nodes: %v", forbidden, rule)
					}
				}
			}
			assertVerbs(t, role, "lvmlogicalvolumes", readVerbs)
		})
	}
}
