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

package metrics

import (
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	obju "github.com/deckhouse/sds-replicated-volume/api/objutilv1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

func TestCollectNodeEvictionReplicas(t *testing.T) {
	rnes := []v1alpha1.ReplicatedNodeEviction{
		{
			Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-z"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{
				Phase:    v1alpha1.ReplicatedNodeEvictionPhaseCompleted,
				Replicas: &v1alpha1.ReplicatedNodeEvictionReplicaCounts{},
			},
		},
		{
			Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-a"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{
				Phase:    v1alpha1.ReplicatedNodeEvictionPhaseInProgress,
				Replicas: &v1alpha1.ReplicatedNodeEvictionReplicaCounts{Remaining: 5, InProgress: 2, Blocked: 1},
			},
		},
		{Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-pending"}},
		{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.Unix(200, 0))},
			Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-deleting"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{
				Replicas: &v1alpha1.ReplicatedNodeEvictionReplicaCounts{Remaining: 3, InProgress: 1, Blocked: 2},
			},
		},
	}

	desc := prometheus.NewDesc("test_node_eviction_replicas", "test", []string{LabelNode, LabelState}, nil)
	ch := make(chan prometheus.Metric, 20)
	collectNodeEvictionReplicas(ch, desc, rnes)
	close(ch)
	got := collectTestMetrics(t, ch)
	want := []testMetric{
		{labels: map[string]string{LabelNode: "node-z", LabelState: "remaining"}, value: 0},
		{labels: map[string]string{LabelNode: "node-z", LabelState: "inProgress"}, value: 0},
		{labels: map[string]string{LabelNode: "node-z", LabelState: "blocked"}, value: 0},
		{labels: map[string]string{LabelNode: "node-a", LabelState: "remaining"}, value: 5},
		{labels: map[string]string{LabelNode: "node-a", LabelState: "inProgress"}, value: 2},
		{labels: map[string]string{LabelNode: "node-a", LabelState: "blocked"}, value: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected replica series: got %#v, want %#v", got, want)
	}
}

func TestCollectNodeEvictionBlockedOldest(t *testing.T) {
	rnes := []v1alpha1.ReplicatedNodeEviction{
		{
			Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-blocked"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{Conditions: []metav1.Condition{{
				Type:               v1alpha1.ReplicatedNodeEvictionCondBlockedType,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Unix(1700000000, 0),
			}}},
		},
		{
			Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-unblocked"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{Conditions: []metav1.Condition{{
				Type:               v1alpha1.ReplicatedNodeEvictionCondBlockedType,
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Unix(1700000100, 0),
			}}},
		},
		{Spec: v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-pending"}},
		{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.Unix(1700000200, 0))},
			Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-deleting"},
			Status: v1alpha1.ReplicatedNodeEvictionStatus{Conditions: []metav1.Condition{{
				Type:               v1alpha1.ReplicatedNodeEvictionCondBlockedType,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Unix(1700000000, 0),
			}}},
		},
	}

	desc := prometheus.NewDesc("test_node_eviction_blocked_oldest_timestamp_seconds", "test", []string{LabelNode}, nil)
	ch := make(chan prometheus.Metric, 10)
	collectNodeEvictionBlockedOldest(ch, desc, rnes)
	close(ch)
	got := collectTestMetrics(t, ch)
	want := []testMetric{{labels: map[string]string{LabelNode: "node-blocked"}, value: 1700000000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected blocked timestamp series: got %#v, want %#v", got, want)
	}
}

func TestCurrentMetricsNodeEvictionFollowsTheCacheSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rne := &v1alpha1.ReplicatedNodeEviction{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Spec:       v1alpha1.ReplicatedNodeEvictionSpec{NodeName: "node-a"},
		Status: v1alpha1.ReplicatedNodeEvictionStatus{
			Replicas: &v1alpha1.ReplicatedNodeEvictionReplicaCounts{Remaining: 5, InProgress: 2, Blocked: 1},
			Conditions: []metav1.Condition{{
				Type:               v1alpha1.ReplicatedNodeEvictionCondBlockedType,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Unix(1700000000, 0),
			}},
		},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rne).Build()
	collector := newCurrentMetricsCollector(reader, logr.Discard())
	collect := func() map[string]int {
		t.Helper()
		ch := make(chan prometheus.Metric, 64)
		collector.Collect(ch)
		close(ch)
		counts := map[string]int{}
		for metric := range ch {
			for _, name := range []string{metricNameNodeEvictionReplicas, metricNameNodeEvictionBlockedOldest} {
				if strings.Contains(metric.Desc().String(), `"`+name+`"`) {
					counts[name]++
				}
			}
		}
		return counts
	}

	want := map[string]int{metricNameNodeEvictionReplicas: 3, metricNameNodeEvictionBlockedOldest: 1}
	if got := collect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected series before deletion: got %v, want %v", got, want)
	}
	// Handoff keeps the replica gauges but removes the continuous-blockage series.
	rne.Status.Replicas = &v1alpha1.ReplicatedNodeEvictionReplicaCounts{Remaining: 5, Blocked: 5}
	obju.SetStatusCondition(rne, metav1.Condition{
		Type: v1alpha1.ReplicatedNodeEvictionCondBlockedType, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReplicatedNodeEvictionCondBlockedReasonHandedOffToEvacuation,
	})
	if err := reader.Update(t.Context(), rne); err != nil {
		t.Fatal(err)
	}
	want = map[string]int{metricNameNodeEvictionReplicas: 3}
	if got := collect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected series after handoff: got %v, want %v", got, want)
	}
	if err := reader.Delete(t.Context(), rne); err != nil {
		t.Fatal(err)
	}
	if got := collect(); len(got) != 0 {
		t.Fatalf("expected no node eviction series after deletion, got %v", got)
	}
}

// The shipped rule lives outside this Go module, so go:embed cannot include it.
const replicatedNodeEvictionRulePath = "../../../../monitoring/prometheus-rules/replicated-node-eviction.yaml"

func TestReplicatedNodeEvictionRuleMatchesTheExportedMetrics(t *testing.T) {
	alert := loadStaticAlertRule(t, replicatedNodeEvictionRulePath, "D8ReplicatedNodeEvictionBlocked")
	if alert.For != "30m" {
		t.Errorf("expected for: 30m, got %q", alert.For)
	}
	if alert.KeepFiringFor != "5m" {
		t.Errorf("expected keep_firing_for: 5m, got %q", alert.KeepFiringFor)
	}
	if alert.Labels["severity_level"] != "6" || alert.Labels["tier"] != "cluster" {
		t.Errorf("expected severity_level 6 and tier cluster, got %v", alert.Labels)
	}
	// The timestamp identifies a continuous blockage. The for timer measures idle time,
	// excluding nodes that still have a move in progress, rather than the timestamp's age.
	for _, fragment := range []string{
		"max by (node) (" + metricNameNodeEvictionBlockedOldest,
		"unless on (node)",
		metricNameNodeEvictionReplicas + `{state="inProgress"} > 0`,
	} {
		if !strings.Contains(alert.Expr, fragment) {
			t.Errorf("expected expr to contain %q, got %q", fragment, alert.Expr)
		}
	}
}
