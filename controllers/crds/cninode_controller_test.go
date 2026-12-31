package crds

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	mock_cleanup "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api/cleanup"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	ec2API "github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api/cleanup"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/healthz"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/node/manager"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeClient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type CNINodeMock struct {
	Reconciler CNINodeReconciler
}

var (
	mockName          = "node-name"
	mockClusterName   = "test-cluster"
	mockNodeWithLabel = &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: mockName,
			Labels: map[string]string{
				config.NodeLabelOS: "linux",
			},
		},
	}
	reconcileRequest = reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name: mockName,
		},
	}
)

func NewCNINodeMock(ctrl *gomock.Controller, mockObjects ...client.Object) *CNINodeMock {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	client := fakeClient.NewClientBuilder().WithScheme(scheme).WithObjects(mockObjects...).Build()
	mock := &CNINodeMock{
		Reconciler: CNINodeReconciler{
			Client:      client,
			scheme:      scheme,
			log:         zap.New(),
			clusterName: mockClusterName,
			vpcId:       "vpc-000000000000",
		},
	}
	return mock
}

func TestCNINodeReconcile(t *testing.T) {
	type args struct {
		mockNode    *corev1.Node
		mockCNINode *v1alpha1.CNINode
	}
	type fields struct {
		mockResourceCleaner  *mock_cleanup.MockResourceCleaner
		mockK8sApi           *mock_k8s.MockK8sWrapper
		mockFinalizerManager *mock_k8s.MockFinalizerManager
		mockEC2API           *mock_api.MockEC2APIHelper
		mockCNINode          *CNINodeMock
	}
	tests := []struct {
		name    string
		args    args
		prepare func(f *fields)
		asserts func(reconcile.Result, error, *v1alpha1.CNINode)
	}{
		{
			name: "verify clusterName tag and labels are added if missing",
			args: args{
				mockNode: mockNodeWithLabel,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
					},
				},
			},
			prepare: nil,
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
				assert.Equal(t, cniNode.Labels, map[string]string{config.NodeLabelOS: "linux"})
				assert.Equal(t, cniNode.Spec.Tags, map[string]string{config.VPCCNIClusterNameKey: mockClusterName})
			},
		},
		{
			name: "verify cleaner was not called if node id is not present given that node is being finalized",
			args: args{
				mockNode: nil,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
						Labels: map[string]string{
							config.NodeLabelOS: config.OSLinux,
						},
						Finalizers:        []string{config.NodeTerminationFinalizer},
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
					},
				},
			},
			prepare: func(f *fields) {
				f.mockCNINode.Reconciler.newResourceCleaner = func(nodeID string, eC2Wrapper ec2API.EC2Wrapper, vpcID string) cleanup.ResourceCleaner {
					return f.mockResourceCleaner
				}
				f.mockResourceCleaner.EXPECT().DeleteLeakedResources().Times(0)

				f.mockFinalizerManager.EXPECT().
					RemoveFinalizers(gomock.Any(), gomock.Any(), config.NodeTerminationFinalizer).
					Return(nil)
			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
			},
		},
		{
			name: "verify cleaner was called if node id is not empty when node is being finalized",
			args: args{
				mockNode: nil,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
						Labels: map[string]string{
							config.NodeLabelOS: config.OSLinux,
						},
						Finalizers:        []string{config.NodeTerminationFinalizer},
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
					},
					Spec: v1alpha1.CNINodeSpec{
						Tags: map[string]string{
							config.NetworkInterfaceNodeIDKey: "i-1234567890",
						},
					},
				},
			},
			prepare: func(f *fields) {
				f.mockCNINode.Reconciler.newResourceCleaner = func(nodeID string, eC2Wrapper ec2API.EC2Wrapper, vpcID string) cleanup.ResourceCleaner {
					assert.Equal(t, "i-1234567890", nodeID)
					return f.mockResourceCleaner
				}
				f.mockResourceCleaner.EXPECT().DeleteLeakedResources().Times(1).Return(nil)
				f.mockFinalizerManager.EXPECT().
					RemoveFinalizers(gomock.Any(), gomock.Any(), config.NodeTerminationFinalizer).
					Return(nil)

			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
			},
		},
		{
			name: "verify CNINode managed by another controller is skipped entirely",
			args: args{
				mockNode: mockNodeWithLabel,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
					},
					Spec: v1alpha1.CNINodeSpec{
						ManagedBy: v1alpha1.ManagedByEKSAutoMode,
					},
				},
			},
			prepare: nil,
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
				// no tags, labels, or finalizer added by this controller
				assert.Empty(t, cniNode.Labels)
				assert.Empty(t, cniNode.Spec.Tags)
				assert.NotContains(t, cniNode.Finalizers, config.NodeTerminationFinalizer)
			},
		},
		{
			name: "verify empty managedBy is treated as vpc-resource-controller (backward compatibility)",
			args: args{
				mockNode: mockNodeWithLabel,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
						Labels: map[string]string{
							config.NodeLabelOS: "linux",
						},
					},
					Spec: v1alpha1.CNINodeSpec{
						Tags: map[string]string{
							config.VPCCNIClusterNameKey: mockClusterName,
						},
					},
				},
			},
			// This branch adds finalizers through the finalizer manager (master uses
			// controllerutil.AddFinalizer + patch); expecting the call proves the object
			// was reconciled as self-owned rather than skipped.
			prepare: func(f *fields) {
				f.mockFinalizerManager.EXPECT().
					AddFinalizers(gomock.Any(), gomock.Any(), config.NodeTerminationFinalizer).
					Return(nil)
			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
			},
		},
		{
			name: "verify finalizer is added when labels and tags are present",
			args: args{
				mockNode: mockNodeWithLabel,
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName,
						Labels: map[string]string{
							config.NodeLabelOS: "linux",
						},
					},
					Spec: v1alpha1.CNINodeSpec{
						Tags: map[string]string{
							config.VPCCNIClusterNameKey: mockClusterName,
						},
					},
				},
			},
			prepare: func(f *fields) {
				f.mockFinalizerManager.EXPECT().
					AddFinalizers(gomock.Any(), gomock.Any(), config.NodeTerminationFinalizer).
					Return(nil)
			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
			},
		},
		{
			name: "release the controller finalizer while another finalizer holds a replaced CNINode",
			args: args{
				mockNode: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   mockName,
						UID:    "uid-new",
						Labels: map[string]string{config.NodeLabelOS: config.OSLinux},
					},
					Spec: corev1.NodeSpec{ProviderID: "aws:///us-west-2a/i-new"},
				},
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name:              mockName,
						Labels:            map[string]string{config.NodeLabelOS: config.OSLinux},
						OwnerReferences:   []metav1.OwnerReference{{Kind: "Node", Name: mockName, UID: "uid-old"}},
						Finalizers:        []string{config.NodeTerminationFinalizer, "test.example/hold"},
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
					},
					Spec: v1alpha1.CNINodeSpec{
						Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}},
					},
				},
			},
			prepare: func(f *fields) {
				r := &f.mockCNINode.Reconciler
				r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, reconcile.Result{}, res, "the CNINode watch reports the deletion")
				assert.Equal(t, []string{"test.example/hold"}, cniNode.Finalizers)
				assert.Equal(t, []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}, cniNode.Spec.Features)
			},
		},
		{
			// After EC2 private-IP reuse, GC deletes the old instance's CNINode while a replacement Node with the same
			// name exists. Do not clean the replacement's resources; recreate the
			// CNINode with its features for the current Node.
			name: "verify CNINode of a replaced instance is recreated without cleanup",
			args: args{
				mockNode: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   mockName,
						UID:    "uid-new",
						Labels: map[string]string{config.NodeLabelOS: config.OSLinux},
					},
					Spec: corev1.NodeSpec{ProviderID: "aws:///us-west-2a/i-new"},
				},
				mockCNINode: &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name:              mockName,
						Labels:            map[string]string{config.NodeLabelOS: config.OSLinux},
						OwnerReferences:   []metav1.OwnerReference{{Kind: "Node", Name: mockName, UID: "uid-old"}},
						Finalizers:        []string{config.NodeTerminationFinalizer},
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
					},
					Spec: v1alpha1.CNINodeSpec{
						Tags: map[string]string{
							config.NetworkInterfaceNodeIDKey: "i-0old",
							"cost-center":                    "networking",
						},
						Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}},
					},
				},
			},
			prepare: func(f *fields) {
				r := &f.mockCNINode.Reconciler
				r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
				_, err := r.Reconcile(context.Background(), reconcileRequest)
				assert.NoError(t, err)
			},
			asserts: func(res reconcile.Result, err error, cniNode *v1alpha1.CNINode) {
				assert.NoError(t, err)
				assert.Equal(t, res, reconcile.Result{})
				assert.Equal(t, types.UID("uid-new"), cniNode.OwnerReferences[0].UID)
				assert.Equal(t, []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}, cniNode.Spec.Features)
				assert.Equal(t, []string{config.NodeTerminationFinalizer}, cniNode.Finalizers)
				assert.NotContains(t, cniNode.Spec.Tags, config.NetworkInterfaceNodeIDKey)
				assert.Equal(t, "networking", cniNode.Spec.Tags["cost-center"])
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			objs := []client.Object{tt.args.mockCNINode}
			if tt.args.mockNode != nil {
				objs = append(objs, tt.args.mockNode)
			}
			mock := NewCNINodeMock(ctrl, objs...)
			f := fields{
				mockResourceCleaner:  mock_cleanup.NewMockResourceCleaner(ctrl),
				mockK8sApi:           mock_k8s.NewMockK8sWrapper(ctrl),
				mockFinalizerManager: mock_k8s.NewMockFinalizerManager(ctrl),
				mockEC2API:           mock_api.NewMockEC2APIHelper(ctrl),
				mockCNINode:          mock,
			}
			mock.Reconciler.finalizerManager = f.mockFinalizerManager
			mock.Reconciler.k8sAPI = f.mockK8sApi
			if tt.prepare != nil {
				tt.prepare(&f)
			}
			res, err := mock.Reconciler.Reconcile(context.Background(), reconcileRequest)

			cniNode := &v1alpha1.CNINode{}
			getErr := mock.Reconciler.Client.Get(context.Background(), reconcileRequest.NamespacedName, cniNode)
			assert.NoError(t, getErr)

			if tt.asserts != nil {
				tt.asserts(res, err, cniNode)
			}
		})
	}
}

