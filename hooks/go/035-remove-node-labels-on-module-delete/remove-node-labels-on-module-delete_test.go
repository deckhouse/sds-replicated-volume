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

import "testing"

func TestOwnsNodeLabel(t *testing.T) {
	const prefix = "storage.deckhouse.io/sds-replicated-volume-"
	for _, tc := range []struct {
		key, value string
		want       bool
	}{
		{prefix + "node", "", true},
		{prefix + "node", "manual", false},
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
