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

package cachelag_test

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-replicated-volume/lib/go/common/kubutils/cachelag"
)

// The tracker only looks at metadata, so metadata is all the test object has.
type object = metav1.PartialObjectMetadata

func newObject(name string, uid types.UID, resourceVersion string) *object {
	return &object{ObjectMeta: metav1.ObjectMeta{
		Name:            name,
		UID:             uid,
		ResourceVersion: resourceVersion,
	}}
}

func TestTracker_LatestWithoutRecord(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	obj := newObject("obj", "uid-1", "999")

	if got := tr.Latest(obj); got != obj {
		t.Error("Latest() returned another object, want the given one when nothing is recorded")
	}
}

func TestTracker_LatestBehindCache(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	written := newObject("obj", "uid-1", "1000")
	tr.Remember(written)
	cached := newObject("obj", "uid-1", "999")

	got := tr.Latest(cached)
	if got.GetResourceVersion() != "1000" {
		t.Fatalf("Latest() resourceVersion = %q, want the recorded 1000", got.GetResourceVersion())
	}
	if got == cached {
		t.Error("Latest() returned the cached object, want the recorded one")
	}

	// The caller owns what it got: editing it must not reach the record.
	got.SetResourceVersion("1")
	got.SetLabels(map[string]string{"edited": "true"})
	if again := tr.Latest(cached); again.GetResourceVersion() != "1000" || len(again.GetLabels()) != 0 {
		t.Errorf("Latest() after editing its result = %q %v, want an untouched copy of the record",
			again.GetResourceVersion(), again.GetLabels())
	}
}

func TestTracker_RecordDroppedOnceCaughtUp(t *testing.T) {
	tests := []struct {
		name string
		// state the cache hands to Latest after the write was recorded
		cachedUID types.UID
		cachedRV  string
	}{
		{name: "cache delivered the write", cachedUID: "uid-1", cachedRV: "1000"},
		{name: "cache is ahead of the write", cachedUID: "uid-1", cachedRV: "1001"},
		{name: "new object under the same name", cachedUID: "uid-2", cachedRV: "5"},
		{name: "resourceVersion is not a number", cachedUID: "uid-1", cachedRV: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &cachelag.Tracker[*object]{}
			tr.Remember(newObject("obj", "uid-1", "1000"))
			cached := newObject("obj", tt.cachedUID, tt.cachedRV)

			if got := tr.Latest(cached); got != cached {
				t.Fatal("Latest() returned a recorded object, want the given one")
			}

			// The record is gone: a cache that is behind does not resurrect it.
			behind := newObject("obj", "uid-1", "999")
			if got := tr.Latest(behind); got != behind {
				t.Error("Latest() returned a recorded object after the record should have been dropped")
			}
		})
	}
}

func TestTracker_RecordsArePerObject(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	tr.Remember(newObject("a", "uid-1", "1000"))

	if got := tr.Latest(newObject("a", "uid-1", "999")); got.GetResourceVersion() != "1000" {
		t.Error("Latest(a) lost the record of a")
	}
	if got := tr.Latest(newObject("b", "uid-2", "999")); got.GetName() != "b" || got.GetResourceVersion() != "999" {
		t.Errorf("Latest(b) = %s/%s, want the given object: b has no record", got.GetName(), got.GetResourceVersion())
	}
}

func TestTracker_RememberKeepsNewerState(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	tr.Remember(newObject("obj", "uid-1", "1000"))
	tr.Remember(newObject("obj", "uid-1", "999"))

	if got := tr.Latest(newObject("obj", "uid-1", "998")); got.GetResourceVersion() != "1000" {
		t.Errorf("Latest() resourceVersion = %q, want 1000: an older state must not replace the record", got.GetResourceVersion())
	}
}

func TestTracker_RememberReplacesOtherIncarnation(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	tr.Remember(newObject("obj", "uid-1", "1000"))
	tr.Remember(newObject("obj", "uid-2", "7"))

	if got := tr.Latest(newObject("obj", "uid-2", "6")); got.GetUID() != "uid-2" || got.GetResourceVersion() != "7" {
		t.Errorf("Latest() = uid %s/%s, want uid-2/7: a new object starts with a clean record", got.GetUID(), got.GetResourceVersion())
	}
}

func TestTracker_Forget(t *testing.T) {
	tr := &cachelag.Tracker[*object]{}
	tr.Remember(newObject("obj", "uid-1", "1000"))
	tr.Forget(client.ObjectKey{Name: "obj"})

	cached := newObject("obj", "uid-1", "999")
	if got := tr.Latest(cached); got != cached {
		t.Error("Latest() returned a recorded object after Forget, want the given one")
	}
}