func TestCNINodeReconcile_CreatesCNINodeForNode(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	node := mockNodeWithLabel.DeepCopy()
	node.UID = "uid-current"
	mock := NewCNINodeMock(ctrl, node)
	mock.Reconciler.handoffs.Store(node.Name, cniNodeHandoff{
		nodeUID: node.UID,
		spec: v1alpha1.CNINodeSpec{
			Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}},
			Tags: map[string]string{
				config.NetworkInterfaceNodeIDKey: "i-0aaa",
				"team":                           "networking",
			},
		},
	})

	result, err := mock.Reconciler.Reconcile(context.Background(), reconcileRequest)
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	cniNode := &v1alpha1.CNINode{}
	assert.NoError(t, mock.Reconciler.Client.Get(context.Background(), reconcileRequest.NamespacedName, cniNode))
	assert.Len(t, cniNode.OwnerReferences, 1)
	assert.Equal(t, node.UID, cniNode.OwnerReferences[0].UID)
	assert.Nil(t, cniNode.OwnerReferences[0].BlockOwnerDeletion, "setting it needs the nodes/finalizers permission")
	assert.Equal(t, []string{config.NodeTerminationFinalizer}, cniNode.Finalizers)
	assert.Equal(t, mockClusterName, cniNode.Spec.Tags[config.VPCCNIClusterNameKey])
	assert.NotContains(t, cniNode.Spec.Tags, config.NetworkInterfaceNodeIDKey)
	assert.Equal(t, "networking", cniNode.Spec.Tags["team"])
	assert.Equal(t, []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}, cniNode.Spec.Features)
}

