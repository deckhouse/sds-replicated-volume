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

// Package cachelag compensates a reconciler for the lag of its informer cache
// behind the writes of that very reconciler.
//
// A reconciler that decides whether to write a status by comparing the
// desired status with the object read from the informer cache skips the write
// when the observed state returns to the cached value before the cache has
// delivered the previous write: the desired and the cached status are equal,
// while the API server holds something else. The watch event of that earlier
// write is a pure status update, which such controllers usually drop, so it
// does not trigger a reconcile either, and the status stays stale until
// something else changes the object.
//
// Tracker closes the gap. It remembers the newest object state the API server
// returned to this process, and the reconcile works from that state whenever
// it is newer than what the cache hands out.
package cachelag

import (
	"strconv"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Object is a client.Object whose DeepCopy keeps the concrete type.
type Object[O any] interface {
	client.Object
	DeepCopy() O
}

// Tracker remembers, per object, the newest state the API server returned to
// this process for it. The zero value is ready to use.
type Tracker[O Object[O]] struct {
	mu      sync.Mutex
	entries map[client.ObjectKey]O
}

// Latest returns the newest state of obj known to this process: the state
// recorded by Remember when it is newer than obj, otherwise obj itself.
//
// The recorded state is dropped as soon as obj has caught up with it, so the
// tracker only holds objects whose write the cache is yet to deliver.
func (t *Tracker[O]) Latest(obj O) O {
	key := client.ObjectKeyFromObject(obj)

	t.mu.Lock()
	defer t.mu.Unlock()

	known, ok := t.entries[key]
	if !ok {
		return obj
	}
	// The cache has caught up, or this is a new object under the same name:
	// either way there is nothing left to compensate for.
	if known.GetUID() != obj.GetUID() || !newerResourceVersion(known.GetResourceVersion(), obj.GetResourceVersion()) {
		delete(t.entries, key)
		return obj
	}

	return known.DeepCopy()
}

// Remember records the state of obj as the API server returned it after a
// successful write. A newer state recorded earlier is kept.
func (t *Tracker[O]) Remember(obj O) {
	key := client.ObjectKeyFromObject(obj)

	t.mu.Lock()
	defer t.mu.Unlock()

	if known, ok := t.entries[key]; ok && known.GetUID() == obj.GetUID() &&
		newerResourceVersion(known.GetResourceVersion(), obj.GetResourceVersion()) {
		return
	}
	if t.entries == nil {
		t.entries = make(map[client.ObjectKey]O)
	}
	t.entries[key] = obj.DeepCopy()
}

// Forget drops the state recorded for key. Call it once the object is gone:
// a deleted object never catches up, so its state would stay for good.
func (t *Tracker[O]) Forget(key client.ObjectKey) {
	t.mu.Lock()
	defer t.mu.Unlock()

	delete(t.entries, key)
}

// newerResourceVersion reports whether a is a later resourceVersion than b.
// Resource versions of etcd-backed objects are decimal integers; anything
// that does not parse as one counts as not newer.
func newerResourceVersion(a, b string) bool {
	ai, aErr := strconv.ParseUint(a, 10, 64)
	bi, bErr := strconv.ParseUint(b, 10, 64)
	return aErr == nil && bErr == nil && ai > bi
}
