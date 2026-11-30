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

package driver //nolint:revive

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-common-lib/monitoring"
	"github.com/deckhouse/sds-common-lib/monitoring/csimetrics"
	"github.com/deckhouse/sds-replicated-volume/images/csi-driver/internal/metricsauth"
)

type reviews struct {
	mu   sync.Mutex
	sars []authorizationv1.SubjectAccessReviewSpec
}

func fakeReviews(r *reviews) *fake.Clientset {
	cs := fake.NewClientset()
	cs.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		tr := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		tr.Status = authenticationv1.TokenReviewStatus{
			Authenticated: tr.Spec.Token == "prometheus" || tr.Spec.Token == "other",
			User:          authenticationv1.UserInfo{Username: "system:serviceaccount:d8-monitoring:" + tr.Spec.Token},
		}
		return true, tr, nil
	})
	cs.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		r.mu.Lock()
		r.sars = append(r.sars, sar.Spec)
		r.mu.Unlock()
		sar.Status.Allowed = sar.Spec.User == "system:serviceaccount:d8-monitoring:prometheus"
		return true, sar, nil
	})
	return cs
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestServeEndpoints_AuthorizesMetricsOverHTTPS(t *testing.T) {
	log, err := logger.NewLogger(logger.InfoLevel)
	if err != nil {
		t.Fatal(err)
	}
	storage := monitoring.NewStorage()
	rec, err := csimetrics.New(storage, metricsPrefix)
	if err != nil {
		t.Fatal(err)
	}
	r := &reviews{}
	target := metricsauth.Target{Namespace: "d8-sds-replicated-volume", Resource: "daemonsets", Name: "csi-node"}
	auth, err := metricsauth.New(fakeReviews(r), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr := freeAddress(t)
	d := &Driver{log: log, metrics: rec, metricsStorage: storage, metricsBindAddress: addr, ready: true}
	d.AuthorizeMetrics(auth)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.serveEndpoints(ctx, addr) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serveEndpoints: %v", err)
		}
	}()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec
	}
	get := func(scheme, path, token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, scheme+"://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		var resp *http.Response
		deadline := time.Now().Add(5 * time.Second)
		for {
			resp, err = client.Do(req)
			var opErr *net.OpError
			if err == nil || !errors.As(err, &opErr) || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if code, _ := get("https", "/metrics", ""); code != http.StatusUnauthorized {
		t.Fatalf("/metrics without a token: got %d, want 401", code)
	}
	if code, _ := get("https", "/metrics", "other"); code != http.StatusForbidden {
		t.Fatalf("/metrics with a token without access: got %d, want 403", code)
	}
	code, body := get("https", "/metrics", "prometheus")
	if code != http.StatusOK || !strings.Contains(body, "# TYPE ") {
		t.Fatalf("/metrics with access: got %d and no exposition in %q", code, body)
	}
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		if code, _ := get("https", p, "prometheus"); code != http.StatusNotFound {
			t.Fatalf("%s: got %d, want 404", p, code)
		}
	}
	if code, _ := get("http", "/metrics", ""); code != http.StatusBadRequest {
		t.Fatalf("plain HTTP: got %d, want 400", code)
	}

	want := authorizationv1.ResourceAttributes{
		Namespace:   "d8-sds-replicated-volume",
		Verb:        "get",
		Group:       "apps",
		Version:     "v1",
		Resource:    "daemonsets",
		Subresource: "prometheus-metrics",
		Name:        "csi-node",
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sars) == 0 {
		t.Fatal("no subject access review was made")
	}
	for _, sar := range r.sars {
		if sar.ResourceAttributes == nil || *sar.ResourceAttributes != want {
			t.Fatalf("resource attributes = %+v, want %+v", sar.ResourceAttributes, want)
		}
	}
}