func TestCNINodeReconcile_TakesOverLiveCNINodeOfReplacedNode(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	node := mockNodeWithLabel.DeepCopy()
	node.UID = "uid-current" // its provider ID is not set yet
	cniNode := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{
			Name: node.Name, UID: "cninode-live",
			OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: node.Name, UID: "uid-replaced"}},
		},
		Spec: v1alpha1.CNINodeSpec{
			Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}},
			Tags:     map[string]string{config.NetworkInterfaceNodeIDKey: "i-replaced"},
		},
	}
	mock := NewCNINodeMock(ctrl, node, cniNode)

	result, err := mock.Reconciler.Reconcile(context.Background(), reconcileRequest)
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	actual := &v1alpha1.CNINode{}
	assert.NoError(t, mock.Reconciler.Client.Get(context.Background(), reconcileRequest.NamespacedName, actual))
	assert.Equal(t, node.UID, actual.OwnerReferences[0].UID)
	assert.Equal(t, cniNode.UID, actual.UID)
	assert.Equal(t, cniNode.Spec.Features, actual.Spec.Features)
	assert.NotContains(t, actual.Spec.Tags, config.NetworkInterfaceNodeIDKey)
}

func TestCNINodeReconcile_AutoModeNodeDoesNotCreateCNINode(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	node := mockNodeWithLabel.DeepCopy()
	node.Labels[utils.AutoComputeTypeLabelKey] = utils.AutoComputeTypeLabelValue
	mock := NewCNINodeMock(ctrl, node)

	result, err := mock.Reconciler.Reconcile(context.Background(), reconcileRequest)
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
	assert.Error(t, mock.Reconciler.Client.Get(context.Background(), reconcileRequest.NamespacedName, &v1alpha1.CNINode{}))
}

