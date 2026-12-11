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

package drbdr_test

import (
	"context"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/agent/internal/controllers/drbdr"
	"github.com/deckhouse/sds-replicated-volume/images/agent/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/images/agent/internal/scheme"
	"github.com/deckhouse/sds-replicated-volume/images/agent/pkg/drbdutils"
	fakedrbdutils "github.com/deckhouse/sds-replicated-volume/images/agent/pkg/drbdutils/fake"
)

// Disk states the node reports for volume 0 of the resource.
const (
	diskUpToDate     = "UpToDate"
	diskInconsistent = "Inconsistent"
)

// drbdrCache is the informer cache in front of the API server: it keeps
// serving the DRBDResource as the API server last handed it over, until the
// test delivers the pending watch event with sync.
type drbdrCache struct {
	client.Client
	cached *v1alpha1.DRBDResource
}

func (c *drbdrCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	dr, ok := obj.(*v1alpha1.DRBDResource)
	if !ok || c.cached == nil || key.Name != c.cached.Name {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	c.cached.DeepCopyInto(dr)
	return nil
}

// sync delivers the watch events the cache was waiting for.
func (c *drbdrCache) sync(t *testing.T) {
	t.Helper()

	c.cached = apiDRBDR(t, c.Client)
}

func apiDRBDR(t *testing.T, api client.Client) *v1alpha1.DRBDResource {
	t.Helper()

	dr := &v1alpha1.DRBDResource{}
	if err := api.Get(t.Context(), client.ObjectKey{Name: testDRBDRName}, dr); err != nil {
		t.Fatalf("getting DRBDResource from the API server: %v", err)
	}
	return dr
}

// diskStatus is what drbdsetup status reports for the resource.
func diskStatus(diskState string, quorum bool) drbdutils.StatusResult {
	return drbdutils.StatusResult{{
		Name:   testDRBDResName,
		NodeID: 0,
		Role:   "Secondary",
		Devices: []drbdutils.Device{
			{Volume: 0, Minor: 1000, DiskState: diskState, Quorum: quorum, Size: 1048316},
		},
	}}
}

// secondaryShow is what drbdsetup show reports for the resource.
func secondaryShow() *drbdutils.ShowResource {
	return &drbdutils.ShowResource{
		Resource: testDRBDResName,
		Options: drbdutils.ShowOptions{
			AutoPromote:                false,
			Quorum:                     "off",
			QuorumMinimumRedundancy:    "off",
			OnNoQuorum:                 "suspend-io",
			OnNoDataAccessible:         "suspend-io",
			OnSuspendedPrimaryOutdated: "force-secondary",
		},
	}
}

// cacheLagFixture reconciles one DRBDResource through a cache that lags behind
// the API server for as long as a test keeps it from syncing.
type cacheLagFixture struct {
	t        *testing.T
	api      client.Client // the API server
	cache    *drbdrCache   // what the reconciler reads the DRBDResource from
	drbd     *drbdr.Caches
	fakeExec *fakedrbdutils.Exec
	rec      *drbdr.Reconciler
}

func newCacheLagFixture(t *testing.T) *cacheLagFixture {
	t.Helper()

	drbdutils.ResetNextDeviceMinor()
	drbdutils.FlantExtensionsSupported = false
	drbdr.OverrideDeviceSymlinkDir(t.TempDir() + "/")

	sch, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}

	api := fake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&v1alpha1.DRBDResource{}).
		WithIndex(&v1alpha1.DRBDResource{}, indexes.IndexFieldDRBDRByNodeName, func(obj client.Object) []string {
			dr, ok := obj.(*v1alpha1.DRBDResource)
			if !ok || dr.Spec.NodeName == "" {
				return nil
			}
			return []string{dr.Spec.NodeName}
		}).
		WithIndex(&snc.LVMVolumeGroup{}, indexes.IndexFieldLVGByNodeName, func(obj client.Object) []string {
			lvg, ok := obj.(*snc.LVMVolumeGroup)
			if !ok || len(lvg.Status.Nodes) == 0 {
				return nil
			}
			return []string{lvg.Status.Nodes[0].Name}
		}).
		WithIndex(&snc.LVMLogicalVolume{}, indexes.IndexFieldLLVByLVGName, func(obj client.Object) []string {
			llv, ok := obj.(*snc.LVMLogicalVolume)
			if !ok || llv.Spec.LVMVolumeGroupName == "" {
				return nil
			}
			return []string{llv.Spec.LVMVolumeGroupName}
		}).
		WithObjects(drbdrOnNode(testNodeName, v1alpha1.DRBDResourceStateUp), testNode(testNodeName)).
		Build()
	cache := &drbdrCache{Client: api}

	fakeExec := &fakedrbdutils.Exec{}
	fakeExec.Setup(t)

	drbdPortCache := drbdr.NewDRBDPortCache()
	drbdPortCache.BeginDump()
	drbdPortCache.EndDump()
	portRegistry := drbdr.NewPortRegistry(cache, testNodeName, drbdPortCache, 7000, 7999, 10*time.Minute)

	drbd := drbdr.NewCaches()
	drbd.SeedStatusAbsentForTest(testDRBDResName, testCustomDRBDName)

	return &cacheLagFixture{
		t:        t,
		api:      api,
		cache:    cache,
		drbd:     drbd,
		fakeExec: fakeExec,
		rec:      drbdr.NewReconciler(cache, testNodeName, portRegistry, drbd),
	}
}

