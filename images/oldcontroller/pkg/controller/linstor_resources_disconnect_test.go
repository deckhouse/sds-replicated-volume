/*
Copyright 2025 Flant JSC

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

package controller

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"

	lapi "github.com/LINBIT/golinstor/client"
	"github.com/deckhouse/sds-common-lib/logger"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReconcileParamsStopsOnDisconnectAndRetriesNextCycle(t *testing.T) {
	var requests int
	disconnected := true
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if disconnected {
			return nil, syscall.ECONNREFUSED
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	lc, scs, rds, rgs, pvs := reconcileDisconnectFixture(t, transport)
	err := ReconcileParams(context.Background(), logger.NewNop(), nil, lc, scs, rds, rgs, pvs)
	if !errors.Is(err, syscall.ECONNREFUSED) || requests != 1 {
		t.Fatalf("expected one failed request and connection error, got requests=%d error=%v", requests, err)
	}
	disconnected = false
	requests = 0
	err = ReconcileParams(context.Background(), logger.NewNop(), nil, lc, scs, rds, rgs, pvs)
	if err != nil || requests != len(pvs) {
		t.Fatalf("expected next cycle to process all PVs, got requests=%d error=%v", requests, err)
	}
}

func TestReconcileParamsContinuesAfterResourceSpecificError(t *testing.T) {
	var requests int
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`[{"ret_code":1,"message":"invalid resource"}]`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	lc, scs, rds, rgs, pvs := reconcileDisconnectFixture(t, transport)
	err := ReconcileParams(context.Background(), logger.NewNop(), nil, lc, scs, rds, rgs, pvs)
	if err != nil || requests != len(pvs) {
		t.Fatalf("expected later PVs to be processed, got requests=%d error=%v", requests, err)
	}
}

func reconcileDisconnectFixture(t *testing.T, transport http.RoundTripper) (*lapi.Client, map[string]storage.StorageClass, map[string]lapi.ResourceDefinitionWithVolumeDefinition, map[string]lapi.ResourceGroup, []*core.PersistentVolume) {
	t.Helper()
	base, err := url.Parse("http://linstor.invalid")
	if err != nil {
		t.Fatal(err)
	}
	lc, err := lapi.NewClient(lapi.BaseURL(base), lapi.HTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	scs := map[string]storage.StorageClass{"sc": {Provisioner: ReplicatedCSIProvisioner, Parameters: map[string]string{placementCountSCKey: "2"}}}
	rgs := map[string]lapi.ResourceGroup{"rg": {Name: "rg", SelectFilter: lapi.AutoSelectFilter{PlaceCount: 2}}}
	rds := map[string]lapi.ResourceDefinitionWithVolumeDefinition{}
	var pvs []*core.PersistentVolume
	for _, name := range []string{"pv-one", "pv-two", "pv-three"} {
		rds[name] = lapi.ResourceDefinitionWithVolumeDefinition{ResourceDefinition: lapi.ResourceDefinition{Name: name, ResourceGroupName: "rg"}}
		pvs = append(pvs, &core.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}, Spec: core.PersistentVolumeSpec{StorageClassName: "sc"}})
	}
	return lc, scs, rds, rgs, pvs
}