// Auto Mode cannot create its CNINode while our finalizer keeps the one of the standard node that had the name.
func TestCNINodeReconcile_AutoModeNodeReusesStandardNodeName(t *testing.T) {
	node := mockNodeWithLabel.DeepCopy()
	node.UID = "uid-auto"
	node.Labels[utils.AutoComputeTypeLabelKey] = utils.AutoComputeTypeLabelValue
	cniNode := &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{
		Name:            node.Name,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: node.Name, UID: "uid-standard"}},
		Finalizers:      []string{config.NodeTerminationFinalizer},
	}}
	r := &NewCNINodeMock(gomock.NewController(t), node, cniNode).Reconciler
	r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
	require.NoError(t, r.Delete(t.Context(), cniNode))
	for range 2 {
		_, err := r.Reconcile(t.Context(), reconcileRequest)
		require.NoError(t, err)
		require.True(t, apierrors.IsNotFound(r.Get(t.Context(), reconcileRequest.NamespacedName, &v1alpha1.CNINode{})))
	}
}

// deletedCNINode returns a reconciler for a CNINode in deletion that has a feature, and the given Node if it is not nil.
func deletedCNINode(t *testing.T, node *corev1.Node, otherFinalizers ...string) *CNINodeReconciler {
	t.Helper()
	cniNode := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{Name: mockName, Finalizers: append(otherFinalizers, config.NodeTerminationFinalizer)},
		Spec:       v1alpha1.CNINodeSpec{Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}},
	}
	r := &NewCNINodeMock(gomock.NewController(t), cniNode).Reconciler
	r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
	if node != nil {
		require.NoError(t, r.Create(t.Context(), node))
	}
	require.NoError(t, r.Delete(t.Context(), cniNode))
	return r
}

func nodeWithUID(uid types.UID) *corev1.Node {
	node := mockNodeWithLabel.DeepCopy()
	node.UID, node.ResourceVersion = uid, ""
	return node
}

func reconcileCNINode(t *testing.T, r *CNINodeReconciler) {
	t.Helper()
	_, err := r.Reconcile(t.Context(), reconcileRequest)
	require.NoError(t, err)
}

func recreatedFeatures(t *testing.T, r *CNINodeReconciler) []v1alpha1.Feature {
	t.Helper()
	created := &v1alpha1.CNINode{}
	require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, created))
	return created.Spec.Features
}

// The Node needs no provider ID for this.
func TestCNINodeReconcile_LiveNodeKeepsTheSpec(t *testing.T) {
	r := deletedCNINode(t, nodeWithUID("uid-live"))
	reconcileCNINode(t, r)
	reconcileCNINode(t, r)
	require.NotEmpty(t, recreatedFeatures(t, r))
}