// settle brings the resource up from scratch: finalizer, addresses and status
// are written, and the cache delivers all of it.
func (f *cacheLagFixture) settle() {
	f.t.Helper()

	// The first observe reads the status from the cache and misses on show;
	// the symlink ensure then makes the pass observe both from scratch.
	status := diskStatus(diskUpToDate, true)
	f.drbd.PopulateStatusForTest(status)
	f.fakeExec.ExpectCommands(showCmd(secondaryShow()), statusCmd(status), showCmd(secondaryShow()))

	if _, err := f.rec.Reconcile(f.t.Context(), drbdr.DRBDReconcileRequest{Name: testDRBDRName}); err != nil {
		f.t.Fatalf("settling the resource: %v", err)
	}
	f.cache.sync(f.t)
}

// reconcile runs one pass with the node reporting the given disk state.
func (f *cacheLagFixture) reconcile(diskState string, quorum bool) (reconcile.Result, error) {
	f.t.Helper()

	// The scanner refreshed the status cache after a drbd event, so the first
	// observe reads this state; the symlink ensure makes the pass re-read it.
	status := diskStatus(diskState, quorum)
	f.drbd.PopulateStatusForTest(status)
	f.fakeExec.ExpectCommands(statusCmd(status), showCmd(secondaryShow()))

	return f.rec.Reconcile(f.t.Context(), drbdr.DRBDReconcileRequest{Name: testDRBDRName})
}

// expectDiskState checks the status the API server holds.
func expectDiskState(t *testing.T, dr *v1alpha1.DRBDResource, diskState string, quorum bool) {
	t.Helper()

	if dr.Status.DiskState != v1alpha1.DiskState(diskState) {
		t.Errorf("status.diskState = %q, want %q", dr.Status.DiskState, diskState)
	}
	if dr.Status.Quorum == nil {
		t.Errorf("status.quorum = nil, want %v", quorum)
	} else if *dr.Status.Quorum != quorum {
		t.Errorf("status.quorum = %v, want %v", *dr.Status.Quorum, quorum)
	}
}

func TestReconciler_ReportsStatusReturnedToCachedValueBehindCacheLag(t *testing.T) {
	f := newCacheLagFixture(t)
	f.settle()

	// The node loses quorum: the degraded state is written, but the informer
	// has not delivered that write when...
	if _, err := f.reconcile(diskInconsistent, false); err != nil {
		t.Fatalf("reconcile with quorum lost: %v", err)
	}
	expectDiskState(t, apiDRBDR(t, f.api), diskInconsistent, false)

	// ... quorum is back. The cache still holds the settled object, whose
	// status is exactly what there is to report now, so comparing against it
	// finds nothing to write. The pending event of the degraded write is a
	// pure status update: the predicates drop it, and this pass is the last
	// one the resource gets.
	if _, err := f.reconcile(diskUpToDate, true); err != nil {
		t.Fatalf("reconcile with quorum back: %v", err)
	}
	expectDiskState(t, apiDRBDR(t, f.api), diskUpToDate, true)

	// With the cache caught up a steady resource is left alone.
	f.cache.sync(t)
	before := apiDRBDR(t, f.api)
	if _, err := f.reconcile(diskUpToDate, true); err != nil {
		t.Fatalf("reconcile with the cache in sync: %v", err)
	}
	if after := apiDRBDR(t, f.api); after.ResourceVersion != before.ResourceVersion {
		t.Errorf("reconcile wrote the unchanged status: resourceVersion %s, want %s",
			after.ResourceVersion, before.ResourceVersion)
	}
}

func TestReconciler_ReportsStatusBehindCacheLagWithoutOverwritingANewerObject(t *testing.T) {
	f := newCacheLagFixture(t)
	f.settle()

	if _, err := f.reconcile(diskInconsistent, false); err != nil {
		t.Fatalf("reconcile with quorum lost: %v", err)
	}

	// Someone else writes the resource before the informer delivers our status.
	foreign := apiDRBDR(t, f.api)
	foreign.Status.DeviceUUID = "00000000000000AB"
	if err := f.api.Status().Update(t.Context(), foreign); err != nil {
		t.Fatalf("writing the resource as someone else: %v", err)
	}

	// The cache is still behind, so the pass works from our own last write.
	// That write is older than the object at the API server: the patch
	// conflicts and the reconcile requeues instead of overwriting.
	result, err := f.reconcile(diskUpToDate, true)
	if err != nil {
		t.Fatalf("reconcile behind a foreign write: %v", err)
	}
	// The reconciler reports the conflict through flow.ToCtrl as the deprecated Requeue intent.
	want := reconcile.Result{Requeue: true} //nolint:staticcheck // SA1019: it is the intent the production code returns on a conflict
	if result != want {
		t.Errorf("reconcile result %+v, want %+v on the conflict", result, want)
	}
	held := apiDRBDR(t, f.api)
	expectDiskState(t, held, diskInconsistent, false)
	if held.Status.DeviceUUID != "00000000000000AB" {
		t.Errorf("status.deviceUUID = %q, want the foreign write kept", held.Status.DeviceUUID)
	}

	// Once the cache has the foreign write, the current state is published on top of it.
	f.cache.sync(t)
	if _, err := f.reconcile(diskUpToDate, true); err != nil {
		t.Fatalf("reconcile with the cache in sync: %v", err)
	}
	recovered := apiDRBDR(t, f.api)
	expectDiskState(t, recovered, diskUpToDate, true)
	if recovered.Status.DeviceUUID != "00000000000000AB" {
		t.Errorf("status.deviceUUID = %q, want the foreign write kept", recovered.Status.DeviceUUID)
	}
}
