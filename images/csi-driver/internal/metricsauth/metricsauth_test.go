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

import "testing"

func TestTargetFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name, ns, deployment, daemonSet string
		want                            Target
		wantErr                         bool
	}{
		{name: "unset"},
		{name: "no namespace", deployment: "csi-controller"},
		{name: "deployment", ns: "d8-sds-replicated-volume", deployment: "csi-controller",
			want: Target{Namespace: "d8-sds-replicated-volume", Resource: "deployments", Name: "csi-controller"}},
		{name: "daemonset", ns: "d8-sds-replicated-volume", daemonSet: "csi-node",
			want: Target{Namespace: "d8-sds-replicated-volume", Resource: "daemonsets", Name: "csi-node"}},
		{name: "both", ns: "d8-sds-replicated-volume", deployment: "csi-controller", daemonSet: "csi-node", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(NamespaceEnvName, tc.ns)
			t.Setenv(DeploymentEnvName, tc.deployment)
			t.Setenv(DaemonSetEnvName, tc.daemonSet)
			got, err := TargetFromEnv()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("target = %+v, want %+v", got, tc.want)
			}
			if got.Enabled() != (tc.want != Target{}) {
				t.Fatalf("Enabled() = %v for %+v", got.Enabled(), got)
			}
		})
	}
}