// Security groups for pods can be off on the new instance, and its agent never removes a feature it did not publish.
func TestCNINodeReconcile_FeaturesStayWithTheirInstance(t *testing.T) {
	const current = "aws:///us-west-2a/i-current"
	for name, tc := range map[string]struct {
		providerID string
		owner      types.UID
		checkpoint *v1alpha1.NodeNetworkState
		want       bool
	}{
		"another instance": {current, "uid-replaced", &v1alpha1.NodeNetworkState{InstanceID: "i-replaced"}, false},
		"same instance":    {current, "uid-replaced", &v1alpha1.NodeNetworkState{InstanceID: "i-current"}, true},
		"no checkpoint":    {current, "uid-replaced", nil, true},
		"no provider ID":   {"", "uid-replaced", &v1alpha1.NodeNetworkState{InstanceID: "i-replaced"}, true},
		// The checkpoint still names the old instance until the trunk of the new one exists.
		"already taken over": {current, "uid-current", &v1alpha1.NodeNetworkState{InstanceID: "i-replaced"}, true},
	} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, deleted %t", name, deleted), func(t *testing.T) {
				node := nodeWithUID("uid-current")
				node.Spec.ProviderID = tc.providerID
				cniNode := &v1alpha1.CNINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: mockName, Finalizers: []string{config.NodeTerminationFinalizer},
						OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: mockName, UID: tc.owner}},
					},
					Spec: v1alpha1.CNINodeSpec{
						Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}},
						Tags:     map[string]string{"team": "networking"},
					},
					Status: v1alpha1.CNINodeStatus{NodeNetworkState: tc.checkpoint},
				}
				r := &NewCNINodeMock(gomock.NewController(t), node, cniNode).Reconciler
				r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
				if deleted {
					require.NoError(t, r.Delete(t.Context(), cniNode))
				}
				reconcileCNINode(t, r)
				reconcileCNINode(t, r)

				require.Equal(t, tc.want, len(recreatedFeatures(t, r)) > 0)
				if tc.providerID != "" {
					require.Equal(t, tc.want, managedByNodeManager(t, r))
				}
				actual := &v1alpha1.CNINode{}
				require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, actual))
				require.Equal(t, node.UID, actual.OwnerReferences[0].UID)
				require.Equal(t, "networking", actual.Spec.Tags["team"])
			})
		}
	}
}

// managedByNodeManager reports whether the node manager selects the Node, which gives it a trunk
func managedByNodeManager(t *testing.T, r *CNINodeReconciler) bool {
	t.Helper()
	ctrl := gomock.NewController(t)
	k8sAPI := mock_k8s.NewMockK8sWrapper(ctrl)
	k8sAPI.EXPECT().GetNode(mockName).DoAndReturn(func(name string) (*corev1.Node, error) {
		node := &corev1.Node{}
		return node, r.Get(t.Context(), types.NamespacedName{Name: name}, node)
	}).AnyTimes()
	k8sAPI.EXPECT().GetCNINode(gomock.Any()).DoAndReturn(func(name types.NamespacedName) (*v1alpha1.CNINode, error) {
		cniNode := &v1alpha1.CNINode{}
		return cniNode, r.Get(t.Context(), name, cniNode)
	}).AnyTimes()
	worker := mock_worker.NewMockWorker(ctrl)
	worker.EXPECT().StartWorkerPool(gomock.Any()).Return(nil)
	worker.EXPECT().SubmitJob(gomock.Any()).AnyTimes()
	nodes, err := manager.NewNodeManager(zap.New(), nil, api.Wrapper{K8sAPI: k8sAPI}, worker, nil, mockClusterName, "",
		healthz.NewHealthzHandler(5))
	require.NoError(t, err)
	require.NoError(t, nodes.AddNode(mockName))
	node, found := nodes.GetNode(mockName)
	require.True(t, found)
	return node.IsManaged()
}

// The finalizer manager reads the CNINode again and can find the one of another controller.
func TestCNINodeReconcile_RefreshDoesNotChangeTheSavedSpec(t *testing.T) {
	r := deletedCNINode(t, nodeWithUID("uid-live"))
	r.finalizerManager = k8s.NewDefaultFinalizerManager(
		interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				replaced := obj.(*v1alpha1.CNINode)
				replaced.UID = "uid-of-another"
				replaced.Spec.ManagedBy = v1alpha1.ManagedByEKSAutoMode
				replaced.Spec.Features[0].Name = "another"
				return nil
			},
		}), r.log)
	_, err := r.Reconcile(t.Context(), reconcileRequest)
	require.ErrorContains(t, err, "was replaced")

	deleted := &v1alpha1.CNINode{}
	require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, deleted))
	deleted.Finalizers = nil
	require.NoError(t, r.Update(t.Context(), deleted))
	reconcileCNINode(t, r)
	require.Equal(t, []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}, recreatedFeatures(t, r))
	require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, deleted))
	require.Empty(t, deleted.Spec.ManagedBy)
}

