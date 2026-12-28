// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	mock_custom "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/controllers/custom"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appV1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	fakeClientSet "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeClient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	nodeName         = "node-name"
	mockClusterName  = "cluster-name"
	mockResourceName = config.ResourceNamePodENI

	existingResource         = "extended-resource"
	existingResourceQuantity = int64(5)
	mockNode                 = &v1.Node{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Labels: map[string]string{
				config.NodeLabelOS: config.OSLinux,
			},
		},
		Spec: v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-00000000000000000"},
		Status: v1.NodeStatus{
			Capacity: v1.ResourceList{
				v1.ResourceName(existingResource): *resource.NewQuantity(existingResourceQuantity, resource.DecimalExponent),
			},
		},
	}
	mockDeployment = &appV1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.OldVPCControllerDeploymentName,
			Namespace: config.KubeSystemNamespace,
		},
	}

	mockDS = &appV1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.VpcCNIDaemonSetName,
			Namespace: config.KubeSystemNamespace,
		},
	}

	mockCNINode = &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
	}
)

// getMockK8sWrapper returns the mock wrapper interface
func getMockK8sWrapperWithClient(ctrl *gomock.Controller, objs []runtime.Object) (K8sWrapper, client.Client,
	*mock_custom.MockController) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = appV1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	client := fakeClient.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
	clientSet := fakeClientSet.NewSimpleClientset(mockNode)
	mockController := mock_custom.NewMockController(ctrl)

	return NewK8sWrapper(client, client, clientSet.CoreV1(), context.Background()), client, mockController
}

// TestK8sWrapper_AdvertiseCapacity tests that the capacity is advertised to the k8s node
func TestK8sWrapper_AdvertiseCapacity(t *testing.T) {
	ctrl := gomock.NewController(t)
	wrapper, k8sClient, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})

	// Make node copy and ensure that the advertised capacity is 0
	testNode := mockNode.DeepCopy()
	quantity := testNode.Status.Capacity[v1.ResourceName(mockResourceName)]
	assert.True(t, quantity.IsZero())

	// Advertise capacity
	capacityToAdvertise := 10
	err := wrapper.AdvertiseCapacityIfNotSet(nodeName, "i-00000000000000000", mockResourceName, capacityToAdvertise)
	assert.NoError(t, err)

	// Get the node from the client and verify the capacity is set
	node := &v1.Node{}
	err = k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, node)

	// Verify no error and the capacity is set to the desired capacity
	assert.NoError(t, err)
	newQuantity := node.Status.Capacity[v1.ResourceName(mockResourceName)]
	assert.Equal(t, int64(capacityToAdvertise), newQuantity.Value())
}

// TestK8sWrapper_AdvertiseCapacity_Err tests that error is thrown when an error is encountered on the advertise resource
func TestK8sWrapper_AdvertiseCapacity_Err(t *testing.T) {
	ctrl := gomock.NewController(t)
	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})

	deletedNodeName := "deleted-node"
	err := wrapper.AdvertiseCapacityIfNotSet(deletedNodeName, "i-00000000000000000", mockResourceName, 10)
	assert.NotNil(t, err)
}

// TestK8sWrapper_AdvertiseCapacity_Node_Nil_Capacity tests when a node is returned with nil capacity map. Referring to issue #144
// https://github.com/aws/amazon-vpc-resource-controller-k8s/issues/144
func TestK8sWrapper_AdvertiseCapacity_Node_Nil_Capacity(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockErrNode := &v1.Node{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Spec: v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-00000000000000000"},
		Status: v1.NodeStatus{
			Capacity: nil,
		},
	}
	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockErrNode})
	err := wrapper.AdvertiseCapacityIfNotSet(nodeName, "i-00000000000000000", mockResourceName, 10)
	assert.NotNil(t, err)
	assert.True(t, errors.IsConflict(err))
}

// TestK8sWrapper_AdvertiseCapacity_AlreadySet tests that if capacity of node is already set no error is thrown.
func TestK8sWrapper_AdvertiseCapacity_AlreadySet(t *testing.T) {
	ctrl := gomock.NewController(t)
	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})
	err := wrapper.AdvertiseCapacityIfNotSet(nodeName, "i-00000000000000000", existingResource, 5)

	capacity := mockNode.Status.Capacity[v1.ResourceName(existingResource)]
	assert.NoError(t, err)
	assert.Equal(t, existingResourceQuantity, capacity.Value())
}

