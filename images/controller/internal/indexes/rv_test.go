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

package indexes_test

import (
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
)

func TestRVByEvictionMoveNodeName(t *testing.T) {
	g := NewWithT(t)
	rv := &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "rv-a"},
		Status: v1alpha1.ReplicatedVolumeStatus{EvictionMoves: []v1alpha1.ReplicatedVolumeEvictionMove{
			{ReplicaName: "a", NodeName: "node-2"}, {ReplicaName: "b", NodeName: "node-1"},
			{ReplicaName: "c", NodeName: "node-2"}, {ReplicaName: "d"},
		}}}
	g.Expect(indexes.ExtractRVEvictionMoveNodeNames(rv)).To(Equal([]string{"node-1", "node-2"}))
	g.Expect(indexes.ExtractRVEvictionMoveNodeNames(&v1alpha1.ReplicatedVolume{})).To(BeEmpty())
	g.Expect(indexes.ExtractRVEvictionMoveNodeNames(&v1alpha1.ReplicatedStoragePool{})).To(BeEmpty())
	scheme := runtime.NewScheme()
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	cl := testhelpers.WithRVByEvictionMoveNodeNameIndex(fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(rv, &v1alpha1.ReplicatedVolume{ObjectMeta: metav1.ObjectMeta{Name: "unmarked"}}).
		WithStatusSubresource(&v1alpha1.ReplicatedVolume{})).Build()
	var list v1alpha1.ReplicatedVolumeList
	g.Expect(cl.List(t.Context(), &list, client.MatchingFields{indexes.IndexFieldRVByEvictionMoveNodeName: "node-2"})).To(Succeed())
	g.Expect(list.Items).To(HaveLen(1))
	g.Expect(list.Items[0].Name).To(Equal("rv-a"))
	rv.Status.EvictionMoves = nil
	g.Expect(cl.Status().Update(t.Context(), rv)).To(Succeed())
	g.Expect(cl.List(t.Context(), &list, client.MatchingFields{indexes.IndexFieldRVByEvictionMoveNodeName: "node-2"})).To(Succeed())
	g.Expect(list.Items).To(BeEmpty())
}