// The API server can release the finalizer although the client gets an error.
func TestCNINodeReconcile_LostFinalizerResponseKeepsTheSpec(t *testing.T) {
	r := deletedCNINode(t, nodeWithUID("uid-live"))
	r.finalizerManager = k8s.NewDefaultFinalizerManager(
		interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				require.NoError(t, c.Patch(ctx, obj, patch, opts...))
				return errors.New("response lost")
			},
		}), r.log)
	_, err := r.Reconcile(t.Context(), reconcileRequest)
	require.ErrorContains(t, err, "response lost")
	reconcileCNINode(t, r)
	require.NotEmpty(t, recreatedFeatures(t, r))
}

// A Node that was not there when the CNINode was finalized can have security groups for pods turned off, and its agent
// never removes a feature it did not publish.
func TestCNINodeReconcile_LaterNodeDoesNotInheritTheSpec(t *testing.T) {
	later := nodeWithUID("uid-later")
	later.Spec.ProviderID = "aws:///us-west-2a/i-later"
	for name, live := range map[string]*corev1.Node{"no Node": nil, "another Node": nodeWithUID("uid-live")} {
		t.Run(name+" at finalization", func(t *testing.T) {
			r := deletedCNINode(t, live)
			reconcileCNINode(t, r)
			if live != nil {
				require.NoError(t, r.Delete(t.Context(), live))
			}
			require.NoError(t, r.Create(t.Context(), later.DeepCopy()))
			reconcileCNINode(t, r)
			require.Empty(t, recreatedFeatures(t, r))
		})
	}
	t.Run("another finalizer keeps the CNINode until the Node registers", func(t *testing.T) {
		r := deletedCNINode(t, nil, "test.example/hold")
		reconcileCNINode(t, r)
		require.NoError(t, r.Create(t.Context(), later.DeepCopy()))
		reconcileCNINode(t, r)
		held := &v1alpha1.CNINode{}
		require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, held))
		held.Finalizers = nil
		require.NoError(t, r.Update(t.Context(), held))
		reconcileCNINode(t, r)
		require.Empty(t, recreatedFeatures(t, r))
	})
}

// Another finalizer still holds the CNINode after this controller released its own, and a new leader has no handoff.
func TestCNINodeReconcile_NewLeaderHandsOverAHeldSpec(t *testing.T) {
	for uid, want := range map[types.UID]bool{"uid-owner": true, "uid-later": false} {
		t.Run(string(uid), func(t *testing.T) {
			cniNode := &v1alpha1.CNINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: mockName, Finalizers: []string{"test.example/hold"},
					OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: mockName, UID: "uid-owner"}},
				},
				Spec: v1alpha1.CNINodeSpec{Features: []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}}},
			}
			r := &NewCNINodeMock(gomock.NewController(t), nodeWithUID(uid), cniNode).Reconciler
			r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
			require.NoError(t, r.Delete(t.Context(), cniNode))
			reconcileCNINode(t, r)
			require.NoError(t, r.Get(t.Context(), reconcileRequest.NamespacedName, cniNode))
			cniNode.Finalizers = nil
			require.NoError(t, r.Update(t.Context(), cniNode))
			reconcileCNINode(t, r)
			require.Equal(t, want, len(recreatedFeatures(t, r)) > 0)
		})
	}
}

func TestCNINodeReconcile_LeavesNoHandoffBehind(t *testing.T) {
	saved := func(r *CNINodeReconciler) bool { _, ok := r.handoffs.Load(mockName); return ok }
	t.Run("Node gone", func(t *testing.T) {
		live := nodeWithUID("uid-live")
		r := deletedCNINode(t, live)
		reconcileCNINode(t, r)
		require.True(t, saved(r))
		require.NoError(t, r.Delete(t.Context(), live))
		reconcileCNINode(t, r)
		require.False(t, saved(r))
	})
	t.Run("CNINode of another manager", func(t *testing.T) {
		r := deletedCNINode(t, nodeWithUID("uid-live"))
		reconcileCNINode(t, r)
		require.True(t, saved(r))
		require.NoError(t, r.Create(t.Context(), &v1alpha1.CNINode{
			ObjectMeta: metav1.ObjectMeta{Name: mockName}, Spec: v1alpha1.CNINodeSpec{ManagedBy: v1alpha1.ManagedByEKSAutoMode},
		}))
		reconcileCNINode(t, r)
		require.False(t, saved(r))
	})
}

