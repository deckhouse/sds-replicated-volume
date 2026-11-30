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

package metricsauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var target = Target{Namespace: "d8-sds-replicated-volume", DaemonSet: "agent"}

type fixture struct {
	cs      *fake.Clientset
	allowed bool
	sars    []authorizationv1.SubjectAccessReviewSpec
}

func newFixture(allowed bool) *fixture {
	f := &fixture{cs: fake.NewClientset(), allowed: allowed}
	f.cs.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		tr := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		tr.Status = authenticationv1.TokenReviewStatus{
			Authenticated: tr.Spec.Token == "good",
			User:          authenticationv1.UserInfo{Username: "system:serviceaccount:d8-monitoring:prometheus"},
		}
		return true, tr, nil
	})
	f.cs.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		f.sars = append(f.sars, sar.Spec)
		sar.Status.Allowed = f.allowed
		return true, sar, nil
	})
	return f
}

func serve(t *testing.T, f *fixture, path, header string) int {
	t.Helper()
	h, err := NewFilter(f.cs, target)(logr.Discard(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestRejectsRequestWithoutToken(t *testing.T) {
	if code := serve(t, newFixture(true), "/metrics", ""); code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", code)
	}
}

func TestRejectsCallerWithoutAccess(t *testing.T) {
	if code := serve(t, newFixture(false), "/metrics", "Bearer good"); code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", code)
	}
}

func TestAllowsCallerWithAccessToTheDaemonSetMetrics(t *testing.T) {
	f := newFixture(true)
	for _, path := range []string{"/metrics", "/"} {
		if code := serve(t, f, path, "Bearer good"); code != http.StatusOK {
			t.Fatalf("%s: code = %d, want 200", path, code)
		}
	}
	want := authorizationv1.ResourceAttributes{
		Namespace:   "d8-sds-replicated-volume",
		Verb:        "get",
		Group:       "apps",
		Version:     "v1",
		Resource:    "daemonsets",
		Subresource: "prometheus-metrics",
		Name:        "agent",
	}
	if len(f.sars) == 0 || f.sars[0].ResourceAttributes == nil || *f.sars[0].ResourceAttributes != want {
		t.Fatalf("subject access reviews = %+v, want %+v", f.sars, want)
	}
	if f.sars[0].User != "system:serviceaccount:d8-monitoring:prometheus" {
		t.Fatalf("user = %q", f.sars[0].User)
	}
}

func TestApplyKeepsOptionsWithoutTarget(t *testing.T) {
	opts := Apply(server.Options{BindAddress: "127.0.0.1:4270"}, Target{Namespace: "d8-sds-replicated-volume"})
	if opts.SecureServing || opts.FilterProvider != nil || opts.BindAddress != "127.0.0.1:4270" {
		t.Fatalf("options changed without a full target: %+v", opts)
	}
}

func TestApplyTurnsOnAuthorizedHTTPS(t *testing.T) {
	t.Setenv(NamespaceEnvName, "d8-sds-replicated-volume")
	t.Setenv(DaemonSetEnvName, "agent")
	opts := Apply(server.Options{BindAddress: "10.0.0.1:4215"}, TargetFromEnv())
	if !opts.SecureServing || opts.FilterProvider == nil || opts.BindAddress != "10.0.0.1:4215" {
		t.Fatalf("authorized HTTPS not configured: %+v", opts)
	}
}
