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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestServed(t *testing.T) {
	tests := []struct {
		name  string
		items []*metav1.APIResourceList
		want  bool
	}{
		{name: "legacy", want: false},
		{
			name: "module v2",
			items: []*metav1.APIResourceList{{
				GroupVersion: "deckhouse.io/v1beta1",
				APIResources: []metav1.APIResource{{Name: "modules"}},
			}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakediscovery.FakeDiscovery{
				Fake: &k8stesting.Fake{Resources: tt.items},
			}
			got, err := Served(client)
			if err != nil {
				t.Fatalf("Served() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("Served() = %v, want %v", got, tt.want)
			}
		})
	}
}
