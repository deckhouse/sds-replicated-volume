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
	"log/slog"
	"net/http"
	"os"
	"sync"

	kuberbacauth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
	"github.com/go-logr/logr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	NamespaceEnvName = "METRICS_AUTHORIZATION_NAMESPACE"
	DaemonSetEnvName = "METRICS_AUTHORIZATION_DAEMONSET"
)

type Target struct {
	Namespace string
	DaemonSet string
}

func TargetFromEnv() Target {
	return Target{Namespace: os.Getenv(NamespaceEnvName), DaemonSet: os.Getenv(DaemonSetEnvName)}
}

func (t Target) Enabled() bool {
	return t.Namespace != "" && t.DaemonSet != ""
}

func (t Target) config() kuberbacauth.Config {
	return kuberbacauth.Config{Rules: []kuberbacauth.Rule{{
		Path: "/",
		ResourceAttributes: kuberbacauth.ResourceAttributes{
			Namespace:   t.Namespace,
			APIGroup:    "apps",
			APIVersion:  "v1",
			Resource:    "daemonsets",
			Subresource: "prometheus-metrics",
			Name:        t.DaemonSet,
		},
	}}}
}

func Apply(opts server.Options, target Target) server.Options {
	if !target.Enabled() {
		return opts
	}
	opts.SecureServing = true
	opts.FilterProvider = FilterProvider(target)
	return opts
}

func FilterProvider(target Target) func(*rest.Config, *http.Client) (server.Filter, error) {
	return func(cfg *rest.Config, httpClient *http.Client) (server.Filter, error) {
		cs, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
		if err != nil {
			return nil, err
		}
		return NewFilter(cs, target), nil
	}
}

func NewFilter(client kuberbacauth.Client, target Target) server.Filter {
	var (
		once       sync.Once
		middleware *kuberbacauth.Middleware
		err        error
	)
	return func(log logr.Logger, next http.Handler) (http.Handler, error) {
		once.Do(func() {
			cfg := target.config()
			cfg.Logger = slog.New(logr.ToSlogHandler(log))
			middleware, err = kuberbacauth.New(client, cfg)
		})
		if err != nil {
			return nil, err
		}
		return middleware.Handler(next), nil
	}
}
