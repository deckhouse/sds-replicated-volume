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
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
)

const (
	metricNameNodeEvictionReplicas      = "sds_node_eviction_replicas"
	metricNameNodeEvictionBlockedOldest = "sds_node_eviction_blocked_oldest_timestamp_seconds"
)

func collectNodeEvictionReplicas(ch chan<- prometheus.Metric, desc *prometheus.Desc, rnes []v1alpha1.ReplicatedNodeEviction) {
	for i := range rnes {
		rne := &rnes[i]
		if rne.DeletionTimestamp != nil || rne.Status.Replicas == nil {
			continue
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue,
			float64(rne.Status.Replicas.Remaining), rne.Spec.NodeName, "remaining")
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue,
			float64(rne.Status.Replicas.InProgress), rne.Spec.NodeName, "inProgress")
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue,
			float64(rne.Status.Replicas.Blocked), rne.Spec.NodeName, "blocked")
	}
}

func collectNodeEvictionBlockedOldest(ch chan<- prometheus.Metric, desc *prometheus.Desc, rnes []v1alpha1.ReplicatedNodeEviction) {
	for i := range rnes {
		rne := &rnes[i]
		if rne.DeletionTimestamp != nil {
			continue
		}
		condition := meta.FindStatusCondition(rne.Status.Conditions, v1alpha1.ReplicatedNodeEvictionCondBlockedType)
		if condition == nil || condition.Status != metav1.ConditionTrue {
			continue
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue,
			float64(condition.LastTransitionTime.Unix()), rne.Spec.NodeName)
	}
}