func TestNewK8sWrapper_GetDaemonSet(t *testing.T) {
	ctrl := gomock.NewController(t)

	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})
	ds, err := wrapper.GetDaemonSet(config.VpcCNIDaemonSetName, config.KubeSystemNamespace)

	assert.NoError(t, err)
	assert.Equal(t, config.VpcCNIDaemonSetName, ds.Name)
}

func TestNewK8sWrapper_GetDaemonSet_Err(t *testing.T) {
	ctrl := gomock.NewController(t)

	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})
	_, err := wrapper.GetDaemonSet(config.VpcCNIDaemonSetName, "")
	assert.NotNil(t, err)
}

func TestK8sWrapper_GetDeployment(t *testing.T) {
	ctrl := gomock.NewController(t)
	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})

	deployment, err := wrapper.GetDeployment(config.KubeSystemNamespace,
		config.OldVPCControllerDeploymentName)
	assert.NoError(t, err)
	assert.Equal(t, deployment.ObjectMeta, mockDeployment.ObjectMeta)
}

func TestK8sWrapper_GetDeployment_Err(t *testing.T) {
	ctrl := gomock.NewController(t)
	wrapper, _, _ := getMockK8sWrapperWithClient(ctrl, []runtime.Object{mockNode, mockDeployment, mockDS})

	_, err := wrapper.GetDeployment("default",
		config.OldVPCControllerDeploymentName)
	assert.Error(t, err)
}

func TestPatchCNINodeCheckpointPreservesExistingStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	existingTrunk := &v1alpha1.TrunkInterface{
		ID:          "eni-old",
		SubnetID:    "subnet-00000000000000000",
		DeviceIndex: 2,
		MacAddress:  "00:11:22:33:44:55",
		Branches: []v1alpha1.BranchInterface{
			{
				ID:            "eni-branch",
				VlanID:        7,
				AssociationID: "trunk-assoc-1",
			},
		},
	}
	cniNode := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Status: v1alpha1.CNINodeStatus{
			NodeNetworkState: &v1alpha1.NodeNetworkState{
				InstanceID:   "i-old",
				InstanceType: "m5.large",
			},
			TrunkInterface: existingTrunk.DeepCopy(),
		},
	}
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, cniNode).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	state := v1alpha1.NodeNetworkState{
		InstanceID:   "i-00000000000000000",
		InstanceType: "m6i.large",
	}
	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(nodeName, state, "eni-00000000000000000"))

	stored := &v1alpha1.CNINode{}
	assert.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, stored))
	assert.Equal(t, state, *stored.Status.NodeNetworkState)
	assert.Equal(t, "eni-00000000000000000", stored.Status.TrunkInterface.ID)
	assert.Equal(t, existingTrunk.SubnetID, stored.Status.TrunkInterface.SubnetID)
	assert.Equal(t, existingTrunk.DeviceIndex, stored.Status.TrunkInterface.DeviceIndex)
	assert.Equal(t, existingTrunk.MacAddress, stored.Status.TrunkInterface.MacAddress)
	assert.Equal(t, existingTrunk.Branches, stored.Status.TrunkInterface.Branches)
}

func TestPatchCNINodeCheckpointUsesCachedReaderOnHit(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	baseClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		Build()

	cacheGetCalls := 0
	cacheClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, isNode := obj.(*v1.Node); isNode {
				return c.Get(ctx, key, obj, opts...)
			}
			cacheGetCalls++
			return c.Get(ctx, key, obj, opts...)
		},
	})

	apiReaderGetCalls := 0
	apiReader := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey,
			client.Object, ...client.GetOption,
		) error {
			apiReaderGetCalls++
			return fmt.Errorf("checkpoint read must use the cache client on a cache hit")
		},
	})

	wrapper := NewK8sWrapper(
		cacheClient,
		apiReader,
		fakeClientSet.NewSimpleClientset().CoreV1(),
		context.Background(),
	)

	state := v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"}
	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(nodeName, state, "eni-00000000000000000"))
	assert.Equal(t, 1, cacheGetCalls)
	assert.Zero(t, apiReaderGetCalls)

	stored := &v1alpha1.CNINode{}
	assert.NoError(t, baseClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, stored))
	assert.Equal(t, state, *stored.Status.NodeNetworkState)
	assert.Equal(t, "eni-00000000000000000", stored.Status.TrunkInterface.ID)
}

func TestPatchCNINodeCheckpointCreatesTrunkInterfaceWhenMissing(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	state := v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"}
	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(nodeName, state, "eni-00000000000000000"))

	stored := &v1alpha1.CNINode{}
	assert.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, stored))
	assert.Equal(t, state, *stored.Status.NodeNetworkState)
	assert.Equal(t, "eni-00000000000000000", stored.Status.TrunkInterface.ID)
}

