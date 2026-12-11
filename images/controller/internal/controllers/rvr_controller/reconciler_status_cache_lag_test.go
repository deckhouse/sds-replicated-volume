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

package rvrcontroller

import (
	"context"
	"reflect"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/api/v1alpha1"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes"
	"github.com/deckhouse/sds-replicated-volume/images/controller/internal/indexes/testhelpers"
)

// rvrCache is the informer cache in front of the API server for the replica: it
// keeps serving the RVR as the API server last handed it over, until the test
// delivers the pending watch event with sync.
type rvrCache struct {
	client.Client
	cached *v1alpha1.ReplicatedVolumeReplica
}

func (c *rvrCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	rvr, ok := obj.(*v1alpha1.ReplicatedVolumeReplica)
	if !ok || c.cached == nil || key.Name != c.cached.Name {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	c.cached.DeepCopyInto(rvr)
	return nil
}

var _ = Describe("Reconcile behind a lagging informer cache", func() {
	// The controller patches the RVR status when the ensure functions change the
	// object it read from the cache. When the observed state returns to what
	// that object already holds before the cache has delivered the previous
	// write, nothing changes and nothing is written, while the API server keeps
	// the previous status. The watch event of that write is a pure status
	// update, which the predicates drop: no later reconcile comes to fix it.
	//
	// These specs hold the cache back on purpose to keep that window open.

	const (
		rvName  = "rv-1"
		rvrName = "rv-1-0"
		nodeA   = "node-1"
		nodeB   = "node-2"
		nodeC   = "node-3"
	)

	var (
		scheme *runtime.Scheme
		ctx    context.Context
		api    client.Client // the API server
		cache  *rvrCache     // what the reconciler reads the RVR from
		rec    *Reconciler

		// rvrStatusPatches counts status-subresource patches issued for the RVR.
		rvrStatusPatches int
	)

	apiRVR := func() *v1alpha1.ReplicatedVolumeReplica {
		GinkgoHelper()
		var got v1alpha1.ReplicatedVolumeReplica
		Expect(api.Get(ctx, client.ObjectKey{Name: rvrName}, &got)).To(Succeed())
		return &got
	}

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		result, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Name: rvrName}})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	// settle reconciles with the cache in sync until the RVR stops changing,
	// then freezes the cache at the settled object.
	settle := func() *v1alpha1.ReplicatedVolumeReplica {
		GinkgoHelper()
		cache.cached = nil
		var last *v1alpha1.ReplicatedVolumeReplica
		for range 10 {
			reconcileOnce()
			got := apiRVR()
			if last != nil && reflect.DeepEqual(got.Status, last.Status) {
				cache.cached = got
				return got
			}
			last = got
		}
		Fail("RVR status did not settle within 10 reconciliations")
		return nil
	}

	// setQuorum flips the quorum reported by the agent on the DRBDResource.
	setQuorum := func(quorum bool) {
		GinkgoHelper()
		var drbdr v1alpha1.DRBDResource
		Expect(api.Get(ctx, client.ObjectKey{Name: rvrName}, &drbdr)).To(Succeed())
		drbdr.Status.Quorum = ptr.To(quorum)
		Expect(api.Status().Update(ctx, &drbdr)).To(Succeed())
	}

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(snc.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		ctx = context.Background()

		// The same three-member datamesh as in the initialQuorumReachedAt specs:
		// our Access replica, one Diskful peer and one TieBreaker peer.
		rv := &v1alpha1.ReplicatedVolume{
			ObjectMeta: metav1.ObjectMeta{Name: rvName},
			Spec:       v1alpha1.ReplicatedVolumeSpec{ReplicatedStorageClassName: "rsc-1"},
			Status: v1alpha1.ReplicatedVolumeStatus{
				DatameshRevision: 7,
				Configuration: &v1alpha1.ReplicatedVolumeConfiguration{
					ReplicatedStoragePoolName: "rsp-1",
				},
				Datamesh: v1alpha1.ReplicatedVolumeDatamesh{
					Size:               resource.MustParse("1Gi"),
					SystemNetworkNames: []string{"Internal"},
					Members: []v1alpha1.DatameshMember{
						{
							Name:      rvrName,
							Type:      v1alpha1.DatameshMemberTypeAccess,
							NodeName:  nodeA,
							Addresses: []v1alpha1.DRBDResourceAddressStatus{{SystemNetworkName: "Internal"}},
						},
						{
							Name:      "rv-1-1",
							Type:      v1alpha1.DatameshMemberTypeDiskful,
							NodeName:  nodeB,
							Addresses: []v1alpha1.DRBDResourceAddressStatus{{SystemNetworkName: "Internal"}},
						},
						{
							Name:      "rv-1-2",
							Type:      v1alpha1.DatameshMemberTypeTieBreaker,
							NodeName:  nodeC,
							Addresses: []v1alpha1.DRBDResourceAddressStatus{{SystemNetworkName: "Internal"}},
						},
					},
				},
			},
		}
		rsp := &v1alpha1.ReplicatedStoragePool{
			ObjectMeta: metav1.ObjectMeta{Name: "rsp-1"},
			Spec:       v1alpha1.ReplicatedStoragePoolSpec{Type: v1alpha1.ReplicatedStoragePoolTypeLVM},
			Status: v1alpha1.ReplicatedStoragePoolStatus{
				EligibleNodes: []v1alpha1.ReplicatedStoragePoolEligibleNode{
					{NodeName: nodeA, NodeReady: true, AgentReady: true},
				},
			},
		}
		rvr := &v1alpha1.ReplicatedVolumeReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name:       rvrName,
				UID:        "uid-1",
				Finalizers: []string{v1alpha1.RVRControllerFinalizer},
			},
			Spec: v1alpha1.ReplicatedVolumeReplicaSpec{
				ReplicatedVolumeName: rvName,
				Type:                 v1alpha1.ReplicaTypeAccess,
				NodeName:             nodeA,
			},
			Status: v1alpha1.ReplicatedVolumeReplicaStatus{
				DatameshRevision: 7,
			},
		}
		drbdr := &v1alpha1.DRBDResource{
			ObjectMeta: metav1.ObjectMeta{Name: rvrName},
			Status: v1alpha1.DRBDResourceStatus{
				Quorum:    ptr.To(true),
				DiskState: v1alpha1.DiskStateDiskless,
				Addresses: []v1alpha1.DRBDResourceAddressStatus{
					{SystemNetworkName: "Internal", Address: v1alpha1.DRBDAddress{IPv4: "10.0.0.1", Port: 7000}},
				},
				ActiveConfiguration: &v1alpha1.DRBDResourceActiveConfiguration{
					Role:                    v1alpha1.DRBDRoleSecondary,
					Type:                    v1alpha1.DRBDResourceTypeDiskless,
					Quorum:                  ptr.To(byte(2)),
					QuorumMinimumRedundancy: ptr.To(byte(1)),
				},
				Peers: []v1alpha1.DRBDResourcePeerStatus{
					{
						Name:             "rv-1-1",
						Type:             v1alpha1.DRBDResourceTypeDiskful,
						NodeID:           1,
						ConnectionState:  v1alpha1.ConnectionStateConnected,
						DiskState:        v1alpha1.DiskStateUpToDate,
						ReplicationState: v1alpha1.ReplicationStateEstablished,
						Paths: []v1alpha1.DRBDResourcePathStatus{
							{
								SystemNetworkName: "Internal",
								Address:           v1alpha1.DRBDAddress{IPv4: "10.0.0.2", Port: 7000},
								Established:       true,
							},
						},
					},
					{
						Name:             "rv-1-2",
						Type:             v1alpha1.DRBDResourceTypeDiskless,
						NodeID:           2,
						ConnectionState:  v1alpha1.ConnectionStateConnected,
						DiskState:        v1alpha1.DiskStateDiskless,
						ReplicationState: v1alpha1.ReplicationStateEstablished,
						Paths: []v1alpha1.DRBDResourcePathStatus{
							{
								SystemNetworkName: "Internal",
								Address:           v1alpha1.DRBDAddress{IPv4: "10.0.0.3", Port: 7000},
								Established:       true,
							},
						},
					},
				},
				Conditions: []metav1.Condition{
					{
						Type:               v1alpha1.DRBDResourceCondConfiguredType,
						Status:             metav1.ConditionTrue,
						Reason:             v1alpha1.DRBDResourceCondConfiguredReasonConfigured,
						ObservedGeneration: 0,
					},
				},
			},
		}
		agentPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "agent-1",
				Namespace: "d8-sds-replicated-volume",
				Labels:    map[string]string{"app": "agent"},
			},
			Spec:   corev1.PodSpec{NodeName: nodeA},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}

		rvrStatusPatches = 0
		api = testhelpers.WithLLVByRVROwnerIndex(
			fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rv, rsp, rvr, drbdr, agentPod).
				WithStatusSubresource(rvr, rv, rsp, drbdr).
				WithIndex(&corev1.Pod{}, indexes.IndexFieldPodByNodeName, func(obj client.Object) []string {
					pod := obj.(*corev1.Pod)
					if pod.Spec.NodeName == "" {
						return nil
					}
					return []string{pod.Spec.NodeName}
				}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*v1alpha1.ReplicatedVolumeReplica); ok && subResourceName == "status" {
							rvrStatusPatches++
						}
						return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}),
		).Build()
		cache = &rvrCache{Client: api}
		rec = NewReconciler(cache, scheme, logr.Discard(), "d8-sds-replicated-volume")
	})

	It("republishes a status that returned to the cached value before the cache caught up", func() {
		Expect(settle().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseHealthy))

		// Quorum is lost: Critical is written, and the cache has not delivered
		// that write yet when...
		setQuorum(false)
		reconcileOnce()
		Expect(apiRVR().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseCritical))

		// ... quorum is back. The cache still holds the Healthy replica, which is
		// also what there is to publish now.
		setQuorum(true)
		reconcileOnce()
		Expect(apiRVR().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseHealthy))
	})

	It("does not patch a settled replica once the cache caught up", func() {
		settle()

		setQuorum(false)
		reconcileOnce()
		setQuorum(true)
		reconcileOnce()
		Expect(apiRVR().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseHealthy))
		cache.cached = apiRVR()

		before := rvrStatusPatches
		reconcileOnce()
		Expect(rvrStatusPatches).To(Equal(before))
	})

	It("conflicts instead of overwriting a replica someone else wrote meanwhile", func() {
		settle()

		setQuorum(false)
		reconcileOnce()
		Expect(apiRVR().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseCritical))

		// Someone else writes the replica before the cache delivers our status.
		foreign := apiRVR()
		foreign.Status.Message = "written by someone else"
		Expect(api.Status().Update(ctx, foreign)).To(Succeed())

		// The cache is still behind, so the reconcile works from our own last
		// write. That one is older than the object at the API server: the patch
		// conflicts and the reconcile requeues instead of overwriting it.
		setQuorum(true)
		Expect(reconcileOnce()).To(Equal(reconcile.Result{Requeue: true}))
		held := apiRVR()
		Expect(held.Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseCritical))
		Expect(held.Status.Message).To(Equal("written by someone else"))

		// Once the cache has the foreign write, the current state is published on top of it.
		cache.cached = apiRVR()
		reconcileOnce()
		Expect(apiRVR().Status.Phase).To(Equal(v1alpha1.ReplicatedVolumeReplicaPhaseHealthy))
	})
})