// An informer that missed a deletion while its watch was interrupted reports the replacement as an Update.
func TestNodeReplacedDuringWatchInterruptionIsReconciled(t *testing.T) {
	auto := mockNodeWithLabel.DeepCopy()
	auto.UID = "uid-auto"
	auto.Labels[utils.AutoComputeTypeLabelKey] = utils.AutoComputeTypeLabelValue
	standard := mockNodeWithLabel.DeepCopy()
	standard.UID = "uid-standard"
	for _, tc := range []struct {
		name     string
		from, to *corev1.Node
		want     bool
	}{
		{"Auto Mode Node replaced by a standard one", auto, standard, true},
		{"standard Node replaced by an Auto Mode one", standard, auto, false},
		{"same Node", standard, standard.DeepCopy(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, standardNodeJoined.Update(event.UpdateEvent{ObjectOld: tc.from, ObjectNew: tc.to}))
		})
	}
}

// The API server can create the CNINode although the client gets an error. The spec saved for it is then not needed.
func TestCNINodeReconcile_LostCreateResponseDropsTheHandoff(t *testing.T) {
	node := mockNodeWithLabel.DeepCopy()
	node.UID, node.ResourceVersion = "uid-current", ""
	r := &NewCNINodeMock(gomock.NewController(t), node).Reconciler
	created := r.Client
	r.Client = interceptor.NewClient(created.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			require.NoError(t, c.Create(ctx, obj, opts...))
			return errors.New("response lost")
		},
	})
	r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
	r.handoffs.Store(node.Name, cniNodeHandoff{})
	_, err := r.Reconcile(t.Context(), reconcileRequest)
	require.ErrorContains(t, err, "response lost")
	_, err = r.Reconcile(t.Context(), reconcileRequest)
	require.NoError(t, err)
	_, saved := r.handoffs.Load(node.Name)
	require.False(t, saved)
}

func TestSkipCNINodeCreationForTerminatingNode(t *testing.T) {
	node := mockNodeWithLabel.DeepCopy()
	now := metav1.Now()
	node.DeletionTimestamp = &now
	node.Finalizers = []string{"example.com/hold"}
	r := &NewCNINodeMock(gomock.NewController(t), node).Reconciler
	_, err := r.Reconcile(context.Background(), reconcileRequest)
	assert.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(r.Get(context.Background(), reconcileRequest.NamespacedName, &v1alpha1.CNINode{})))
}

func TestCNINodeReconcile_PreservesSpecDuringRepair(t *testing.T) {
	ctx := t.Context()
	node := mockNodeWithLabel.DeepCopy()
	node.UID = "uid-current"
	node.Spec.ProviderID = "aws:///us-west-2a/i-current"
	original := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{
			Name: node.Name, UID: "cninode-before",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(node, corev1.SchemeGroupVersion.WithKind("Node"))},
			Finalizers:      []string{config.NodeTerminationFinalizer},
		},
		Spec: v1alpha1.CNINodeSpec{
			Features:  []v1alpha1.Feature{{Name: v1alpha1.SecurityGroupsForPods}, {Name: v1alpha1.CustomNetworking, Value: "zone-a"}},
			Tags:      map[string]string{config.VPCCNIClusterNameKey: mockClusterName, "team": "networking"},
			ManagedBy: v1alpha1.ManagedByVPCResourceController,
		},
	}
	r := &NewCNINodeMock(gomock.NewController(t), node, original).Reconciler
	r.finalizerManager = k8s.NewDefaultFinalizerManager(r.Client, r.log)
	require.NoError(t, r.Delete(ctx, original))
	_, err := r.Reconcile(ctx, reconcileRequest)
	require.NoError(t, err)
	actual := &v1alpha1.CNINode{}
	require.True(t, apierrors.IsNotFound(r.Get(ctx, reconcileRequest.NamespacedName, actual)))
	_, err = r.Reconcile(ctx, reconcileRequest)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, reconcileRequest.NamespacedName, actual))
	assert.True(t, metav1.IsControlledBy(actual, node))
	assert.Equal(t, original.Spec, actual.Spec)
	_, err = r.Reconcile(ctx, reconcileRequest)
	require.NoError(t, err)
	_, saved := r.handoffs.Load(node.Name)
	assert.False(t, saved)
}