func TestPatchCNINodeCheckpointNoopWhenUnchanged(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	state := v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"}
	patchCalls := 0
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Status: v1alpha1.CNINodeStatus{
				NodeNetworkState: state.DeepCopy(),
				TrunkInterface: &v1alpha1.TrunkInterface{
					ID:       "eni-00000000000000000",
					SubnetID: "subnet-00000000000000000",
				},
			},
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				patchCalls++
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(
		nodeName,
		state,
		"eni-00000000000000000",
	))
	assert.Zero(t, patchCalls)
}

// A node the controller stops managing must not keep a checkpoint a later restore would trust.
func TestClearCNINodeCheckpointRemovesTheNetworkState(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	trunkInterface := &v1alpha1.TrunkInterface{ID: "eni-00000000000000000", SubnetID: "subnet-00000000000000000"}
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(&v1alpha1.CNINode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Status: v1alpha1.CNINodeStatus{
				NodeNetworkState: &v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
				TrunkInterface:   trunkInterface.DeepCopy(),
			},
		}).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	assert.NoError(t, wrapper.ClearCNINodeCheckpoint(nodeName, "i-00000000000000000"))

	stored := &v1alpha1.CNINode{}
	assert.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, stored))
	assert.Nil(t, stored.Status.NodeNetworkState)
	assert.Equal(t, trunkInterface, stored.Status.TrunkInterface)
}

func TestClearCheckpointRechecksInstanceOnConflict(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	current := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Status:     v1alpha1.CNINodeStatus{NodeNetworkState: &v1alpha1.NodeNetworkState{InstanceID: "i-old"}},
	}
	base := fakeClient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(current).WithObjects(current).Build()
	key := client.ObjectKeyFromObject(current)
	attempts := 0
	stale := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			attempts++
			if attempts == 1 {
				assert.NoError(t, base.Get(ctx, key, current))
				current.Status.NodeNetworkState.InstanceID = "i-new"
				assert.NoError(t, base.Status().Update(ctx, current))
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	wrapper := &k8sWrapper{cacheClient: stale, apiReader: base, context: ctx}
	assert.NoError(t, wrapper.ClearCNINodeCheckpoint(nodeName, "i-old"))
	assert.Equal(t, 1, attempts)
	assert.NoError(t, base.Get(ctx, key, current))
	assert.Equal(t, &v1alpha1.NodeNetworkState{InstanceID: "i-new"}, current.Status.NodeNetworkState)
}

// The Node informer can lag behind the API server for the whole retry budget: status updates of kubelet must not keep
// the capacity unset, and a Node that took the name since must not get it.
func TestAdvertiseCapacityWithLaggingNodeCache(t *testing.T) {
	cached := mockNode.DeepCopy()
	cached.UID, cached.ResourceVersion = "uid-old", "1"
	for name, liveUID := range map[string]types.UID{"same Node": "uid-old", "replaced Node": "uid-new"} {
		t.Run(name, func(t *testing.T) {
			live := mockNode.DeepCopy()
			live.UID = liveUID
			base := fakeClient.NewClientBuilder().WithObjects(live).WithStatusSubresource(live).Build()
			patches := 0
			lagging := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					cached.DeepCopyInto(obj.(*v1.Node))
					return nil
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					patches++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					sent := metav1.PartialObjectMetadata{}
					require.NoError(t, json.Unmarshal(data, &sent))
					if sent.UID != "" && sent.UID != liveUID { // as the API server answers, which the fake client does not
						return errors.NewInvalid(schema.GroupKind{Kind: "Node"}, nodeName, field.ErrorList{
							field.Invalid(field.NewPath("metadata", "uid"), sent.UID, "field is immutable")})
					}
					return c.Status().Patch(ctx, obj, patch)
				},
			})
			wrapper := &k8sWrapper{cacheClient: lagging, apiReader: base, context: t.Context()}
			err := wrapper.AdvertiseCapacityIfNotSet(nodeName, "i-00000000000000000", mockResourceName, 9)
			require.Equal(t, 1, patches)

			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			capacity := live.Status.Capacity[v1.ResourceName(mockResourceName)]
			if liveUID == cached.UID {
				require.NoError(t, err)
				require.EqualValues(t, 9, capacity.Value())
			} else {
				require.True(t, errors.IsInvalid(err))
				require.True(t, capacity.IsZero(), "the capacity went to the Node that reused the name")
			}
		})
	}
}

