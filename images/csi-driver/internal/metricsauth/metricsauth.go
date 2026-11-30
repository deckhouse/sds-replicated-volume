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
	"fmt"
	"log/slog"
	"os"

	kuberbacauth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
)

const (
	NamespaceEnvName  = "METRICS_AUTHORIZATION_NAMESPACE"
	DeploymentEnvName = "METRICS_AUTHORIZATION_DEPLOYMENT"
	DaemonSetEnvName  = "METRICS_AUTHORIZATION_DAEMONSET"

	MetricsPath = "/metrics"
)

type Target struct {
	Namespace string
	Resource  string
	Name      string
}

func TargetFromEnv() (Target, error) {
	ns := os.Getenv(NamespaceEnvName)
	deployment, daemonSet := os.Getenv(DeploymentEnvName), os.Getenv(DaemonSetEnvName)
	switch {
	case deployment != "" && daemonSet != "":
		return Target{}, fmt.Errorf("%s and %s are mutually exclusive", DeploymentEnvName, DaemonSetEnvName)
	case ns == "":
		return Target{}, nil
	case deployment != "":
		return Target{Namespace: ns, Resource: "deployments", Name: deployment}, nil
	case daemonSet != "":
		return Target{Namespace: ns, Resource: "daemonsets", Name: daemonSet}, nil
	}
	return Target{}, nil
}

func (t Target) Enabled() bool {
	return t.Namespace != "" && t.Resource != "" && t.Name != ""
}

func New(client kuberbacauth.Client, target Target, log *slog.Logger) (*kuberbacauth.Middleware, error) {
	return kuberbacauth.New(client, kuberbacauth.Config{
		Rules: []kuberbacauth.Rule{{
			Path: MetricsPath,
			ResourceAttributes: kuberbacauth.ResourceAttributes{
				Namespace:   target.Namespace,
				APIGroup:    "apps",
				APIVersion:  "v1",
				Resource:    target.Resource,
				Subresource: "prometheus-metrics",
				Name:        target.Name,
			},
		}},
		Logger: log,
	})
}