// The CNINode can be replaced by another controller's between the caller's check and the read in AddFinalizers.
func TestAddFinalizersSkipsAReplacement(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	examined := &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName, UID: "standard"}}
	replacement := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, UID: "auto"},
		Spec:       v1alpha1.CNINodeSpec{ManagedBy: v1alpha1.ManagedByEKSAutoMode},
	}
	base := fakeClient.NewClientBuilder().WithScheme(scheme).WithObjects(replacement).Build()
	require.Error(t, NewDefaultFinalizerManager(base, zap.New()).
		AddFinalizers(t.Context(), examined, config.NodeTerminationFinalizer))
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(replacement), replacement))
	require.Empty(t, replacement.Finalizers)
}

func TestLateInitializationSkipsReplacement(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	node := mockNode.DeepCopy()
	node.UID = "uid-new"
	node.Spec.ProviderID = "aws:///us-west-2a/i-new"
	cni := &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: nodeName, UID: node.UID}},
	}}
	base := fakeClient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cni).WithObjects(cni, node).Build()
	wrapper := &k8sWrapper{cacheClient: base, apiReader: base, context: ctx}
	assert.NoError(t, wrapper.AdvertiseCapacityIfNotSet(nodeName, "i-old", mockResourceName, 9))
	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(nodeName, v1alpha1.NodeNetworkState{InstanceID: "i-old"}, "eni-old"))
	assert.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(node), node))
	assert.NotContains(t, node.Status.Capacity, v1.ResourceName(mockResourceName))
	assert.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(cni), cni))
	assert.Empty(t, cni.Status)
}

// A real node deletion reaches the clear after the CNINode is gone, so it must cost one cache read, not retries.
func TestClearCNINodeCheckpointSkipsAMissingCNINode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scheme := runtime.NewScheme()
		_ = v1alpha1.AddToScheme(scheme)
		baseClient := fakeClient.NewClientBuilder().WithScheme(scheme).Build()
		apiReaderGetCalls := 0
		apiReader := interceptor.NewClient(baseClient, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				apiReaderGetCalls++
				return c.Get(ctx, key, obj, opts...)
			},
		})
		// A literal wrapper: NewK8sWrapper starts an event broadcaster that would outlive the bubble.
		wrapper := &k8sWrapper{cacheClient: baseClient, apiReader: apiReader, context: context.Background()}
		start := time.Now()

		assert.NoError(t, wrapper.ClearCNINodeCheckpoint(nodeName, "i-00000000000000000"))

		assert.Zero(t, apiReaderGetCalls)
		assert.Zero(t, time.Since(start), "the clear slept through NotFound retries")
	})
}

func TestPatchCNINodeCheckpointFallsBackToAPIReaderOnCacheMiss(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	baseClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		Build()

	cacheGetCalls := 0
	cacheClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, isNode := obj.(*v1.Node); isNode {
				return c.Get(ctx, key, obj, opts...)
			}
			cacheGetCalls++
			return errors.NewNotFound(schema.GroupResource{Resource: "cninodes"}, key.Name)
		},
	})

	apiReaderGetCalls := 0
	apiReader := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			apiReaderGetCalls++
			if apiReaderGetCalls == 1 {
				return errors.NewNotFound(schema.GroupResource{Resource: "cninodes"}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	wrapper := NewK8sWrapper(
		cacheClient,
		apiReader,
		fakeClientSet.NewSimpleClientset().CoreV1(),
		context.Background(),
	)

	err := wrapper.PatchCNINodeCheckpoint(
		nodeName,
		v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
		"eni-00000000000000000",
	)

	assert.NoError(t, err)
	assert.Equal(t, 1, cacheGetCalls)
	assert.Equal(t, 2, apiReaderGetCalls)
}

func TestPatchCNINodeCheckpointFallsBackToAPIReaderOnConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	baseClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		Build()

	cacheGetCalls := 0
	patchCalls := 0
	cacheClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, isNode := obj.(*v1.Node); isNode {
				return c.Get(ctx, key, obj, opts...)
			}
			cacheGetCalls++
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
			obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			patchCalls++
			patchData, err := patch.Data(obj)
			if err != nil {
				return err
			}
			assert.Contains(t, string(patchData), `"resourceVersion":`)
			if patchCalls == 1 {
				return errors.NewConflict(
					schema.GroupResource{Resource: "cninodes"},
					obj.GetName(),
					fmt.Errorf("stale resource version"),
				)
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})

	apiReaderGetCalls := 0
	apiReader := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			apiReaderGetCalls++
			return c.Get(ctx, key, obj, opts...)
		},
	})

	wrapper := NewK8sWrapper(
		cacheClient,
		apiReader,
		fakeClientSet.NewSimpleClientset().CoreV1(),
		context.Background(),
	)

	err := wrapper.PatchCNINodeCheckpoint(
		nodeName,
		v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
		"eni-00000000000000000",
	)

	assert.NoError(t, err)
	assert.Equal(t, 2, patchCalls)
	assert.Equal(t, 1, cacheGetCalls)
	assert.Equal(t, 1, apiReaderGetCalls)
}

func TestPatchCNINodeCheckpointRetriesTransientPatchFromCache(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	baseClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		Build()

	cacheGetCalls := 0
	patchCalls := 0
	cacheClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, isNode := obj.(*v1.Node); isNode {
				return c.Get(ctx, key, obj, opts...)
			}
			cacheGetCalls++
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
			obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			patchCalls++
			if patchCalls == 1 {
				return errors.NewServiceUnavailable("unavailable")
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})

	apiReaderGetCalls := 0
	apiReader := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			apiReaderGetCalls++
			return c.Get(ctx, key, obj, opts...)
		},
	})

	wrapper := NewK8sWrapper(
		cacheClient,
		apiReader,
		fakeClientSet.NewSimpleClientset().CoreV1(),
		context.Background(),
	)

	err := wrapper.PatchCNINodeCheckpoint(
		nodeName,
		v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
		"eni-00000000000000000",
	)

	assert.NoError(t, err)
	assert.Equal(t, 2, patchCalls)
	assert.Equal(t, 2, cacheGetCalls)
	assert.Zero(t, apiReaderGetCalls)
}

func TestPatchCNINodeCheckpointTransientFailureIsBounded(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	patchCalls := 0
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string,
				client.Object, client.Patch, ...client.SubResourcePatchOption,
			) error {
				patchCalls++
				return errors.NewServiceUnavailable("unavailable")
			},
		}).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	err := wrapper.PatchCNINodeCheckpoint(
		nodeName,
		v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
		"eni-00000000000000000",
	)

	assert.Error(t, err)
	assert.Equal(t, retry.DefaultBackoff.Steps, patchCalls)
}

func TestPatchCNINodeCheckpointSkipsOtherManager(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	existingStatus := v1alpha1.CNINodeStatus{
		NodeNetworkState: &v1alpha1.NodeNetworkState{InstanceID: "i-existing"},
		TrunkInterface: &v1alpha1.TrunkInterface{
			ID:       "eni-existing",
			SubnetID: "subnet-existing",
		},
	}
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CNINode{}).
		WithRuntimeObjects(mockNode, &v1alpha1.CNINode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Spec: v1alpha1.CNINodeSpec{
				ManagedBy: v1alpha1.ManagedByEKSAutoMode,
			},
			Status: existingStatus,
		}).
		Build()
	wrapper := NewK8sWrapper(k8sClient, k8sClient, fakeClientSet.NewSimpleClientset().CoreV1(), context.Background())

	assert.NoError(t, wrapper.PatchCNINodeCheckpoint(
		nodeName,
		v1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000"},
		"eni-00000000000000000",
	))

	stored := &v1alpha1.CNINode{}
	assert.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Name: nodeName}, stored))
	assert.Equal(t, existingStatus, stored.Status)
}

func TestShouldRetryCNINodeStatusUpdate(t *testing.T) {
	for _, err := range []error{
		errors.NewNotFound(schema.GroupResource{Resource: "cninodes"}, nodeName),
		errors.NewConflict(schema.GroupResource{Resource: "cninodes"}, nodeName, fmt.Errorf("conflict")),
		errors.NewTimeoutError("timeout", 1),
		errors.NewServerTimeout(schema.GroupResource{Resource: "cninodes"}, "patch", 1),
		errors.NewTooManyRequests("throttled", 1),
		errors.NewServiceUnavailable("unavailable"),
		errors.NewInternalError(fmt.Errorf("internal")),
	} {
		assert.True(t, shouldRetryCNINodeStatusUpdate(err), err.Error())
	}

	for _, err := range []error{
		errors.NewUnauthorized("unauthorized"),
		errors.NewForbidden(schema.GroupResource{Resource: "cninodes"}, nodeName, fmt.Errorf("forbidden")),
	} {
		assert.False(t, shouldRetryCNINodeStatusUpdate(err), err.Error())
	}
}
