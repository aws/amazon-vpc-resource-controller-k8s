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

package branch

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	rcv1alpha1 "github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	mock_ec2 "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2"
	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_pod "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s/pod"
	mock_trunk "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/provider/branch/trunk"
	mock_utils "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/utils"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/vpc"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/cooldown"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/trunk"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sCtrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	NodeName = "test-node"

	MockPodName1      = "pod_name"
	MockPodNamespace1 = "pod_namespace"
	PodUID1           = "uid-1"
	MockPodUID1       = types.UID("uid-1")

	MockPod1 = &v1.Pod{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			UID:         MockPodUID1,
			Name:        MockPodName1,
			Namespace:   MockPodNamespace1,
			Annotations: make(map[string]string),
		},
		Spec:   v1.PodSpec{NodeName: NodeName},
		Status: v1.PodStatus{},
	}

	SecurityGroups = []string{"sg-1", "sg-2"}

	EniDetails = []*trunk.ENIDetails{{ID: "test-id"}}

	MockError = fmt.Errorf("mock error")

	// Two registrations of one instance.
	registration        = ec2.NewEC2Instance(NodeName, restoredInstanceID, config.OSLinux, logr.Discard())
	earlierRegistration = ec2.NewEC2Instance(NodeName, restoredInstanceID, config.OSLinux, logr.Discard())
	ctx                 = context.TODO()
)

// getProviderAndMockK8sWrapperAndHelper returns the mock provider along with the k8s wrapper and helper
func getProviderAndMocks(ctrl *gomock.Controller) (branchENIProvider, *mock_pod.MockPodClientAPIWrapper,
	*mock_utils.MockSecurityGroupForPodsAPI, *mock_k8s.MockK8sWrapper) {
	log := zap.New(zap.UseDevMode(true)).WithName("branch provider")
	mockPodAPI := mock_pod.NewMockPodClientAPIWrapper(ctrl)
	mockSGPAPI := mock_utils.NewMockSecurityGroupForPodsAPI(ctrl)
	mockK8sAPI := mock_k8s.NewMockK8sWrapper(ctrl)

	return branchENIProvider{
		apiWrapper: api.Wrapper{
			PodAPI: mockPodAPI,
			SGPAPI: mockSGPAPI,
			K8sAPI: mockK8sAPI,
		},
		log:              log,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
		ctx:              ctx,
	}, mockPodAPI, mockSGPAPI, mockK8sAPI
}

// getProviderAndMockK8sWrapper returns the mock provider along with the k8s wrapper
func getProviderAndMockK8sWrapper(ctrl *gomock.Controller) (branchENIProvider, *mock_k8s.MockK8sWrapper) {
	log := zap.New(zap.UseDevMode(true)).WithName("branch provider")
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)

	return branchENIProvider{
		apiWrapper: api.Wrapper{
			K8sAPI: mockK8sWrapper,
		},
		log:              log,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
	}, mockK8sWrapper
}

func getProviderWithMockWorker(ctrl *gomock.Controller) (branchENIProvider, *mock_worker.MockWorker) {
	mockWorker := mock_worker.NewMockWorker(ctrl)
	return branchENIProvider{
		log:              zap.New(zap.UseDevMode(true)).WithName("branch provider"),
		workerPool:       mockWorker,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
	}, mockWorker
}

func initCooldown(t *testing.T) {
	k8sAPI := mock_k8s.NewMockK8sWrapper(gomock.NewController(t))
	k8sAPI.EXPECT().GetConfigMap(gomock.Any(), gomock.Any()).Return(&v1.ConfigMap{}, nil)
	cooldown.InitCoolDownPeriod(k8sAPI, zap.New())
}

func getProvider() branchENIProvider {
	log := zap.New(zap.UseDevMode(true)).WithName("branch provider")
	return branchENIProvider{
		log:              log,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
	}
}

func cacheCurrentTrunk(t *testing.T, provider *branchENIProvider, current *mock_trunk.MockTrunkENI) {
	t.Helper()
	current.EXPECT().InstanceID().Return(restoredInstanceID).AnyTimes()
	provider.addTrunkToCache(NodeName, nil, current)
	provider.apiWrapper.K8sAPI.(*mock_k8s.MockK8sWrapper).EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, restoredInstanceID), nil).AnyTimes()
}

func writePrometheusMetric(t *testing.T, metric prometheus.Metric) *dto.Metric {
	t.Helper()
	value := &dto.Metric{}
	assert.NoError(t, metric.Write(value))
	return value
}

func prepareWithPods(
	t *testing.T,
	wantPods []v1.Pod,
	result error,
) func(func() ([]v1.Pod, error)) (ec2.EC2Instance, error) {
	t.Helper()
	return func(listRunningPods func() ([]v1.Pod, error)) (ec2.EC2Instance, error) {
		pods, err := listRunningPods()
		assert.NoError(t, err)
		assert.Equal(t, wantPods, pods)
		return nil, result
	}
}

func branchEligibleNode(nodeName, instanceID string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Labels: map[string]string{
				config.NodeLabelOS:           config.OSLinux,
				v1.LabelInstanceTypeStable:   "m5.large",
				config.HasTrunkAttachedLabel: config.BooleanTrue,
			},
		},
		Spec: v1.NodeSpec{ProviderID: "aws:///us-west-2a/" + instanceID},
	}
}

func restoredNodeForTest(nodeName, instanceID string) restoredNode {
	return restoredNode{
		name:         nodeName,
		instanceID:   instanceID,
		instanceType: "m5.large",
	}
}

func prepareInitResourceSuccess(
	ctrl *gomock.Controller,
	checkpointErr error,
) (*branchENIProvider, *mock_ec2.MockEC2Instance, rcv1alpha1.NodeNetworkState, string) {
	instanceID := "i-00000000000000000"
	subnetID := "subnet-00000000000000000"
	trunkENIID := "eni-00000000000000000"
	securityGroups := []string{"sg-00000000000000000"}
	freeIndex := int32(2)
	state := rcv1alpha1.NodeNetworkState{
		InstanceID:   instanceID,
		InstanceType: "m5.large",
		SubnetID:     subnetID,
	}

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockEC2API := mock_api.NewMockEC2APIHelper(ctrl)
	mockK8sAPI := mock_k8s.NewMockK8sWrapper(ctrl)
	mockPodAPI := mock_pod.NewMockPodClientAPIWrapper(ctrl)
	mockWorker := mock_worker.NewMockWorker(ctrl)
	provider := branchENIProvider{
		apiWrapper: api.Wrapper{
			EC2API: mockEC2API,
			K8sAPI: mockK8sAPI,
			PodAPI: mockPodAPI,
		},
		log:              zap.New(zap.UseDevMode(true)).WithName("branch provider"),
		workerPool:       mockWorker,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
	}

	mockInstance.EXPECT().Name().Return(NodeName)
	mockInstance.EXPECT().RestoredTrunkENIID().Return("").AnyTimes()
	mockInstance.EXPECT().InstanceID().Return(instanceID).AnyTimes()
	mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
	mockInstance.EXPECT().TakeNetworkInterfaces().Return(nil)
	mockEC2API.EXPECT().GetInstanceNetworkInterface(&instanceID).
		Return([]ec2types.InstanceNetworkInterface{{InterfaceType: aws.String("interface")}}, nil)
	mockInstance.EXPECT().GetHighestUnusedDeviceIndex().Return(freeIndex, nil)
	mockInstance.EXPECT().SubnetID().Return(subnetID)
	mockInstance.EXPECT().CurrentInstanceSecurityGroups().Return(securityGroups)
	mockEC2API.EXPECT().CreateAndAttachNetworkInterface(
		&instanceID,
		&subnetID,
		securityGroups,
		gomock.Any(),
		&freeIndex,
		gomock.Any(),
		gomock.Any(),
		nil,
		nil,
	).Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String(trunkENIID)}, nil)
	mockInstance.EXPECT().BuildNodeNetworkState().Return(state)
	mockK8sAPI.EXPECT().PatchCNINodeCheckpoint(NodeName, state, trunkENIID).Return(checkpointErr)
	mockWorker.EXPECT().SubmitJob(worker.NewOnDemandProcessDeleteQueueJob(NodeName, instanceID))
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: NodeName},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/" + instanceID},
	}
	mockK8sAPI.EXPECT().GetNode(NodeName).Return(node, nil).AnyTimes()
	mockK8sAPI.EXPECT().BroadcastEvent(
		gomock.Any(),
		utils.NodeTrunkInitiatedReason,
		"The node has trunk interface initialized successfully",
		v1.EventTypeNormal,
	)

	return &provider, mockInstance, state, trunkENIID
}

func TestBranchENIProvider_InitResourcePatchesCheckpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, mockInstance, _, _ := prepareInitResourceSuccess(ctrl, nil)

	assert.NoError(t, provider.InitResource(mockInstance))
}

func TestBranchENIProvider_InitResourceCheckpointFailureIsBestEffort(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, mockInstance, _, _ := prepareInitResourceSuccess(ctrl, MockError)
	assert.Contains(
		t,
		cniNodeCheckpointPersistErrCount.Desc().String(),
		`fqName: "cninode_checkpoint_persist_error_total"`,
	)
	before := checkpointPersistErrorCount(t)

	assert.NoError(t, provider.InitResource(mockInstance))
	assert.Equal(t, before+1, checkpointPersistErrorCount(t))
}

func TestBranchENIProvider_InitResourceRejectsMissingInstanceID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()
	instance := mock_ec2.NewMockEC2Instance(ctrl)
	instance.EXPECT().Name().Return(NodeName)
	instance.EXPECT().InstanceID().Return("")

	err := provider.InitResource(instance)

	assert.ErrorIs(t, err, ErrMissingInstanceID)
}

func TestBranchENIProvider_InitResourceRestoredCheckpointPersistsCheckpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, mockK8sAPI := getProviderAndMocks(ctrl)
	mockWorker := mock_worker.NewMockWorker(ctrl)
	provider.workerPool = mockWorker
	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	trunkENIID := "eni-00000000000000000"
	state := rcv1alpha1.NodeNetworkState{InstanceID: "i-00000000000000000", InstanceType: "m5.large"}

	mockInstance.EXPECT().Name().Return(NodeName)
	mockInstance.EXPECT().RestoredTrunkENIID().Return(trunkENIID).AnyTimes()
	mockInstance.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
	mockInstance.EXPECT().BuildNodeNetworkState().Return(state)
	mockK8sAPI.EXPECT().PatchCNINodeCheckpoint(NodeName, state, trunkENIID).Return(nil)
	mockWorker.EXPECT().SubmitJob(worker.NewOnDemandProcessDeleteQueueJob(NodeName, state.InstanceID))
	mockK8sAPI.EXPECT().GetNode(NodeName).Return(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: NodeName}}, nil)
	mockK8sAPI.EXPECT().BroadcastEvent(gomock.Any(), utils.NodeTrunkInitiatedReason,
		"The node has trunk interface initialized successfully", v1.EventTypeNormal)

	assert.NoError(t, provider.InitResource(mockInstance))
}

// A cold-init fallback rewrites the checkpoint; a failed write is counted but does not block allocation.
func TestBranchENIProvider_RestoredTrunkFallbackRewritesCheckpoint(t *testing.T) {
	for _, patchErr := range []error{nil, MockError} {
		t.Run(fmt.Sprintf("patch error %v", patchErr), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockPodAPI, _, mockK8sAPI := getProviderAndMocks(ctrl)
			mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			cacheCurrentTrunk(t, &provider, fakeTrunk)
			state := rcv1alpha1.NodeNetworkState{InstanceID: "i-current"}
			pods := []v1.Pod{*MockPod1}
			trunkENIID := "eni-current-trunk"
			persistErrorsBefore := checkpointPersistErrorCount(t)

			mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(pods, nil)
			fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
				DoAndReturn(func(listPods func() ([]v1.Pod, error)) (ec2.EC2Instance, error) {
					observed, err := listPods()
					assert.NoError(t, err)
					assert.Equal(t, pods, observed)
					return mockInstance, nil
				})
			gomock.InOrder(
				mockInstance.EXPECT().BuildNodeNetworkState().Return(state),
				fakeTrunk.EXPECT().TrunkENIID().Return(trunkENIID),
				mockK8sAPI.EXPECT().PatchCNINodeCheckpoint(NodeName, state, trunkENIID).Return(patchErr),
			)

			assert.NoError(t, provider.prepareTrunkForAllocation(NodeName, fakeTrunk))
			wantErrors := persistErrorsBefore
			if patchErr != nil {
				wantErrors++
			}
			assert.Equal(t, wantErrors, checkpointPersistErrorCount(t))
		})
	}
}

// A cold fallback still in flight when DeleteNode clears the checkpoint must not write it back.
func TestBranchENIProvider_FallbackAfterDeleteNodeKeepsCheckpointCleared(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, mockPodAPI, _, mockK8sAPI := getProviderAndMocks(ctrl)
	provider.apiWrapper.K8sAPI.(*mock_k8s.MockK8sWrapper).EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, restoredInstanceID), nil).AnyTimes()
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	provider.trunksByInstance["i-0deleted"] = trunkRegistration{NodeName, registration, fakeTrunk}

	mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
	mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, "i-0deleted").Return(nil)
	fakeTrunk.EXPECT().InstanceID().Return("i-0deleted").AnyTimes()
	fakeTrunk.EXPECT().NeedsPreparation().Return(false).AnyTimes()
	fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
		DoAndReturn(func(listPods func() ([]v1.Pod, error)) (ec2.EC2Instance, error) {
			_, err := listPods()
			assert.NoError(t, err)
			_, err = provider.DeleteNode(NodeName, "i-0deleted", registration)
			assert.NoError(t, err)
			return mock_ec2.NewMockEC2Instance(ctrl), nil
		})

	assert.NoError(t, provider.prepareTrunkForAllocation(NodeName, fakeTrunk))
}

func checkpointPersistErrorCount(t *testing.T) float64 {
	t.Helper()
	return writePrometheusMetric(t, cniNodeCheckpointPersistErrCount).GetCounter().GetValue()
}

// TestBranchENIProvider_getTrunkFromCache tests Trunk ENI is returned when the trunk is present in the cache
func TestBranchENIProvider_getTrunkFromCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, _ := getProviderAndMockK8sWrapper(ctrl)
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	cacheCurrentTrunk(t, &provider, fakeTrunk)

	trunkENI, present := provider.getTrunkFromCache(NodeName)
	assert.True(t, present)
	assert.Equal(t, fakeTrunk, trunkENI)
}

// TestBranchENIProvider_getTrunkFromCache_NotExist tests that false is returned when Trunk ENI doesn't exists in the cache
func TestBranchENIProvider_getTrunkFromCache_NotExist(t *testing.T) {
	provider, kube := getProviderAndMockK8sWrapper(gomock.NewController(t))
	kube.EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, restoredInstanceID), nil)

	trunkENI, present := provider.getTrunkFromCache(NodeName)
	assert.False(t, present)
	assert.Nil(t, trunkENI)
}

// De-initializing a node clears its checkpoint, so a node that becomes managed again cold-inits. A CNINode already
// deleted with its node is no failure; any other failed clear is counted and retried by a clear-only job, since the
// trunk is already gone from the cache.
func TestBranchENIProvider_DeleteNodeClearsTheCheckpoint(t *testing.T) {
	tests := map[string]struct {
		clearErr   error
		wantCounts float64
		wantRetry  bool
	}{
		"cleared":         {},
		"CNINode missing": {clearErr: apierrors.NewNotFound(schema.GroupResource{Resource: "cninodes"}, NodeName)},
		"clear failed":    {clearErr: apierrors.NewServiceUnavailable("apiserver unavailable"), wantCounts: 1, wantRetry: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockK8sAPI := getProviderAndMockK8sWrapper(ctrl)
			mockWorker := mock_worker.NewMockWorker(ctrl)
			provider.workerPool = mockWorker
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			fakeTrunk.EXPECT().InstanceID().Return("i-0deleted").AnyTimes()
			fakeTrunk.EXPECT().NeedsPreparation().Return(false).AnyTimes()
			provider.trunksByInstance["i-0deleted"] = trunkRegistration{NodeName, registration, fakeTrunk}
			mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, "i-0deleted").Return(test.clearErr)
			if test.wantRetry {
				mockWorker.EXPECT().SubmitJobAfter(worker.NewOnDemandClearCheckpointJob(NodeName, "i-0deleted"), checkpointClearRetryPeriod)
			}
			failuresBefore := checkpointPersistErrorCount(t)

			result, err := provider.DeleteNode(NodeName, "i-0deleted", registration)

			assert.NoError(t, err)
			assert.Equal(t, k8sCtrl.Result{}, result)
			assert.NotContains(t, provider.trunksByInstance, "i-0deleted")
			assert.Equal(t, failuresBefore+test.wantCounts, checkpointPersistErrorCount(t))
		})
	}
}

// Dropping an unprepared trunk whose branch ENIs still wait in the delete queue hands those ENIs to the cluster ENI
// cleaner's hour-scale schedule. The drop_unprepared_trunk counter makes that visible; it is not an error.
func TestBranchENIProvider_DeleteNodeCountsDroppedUnpreparedTrunk(t *testing.T) {
	tests := map[string]struct {
		needsPreparation bool
		pendingDeletions bool
		wantCount        float64
	}{
		"unprepared with queued ENIs is counted": {needsPreparation: true, pendingDeletions: true, wantCount: 1},
		"prepared trunk is not counted":          {pendingDeletions: true},
		"nothing queued is not counted":          {needsPreparation: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockK8sAPI := getProviderAndMockK8sWrapper(ctrl)
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			fakeTrunk.EXPECT().InstanceID().Return("i-0deleted").AnyTimes()
			fakeTrunk.EXPECT().NeedsPreparation().Return(test.needsPreparation).AnyTimes()
			fakeTrunk.EXPECT().HasPendingDeletions().Return(test.pendingDeletions).AnyTimes()
			provider.trunksByInstance["i-0deleted"] = trunkRegistration{NodeName, registration, fakeTrunk}
			mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, "i-0deleted").Return(nil)
			counter := unpreparedTrunkDroppedCount
			before := writePrometheusMetric(t, counter).GetCounter().GetValue()

			_, err := provider.DeleteNode(NodeName, "i-0deleted", registration)

			assert.NoError(t, err)
			assert.Equal(t, before+test.wantCount, writePrometheusMetric(t, counter).GetCounter().GetValue())
		})
	}
}

// A delete for an instance with no cached trunk has nothing to do: the controller restarted since the delete was
// scheduled, or a second delete was armed for the same instance. It must not fail, or the worker retries it five
// times and counts it in jobs_failed_count.
func TestBranchENIProvider_DeleteNodeIgnoresMissingTrunk(t *testing.T) {
	provider := getProvider()

	result, err := provider.DeleteNode(NodeName, "i-0gone", nil)

	assert.NoError(t, err)
	assert.Equal(t, k8sCtrl.Result{}, result)
}

// DeleteNode without the instance it was scheduled for must not fall back to a name lookup: the name could resolve
// the trunk of a replacement instance that reused the node name.
func TestBranchENIProvider_DeleteNodeRequiresInstanceID(t *testing.T) {
	provider := getProvider()

	_, err := provider.DeleteNode(NodeName, "", nil)

	assert.ErrorIs(t, err, ErrMissingInstanceID)
}

// The clear-only job retries until the clear succeeds, and stops once the node is managed again, because that
// node's initialization wrote a fresh checkpoint.
func TestBranchENIProvider_ClearCheckpointJob(t *testing.T) {
	tests := map[string]struct {
		managedAgain bool
		clearErr     error
		wantRequeue  bool
	}{
		"clear succeeds":       {},
		"clear fails again":    {clearErr: apierrors.NewForbidden(schema.GroupResource{Resource: "cninodes"}, NodeName, nil), wantRequeue: true},
		"node managed again":   {managedAgain: true},
		"CNINode already gone": {clearErr: apierrors.NewNotFound(schema.GroupResource{Resource: "cninodes"}, NodeName)},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockK8sAPI := getProviderAndMockK8sWrapper(ctrl)
			if test.managedAgain {
				provider.trunksByInstance["i-0deleted"] = trunkRegistration{NodeName, nil, mock_trunk.NewMockTrunkENI(ctrl)}
			} else {
				mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, "i-0deleted").Return(test.clearErr)
			}

			result, err := provider.ProcessAsyncJob(worker.NewOnDemandClearCheckpointJob(NodeName, "i-0deleted"))

			assert.NoError(t, err)
			want := k8sCtrl.Result{}
			if test.wantRequeue {
				want = k8sCtrl.Result{RequeueAfter: checkpointClearRetryPeriod, Requeue: true}
			}
			assert.Equal(t, want, result)
		})
	}
}

// TestBranchENIProvider_removeTrunkIfCurrent tests that the registration is removed when it still holds the
// exact trunk the delete was scheduled for
func TestBranchENIProvider_removeTrunkIfCurrent(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	fakeTrunk.EXPECT().InstanceID().Return(restoredInstanceID)
	provider.addTrunkToCache(NodeName, registration, fakeTrunk)
	assert.Equal(t, fakeTrunk, provider.removeTrunkIfCurrent(NodeName, restoredInstanceID, registration))
	_, err := provider.DeleteBranchUsedByPods(NodeName, PodUID1)
	assert.NoError(t, err)

	_, ok := provider.trunksByInstance[restoredInstanceID]
	assert.False(t, ok)
}

// TestBranchENIProvider_removeTrunkIfCurrent_TrunkOfNewInstance tests that removing the trunk of a replaced
// instance keeps the trunk a new instance with the same node name cached in the meantime
func TestBranchENIProvider_removeTrunkIfCurrent_TrunkOfNewInstance(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	newTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	newTrunk.EXPECT().InstanceID().Return("i-new")
	provider.addTrunkToCache(NodeName, registration, newTrunk)
	assert.Nil(t, provider.removeTrunkIfCurrent(NodeName, "i-old", earlierRegistration))

	assert.Equal(t, newTrunk, provider.trunksByInstance["i-new"].trunk)
}

// TestBranchENIProvider_removeTrunkIfCurrent_Superseded tests that a delete scheduled for a previous trunk object
// leaves a re-initialized registration of the same instance untouched (issue #733)
func TestBranchENIProvider_removeTrunkIfCurrent_Superseded(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	newTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	newTrunk.EXPECT().InstanceID().Return(restoredInstanceID)
	provider.addTrunkToCache(NodeName, registration, newTrunk)

	assert.Nil(t, provider.removeTrunkIfCurrent(NodeName, restoredInstanceID, earlierRegistration))
	assert.Equal(t, newTrunk, provider.trunksByInstance[restoredInstanceID].trunk)

	// A defensive call without a trunk is a no-op.
	assert.Nil(t, provider.removeTrunkIfCurrent(NodeName, restoredInstanceID, nil))
	assert.Equal(t, newTrunk, provider.trunksByInstance[restoredInstanceID].trunk)
}

// TestBranchENIProvider_addTrunkToCache tests entry is added to cache
func TestBranchENIProvider_addTrunkToCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	fakeTrunk.EXPECT().InstanceID().Return(restoredInstanceID)
	provider.addTrunkToCache(NodeName, nil, fakeTrunk)

	trunkENI, ok := provider.getRegisteredTrunk(NodeName, restoredInstanceID)

	assert.True(t, ok)
	assert.Equal(t, fakeTrunk, trunkENI)
}

// TestBranchENIProvider_addTrunkToCache_SameInstance tests that re-adding the same instance replaces the
// previous registration with the fresh object, so a pending delete keyed to the old object no-ops
func TestBranchENIProvider_addTrunkToCache_SameInstance(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().InstanceID().Return(restoredInstanceID).AnyTimes()
	newTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	newTrunk.EXPECT().InstanceID().Return(restoredInstanceID).AnyTimes()
	provider.trunksByInstance[restoredInstanceID] = trunkRegistration{NodeName, nil, oldTrunk}
	provider.trunksByNode[NodeName] = []trunk.TrunkENI{oldTrunk}

	provider.addTrunkToCache(NodeName, nil, newTrunk)

	assert.Equal(t, newTrunk, provider.trunksByInstance[restoredInstanceID].trunk)
	assert.Equal(t, []trunk.TrunkENI{newTrunk}, provider.trunksByNode[NodeName])
}

// TestBranchENIProvider_addTrunkToCache_ReplacedInstance keeps both trunks while the earlier instance is cleaned up.
func TestBranchENIProvider_addTrunkToCache_ReplacedInstance(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().InstanceID().Return("i-0old").AnyTimes()
	newTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	newTrunk.EXPECT().InstanceID().Return(restoredInstanceID).AnyTimes()
	provider.trunksByInstance["i-0old"] = trunkRegistration{NodeName, nil, oldTrunk}

	provider.addTrunkToCache(NodeName, nil, newTrunk)
	assert.Equal(t, oldTrunk, provider.trunksByInstance["i-0old"].trunk)
	assert.Equal(t, newTrunk, provider.trunksByInstance[restoredInstanceID].trunk)
}

// TestBranchENIProvider_DeleteBranchUsedByPods tests that ENIs used by pods are pushed to the Cool down Queue by the
// respective trunk with the associated branch ENI
func TestBranchENIProvider_DeleteBranchUsedByPods(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	fakeTrunk2 := mock_trunk.NewMockTrunkENI(ctrl)

	fakeTrunk1.EXPECT().InstanceID().Return("i-one")
	fakeTrunk2.EXPECT().InstanceID().Return("i-two")
	provider.addTrunkToCache(NodeName, nil, fakeTrunk1)
	provider.addTrunkToCache(NodeName+"2", nil, fakeTrunk2)

	fakeTrunk1.EXPECT().PushBranchENIsToCoolDownQueue(PodUID1)

	_, err := provider.DeleteBranchUsedByPods(NodeName, PodUID1)

	assert.NoError(t, err)
}

// TestBranchENIProvider_DeleteBranchUsedByPods_PodNotFound tests that error is returned if no trunk eni can process
// delete pod event
func TestBranchENIProvider_DeleteBranchUsedByPods_PodNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	fakeTrunk2 := mock_trunk.NewMockTrunkENI(ctrl)

	fakeTrunk1.EXPECT().InstanceID().Return("i-one")
	fakeTrunk2.EXPECT().InstanceID().Return("i-two")
	provider.addTrunkToCache(NodeName, nil, fakeTrunk1)
	provider.addTrunkToCache(NodeName+"2", nil, fakeTrunk2)

	fakeTrunk1.EXPECT().PushBranchENIsToCoolDownQueue(PodUID1)

	_, err := provider.DeleteBranchUsedByPods(NodeName, PodUID1)

	assert.Nil(t, err)
}

// A pod delete that a restored-trunk preparation defers is retried, never dropped.
func TestBranchENIProvider_DeleteBranchUsedByPodsRequeuesADeferredDelete(t *testing.T) {
	for _, deferred := range []bool{true, false} {
		t.Run(fmt.Sprintf("deferred %v", deferred), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider := getProvider()
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			fakeTrunk.EXPECT().InstanceID().Return(restoredInstanceID)
			provider.addTrunkToCache(NodeName, nil, fakeTrunk)
			fakeTrunk.EXPECT().PushBranchENIsToCoolDownQueue(PodUID1).Return(deferred)
			want := k8sCtrl.Result{}
			if deferred {
				want = k8sCtrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}
			}

			result, err := provider.DeleteBranchUsedByPods(NodeName, PodUID1)

			assert.NoError(t, err)
			assert.Equal(t, want, result)
		})
	}
}

// TestBranchENIProvider_DeInitResources verifies that de-init schedules a delayed delete carrying the exact
// cached trunk, and skips scheduling when nothing is registered for the instance.
func TestBranchENIProvider_DeInitResources(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockWorker := getProviderWithMockWorker(ctrl)
	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockInstance.EXPECT().Name().Return(NodeName).AnyTimes()
	mockInstance.EXPECT().InstanceID().Return(restoredInstanceID).AnyTimes()

	// No registration: nothing is scheduled.
	assert.NoError(t, provider.DeInitResource(mockInstance))

	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	fakeTrunk.EXPECT().InstanceID().Return(restoredInstanceID)
	provider.addTrunkToCache(NodeName, mockInstance, fakeTrunk)
	mockWorker.EXPECT().SubmitJobAfter(worker.NewOnDemandDeleteNodeJob(NodeName, restoredInstanceID, mockInstance),
		NodeDeleteRequeueRequestDelay)

	assert.NoError(t, provider.DeInitResource(mockInstance))
}

// TestBranchENIProvider_GetResourceCapacity tests that the correct capacity is returned for supported instance types
func TestBranchENIProvider_GetResourceCapacity(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockK8sWrapper := getProviderAndMockK8sWrapper(ctrl)
	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)

	supportedInstanceType := "c5.xlarge"

	mockInstance.EXPECT().Type().Return(supportedInstanceType)
	mockInstance.EXPECT().Name().Return(NodeName)
	mockInstance.EXPECT().InstanceID().Return("i-current")
	mockK8sWrapper.EXPECT().AdvertiseCapacityIfNotSet(NodeName, "i-current", config.ResourceNamePodENI,
		vpc.Limits[supportedInstanceType].BranchInterface)

	err := provider.UpdateResourceCapacity(mockInstance)
	assert.NoError(t, err)
}

// TestBranchENIProvider_GetResourceCapacity_NotSupported tests that 0 is returned for non supported instance types
func TestBranchENIProvider_GetResourceCapacity_NotSupported(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()
	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)

	supportedInstanceType := "t3.medium"

	mockInstance.EXPECT().Name().Return(NodeName)
	mockInstance.EXPECT().Type().Return(supportedInstanceType)

	err := provider.UpdateResourceCapacity(mockInstance)
	assert.NoError(t, err)
}

func TestBranchENIProvider_Supported_LabelNode(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, _ := getProviderAndMockK8sWrapper(ctrl)
	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)

	supportedInstanceType := "c5.large"
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   NodeName,
			Labels: map[string]string{config.HasTrunkAttachedLabel: config.BooleanFalse},
		},
	}

	mockInstance.EXPECT().Os().Return("linux")
	mockInstance.EXPECT().Type().Return(supportedInstanceType)

	supported := provider.IsInstanceSupported(mockInstance)
	assert.True(t, supported)
	// not updating the label if the instance is supported
	assert.True(t, node.Labels[config.HasTrunkAttachedLabel] == config.BooleanFalse)
}

// TestBranchENIProvider_CreateAndAnnotateResources tests that create is invoked equal to the number of resources to
// be created
func TestBranchENIProvider_CreateAndAnnotateResources(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, mockSGPAPI, mockK8sAPI := getProviderAndMocks(ctrl)

	resCount := 1
	expectedAnnotation, _ := json.Marshal(EniDetails)
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	mockSGPAPI.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(SecurityGroups, nil)
	mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonSecurityGroupRequested, gomock.Any(), v1.EventTypeNormal)
	mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
	gomock.InOrder(
		fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
			DoAndReturn(prepareWithPods(t, nil, nil)),
		fakeTrunk.EXPECT().CreateAndAssociateBranchENIs(MockPod1, SecurityGroups, resCount).Return(EniDetails, nil),
	)
	mockPodAPI.EXPECT().AnnotatePod(MockPodNamespace1, MockPodName1, MockPodUID1, config.ResourceNamePodENI,
		string(expectedAnnotation)).Return(nil)
	mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonResourceAllocated, gomock.Any(), v1.EventTypeNormal)

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.NoError(t, err)
}

// The create_branch_eni latency must measure the allocation, not the wait for a restored trunk.
func TestBranchENIProvider_CreateBranchENILatencyExcludesPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		provider, mockPodAPI, mockSGPAPI, mockK8sAPI := getProviderAndMocks(ctrl)
		fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
		cacheCurrentTrunk(t, &provider, fakeTrunk)
		expectedAnnotation, err := json.Marshal(EniDetails)
		assert.NoError(t, err)

		mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
		fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
			DoAndReturn(func(func() ([]v1.Pod, error)) (ec2.EC2Instance, error) {
				time.Sleep(10 * time.Second)
				return nil, nil
			})
		mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
		mockSGPAPI.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(SecurityGroups, nil)
		mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonSecurityGroupRequested, gomock.Any(), v1.EventTypeNormal)
		fakeTrunk.EXPECT().CreateAndAssociateBranchENIs(MockPod1, SecurityGroups, 1).
			DoAndReturn(func(*v1.Pod, []string, int) ([]*trunk.ENIDetails, error) {
				time.Sleep(2 * time.Second)
				return EniDetails, nil
			})
		mockPodAPI.EXPECT().AnnotatePod(MockPodNamespace1, MockPodName1, MockPodUID1, config.ResourceNamePodENI,
			string(expectedAnnotation)).Return(nil)
		mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonResourceAllocated, gomock.Any(), v1.EventTypeNormal)
		latency := branchProviderOperationLatency.WithLabelValues(operationCreateBranchENI, "1").(prometheus.Metric)
		before := writePrometheusMetric(t, latency).GetSummary().GetSampleSum()

		_, err = provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)

		assert.NoError(t, err)
		// The summary carries sums from earlier tests, so compare the delta, not the total.
		assert.InDelta(t, 2, writePrometheusMetric(t, latency).GetSummary().GetSampleSum()-before, 0.001)
	})
}

// A deferred preparation requeues the allocation after the shared delay without a worker error, so it never runs
// out of workqueue retries; only a failed attempt sends an event.
func TestBranchENIProvider_CreateAndAnnotateResources_PrepareFailureRequeuesAllocation(t *testing.T) {
	tests := map[string]struct {
		prepareErr error
		wantAfter  time.Duration
		wantEvent  bool
	}{
		"untyped failure": {prepareErr: MockError, wantAfter: preparationRetryPeriod, wantEvent: true},
		"waiting":         {prepareErr: &trunk.PreparationDeferred{After: 8 * time.Second}, wantAfter: 8 * time.Second},
		"failed attempt":  {prepareErr: &trunk.PreparationDeferred{After: 8 * time.Second, Err: MockError}, wantAfter: 8 * time.Second, wantEvent: true},
		"terminated instance": {prepareErr: &trunk.PreparationDeferred{After: 8 * time.Second,
			Err: fmt.Errorf("%w: instance i-mock", ec2.ErrInstanceTerminated)}, wantAfter: 8 * time.Second},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockPodAPI, _, mockK8sAPI := getProviderAndMocks(ctrl)
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			cacheCurrentTrunk(t, &provider, fakeTrunk)
			mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
			fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).Return(nil, test.prepareErr)
			if test.wantEvent {
				mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonBranchAllocationFailed, gomock.Any(), v1.EventTypeWarning)
			}

			result, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)

			assert.NoError(t, err)
			assert.True(t, result.Requeue)
			assert.Equal(t, test.wantAfter, result.RequeueAfter)
		})
	}
}

func TestBranchENIProvider_CreateAndAnnotateResources_AlreadyAnnotated_Cache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)

	resCount := 1
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodWithAnnotation := MockPod1.DeepCopy()
	mockPodWithAnnotation.Annotations[config.ResourceNamePodENI] = "EniDetails"

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(mockPodWithAnnotation, nil)

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.NoError(t, err)
}

// TestBranchENIProvider_CreateAndAnnotateResources_AlreadyAnnotatedFromAPIServer tests that if the pod is already
// annotated after getting the results from the API server no new ENIs will be created for it
func TestBranchENIProvider_CreateAndAnnotateResources_AlreadyAnnotated_APIServer(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)

	resCount := 1
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodWithAnnotation := MockPod1.DeepCopy()
	mockPodWithAnnotation.Annotations[config.ResourceNamePodENI] = "EniDetails"

	gomock.InOrder(
		mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil),
		fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).Return(nil, nil),
		mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).
			Return(mockPodWithAnnotation, nil),
	)

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.NoError(t, err)
}

// A same-name pod can be re-created on another node while this job waits, and the trunk is prepared from the
// cached pod, so the allocation must not land on the node the cache still points at.
func TestBranchENIProvider_CreateAndAnnotateResources_RequeuesWhenThePodMovedNodes(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	cacheCurrentTrunk(t, &provider, fakeTrunk)
	movedPod := MockPod1.DeepCopy()
	movedPod.Spec.NodeName = "other-node"

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).Return(nil, nil)
	mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(movedPod, nil)
	fakeTrunk.EXPECT().CreateAndAssociateBranchENIs(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockPodAPI.EXPECT().AnnotatePod(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	result, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)

	assert.NoError(t, err)
	assert.True(t, result.Requeue)
	assert.Equal(t, preparationRetryPeriod, result.RequeueAfter)
}

// TestBranchENIProvider_CreateAndAnnotateResources_GetPodError tests that error is returned if the get pod error fails
func TestBranchENIProvider_CreateAndAnnotateResources_GetPodError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)

	resCount := 1
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).Return(nil, nil)
	mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(nil, MockError)

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.Equal(t, MockError, err)
}

// TestBranchENIProvider_CreateAndAnnotateResources_TrunkNotPreset tests that if trunk is not present error is returned
// before the job reads the API server
func TestBranchENIProvider_CreateAndAnnotateResources_TrunkNotPreset(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)
	provider.apiWrapper.K8sAPI.(*mock_k8s.MockK8sWrapper).EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, restoredInstanceID), nil).AnyTimes()

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	errCount := branchProviderOperationsErrCount.WithLabelValues("get_trunk_create")
	before := writePrometheusMetric(t, errCount).GetCounter().GetValue()

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)

	assert.EqualError(t, err, fmt.Sprintf("trunk not found for node %s", NodeName))
	assert.Equal(t, before+1, writePrometheusMetric(t, errCount).GetCounter().GetValue())
}

// TestBranchENIProvider_CreateAndAnnotateResources_GetSecurityGroup_Error tests that error is propagated if getting
// security group fails
func TestBranchENIProvider_CreateAndAnnotateResources_GetSecurityGroup_Error(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, mockSGPAPI, _ := getProviderAndMocks(ctrl)

	resCount := 1
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).Return(nil, nil)
	mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	mockSGPAPI.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(nil, MockError)

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.Error(t, err)
}

// TestBranchENIProvider_CreateAndAnnotateResources_Annotate_Error tests if annotate fails the ENIs are pushed back to
// the delete queue
func TestBranchENIProvider_CreateAndAnnotateResources_Annotate_Error(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, mockSGPAPI, mockK8sAPI := getProviderAndMocks(ctrl)

	resCount := 1
	expectedAnnotation, _ := json.Marshal(EniDetails)
	fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)

	cacheCurrentTrunk(t, &provider, fakeTrunk)

	mockPodAPI.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	mockPodAPI.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonSecurityGroupRequested, gomock.Any(), v1.EventTypeNormal)
	mockSGPAPI.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(SecurityGroups, nil)
	mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
	gomock.InOrder(
		fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
			DoAndReturn(prepareWithPods(t, nil, nil)),
		fakeTrunk.EXPECT().CreateAndAssociateBranchENIs(MockPod1, SecurityGroups, resCount).Return(EniDetails, nil),
	)
	mockPodAPI.EXPECT().AnnotatePod(MockPodNamespace1, MockPodName1, MockPodUID1,
		config.ResourceNamePodENI, string(expectedAnnotation)).Return(MockError)
	mockK8sAPI.EXPECT().BroadcastEvent(MockPod1, ReasonBranchENIAnnotationFailed, gomock.Any(), v1.EventTypeWarning)
	fakeTrunk.EXPECT().PushBranchENIsToCoolDownQueue(gomock.Any())

	_, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, resCount)

	assert.Error(t, MockError, err)
}

// TestBranchENIProvider_ReconcileNode tests that the reconcile job returns no error and returns right results (with requeue after)
// when the trunk ENI is present in cache
func TestBranchENIProvider_ReconcileNode_NoLeak(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)

	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	cacheCurrentTrunk(t, &provider, fakeTrunk1)

	list := &v1.PodList{}
	mockPodAPI.EXPECT().ListPods(NodeName).Return(list, nil)

	fakeTrunk1.EXPECT().Reconcile(list.Items).Return(false)

	result := provider.ReconcileNode(NodeName)
	assert.False(t, result)
}

// TestBranchENIProvider_ReconcileNode tests that the reconcile job returns no error and returns right results (with requeue after)
// when the trunk ENI is present in cache
func TestBranchENIProvider_ReconcileNode_Leak(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)

	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	cacheCurrentTrunk(t, &provider, fakeTrunk1)

	list := &v1.PodList{}
	mockPodAPI.EXPECT().ListPods(NodeName).Return(list, nil)

	fakeTrunk1.EXPECT().Reconcile(list.Items).Return(true)

	result := provider.ReconcileNode(NodeName)
	assert.True(t, result)
}

// TestBranchENIProvider_ReconcileNode_TrunkENIDeleted tests that the reconcile job is removed once trunk eni is removed from
// the cache
func TestBranchENIProvider_ReconcileNode_TrunkENIDeleted(t *testing.T) {
	provider, kube := getProviderAndMockK8sWrapper(gomock.NewController(t))
	kube.EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, restoredInstanceID), nil)

	result := provider.ReconcileNode(NodeName)
	assert.True(t, result)
}

// TestBranchENIProvider_ProcessDeleteQueue_TrunkENIDeleted tests that the requeue job is removed once the trunk eni
// no longer exists in the cache
func TestBranchENIProvider_ProcessDeleteQueue_TrunkENIDeleted(t *testing.T) {
	provider := getProvider()

	result, err := provider.ProcessDeleteQueue(NodeName, NodeName)
	assert.NoError(t, err)
	assert.Equal(t, k8sCtrl.Result{}, result)
}

func TestBranchENIProvider_ProcessAsyncJobRejectsMissingInstanceID(t *testing.T) {
	provider := getProvider()

	result, err := provider.ProcessAsyncJob(worker.NewOnDemandProcessDeleteQueueJob(NodeName, ""))

	assert.ErrorIs(t, err, ErrMissingInstanceID)
	assert.Equal(t, k8sCtrl.Result{}, result)
}

// TestBranchENIProvider_ProcessDeleteQueue tests that the process delete queue job returns no error and right results
// when the trunk ENI is present in cache
func TestBranchENIProvider_ProcessDeleteQueue(t *testing.T) {
	initCooldown(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()

	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	provider.trunksByInstance[restoredInstanceID] = trunkRegistration{NodeName, nil, fakeTrunk1}

	fakeTrunk1.EXPECT().NeedsPreparation().Return(false)
	fakeTrunk1.EXPECT().HasCooledDownENIs(gomock.Any()).Return(false)

	result, err := provider.ProcessDeleteQueue(NodeName, restoredInstanceID)
	assert.NoError(t, err)
	assert.Equal(t, deleteQueueRequeueRequest, result)
}

// The delete tick prepares a restored trunk only when ENIs wait in its queue, so idle nodes cost no EC2 call.
// The delete tick prepares a restored trunk only when ENIs wait in its queue, so idle nodes cost no EC2 call. A
// deferred preparation postpones the tick, counts only a failed attempt and sends no event, as a tick has no pod.
func TestBranchENIProvider_ProcessDeleteQueuePreparesARestoredTrunkWithQueuedENIs(t *testing.T) {
	initCooldown(t)
	deferred := &trunk.PreparationDeferred{After: 4 * time.Second}
	tests := map[string]struct {
		pending      bool
		prepareErr   error
		wantResult   k8sCtrl.Result
		wantFailures float64
	}{
		"no pending deletions": {wantResult: deleteQueueRequeueRequest},
		"prepared":             {pending: true, wantResult: deleteQueueRequeueRequest},
		"waiting":              {pending: true, prepareErr: deferred, wantResult: k8sCtrl.Result{RequeueAfter: 4 * time.Second, Requeue: true}},
		"failed attempt": {pending: true, prepareErr: &trunk.PreparationDeferred{After: 4 * time.Second, Err: MockError},
			wantResult: k8sCtrl.Result{RequeueAfter: 4 * time.Second, Requeue: true}, wantFailures: 1},
		"terminated instance": {pending: true,
			prepareErr: &trunk.PreparationDeferred{After: 4 * time.Second, Err: fmt.Errorf("%w: instance i-mock", ec2.ErrInstanceTerminated)},
			wantResult: k8sCtrl.Result{RequeueAfter: 4 * time.Second, Requeue: true}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			provider.trunksByInstance[restoredInstanceID] = trunkRegistration{NodeName, nil, fakeTrunk}
			calls := []*gomock.Call{
				fakeTrunk.EXPECT().NeedsPreparation().Return(true),
				fakeTrunk.EXPECT().HasPendingDeletions().Return(test.pending),
			}
			if test.pending {
				mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
				calls = append(calls, fakeTrunk.EXPECT().PrepareForAllocation(gomock.Any()).
					DoAndReturn(prepareWithPods(t, nil, test.prepareErr)))
			}
			if test.prepareErr == nil {
				calls = append(calls, fakeTrunk.EXPECT().HasCooledDownENIs(gomock.Any()).Return(test.pending))
				if test.pending {
					mockPodAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, nil)
					calls = append(calls, fakeTrunk.EXPECT().KeepBranchENIsOf(gomock.Any(), gomock.Any()),
						fakeTrunk.EXPECT().DeleteCooledDownENIs(gomock.Any()))
				}
			}
			gomock.InOrder(calls...)
			failures := branchProviderOperationsErrCount.WithLabelValues("prepare_trunk_for_allocation")
			before := writePrometheusMetric(t, failures).GetCounter().GetValue()

			result, err := provider.ProcessDeleteQueue(NodeName, restoredInstanceID)

			assert.NoError(t, err)
			assert.Equal(t, test.wantResult, result)
			assert.Equal(t, before+test.wantFailures, writePrometheusMetric(t, failures).GetCounter().GetValue())
		})
	}
}

func TestBranchENIProvider_ProcessDeleteQueueDeletesNothingWithoutThePods(t *testing.T) {
	initCooldown(t)
	requesting := *MockPod1.DeepCopy()
	requesting.Spec.Containers = []v1.Container{{Resources: v1.ResourceRequirements{
		Requests: v1.ResourceList{config.ResourceNamePodENI: resource.MustParse("1")},
	}}}
	for name, expect := range map[string]func(*mock_pod.MockPodClientAPIWrapper){
		"list fails": func(podAPI *mock_pod.MockPodClientAPIWrapper) {
			podAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return(nil, MockError)
		},
		"read fails": func(podAPI *mock_pod.MockPodClientAPIWrapper) {
			podAPI.EXPECT().GetRunningPodsOnNode(NodeName).Return([]v1.Pod{requesting}, nil)
			podAPI.EXPECT().GetPodFromAPIServer(gomock.Any(), MockPodNamespace1, MockPodName1).Return(nil, MockError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, mockPodAPI, _, _ := getProviderAndMocks(ctrl)
			fakeTrunk := mock_trunk.NewMockTrunkENI(ctrl)
			provider.trunksByInstance[restoredInstanceID] = trunkRegistration{NodeName, registration, fakeTrunk}
			fakeTrunk.EXPECT().NeedsPreparation().Return(false)
			fakeTrunk.EXPECT().HasCooledDownENIs(gomock.Any()).Return(true)
			expect(mockPodAPI)

			result, err := provider.ProcessDeleteQueue(NodeName, restoredInstanceID)
			assert.NoError(t, err)
			assert.Equal(t, deleteQueueRequeueRequest, result)
		})
	}
}

func TestBranchENIProvider_Introspect(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, kube := getProviderAndMockK8sWrapper(ctrl)
	kube.EXPECT().GetNode("unregistered-node").Return(nil, MockError)
	fakeTrunk1 := mock_trunk.NewMockTrunkENI(ctrl)
	cacheCurrentTrunk(t, &provider, fakeTrunk1)

	expectedResponse := trunk.IntrospectResponse{}

	fakeTrunk1.EXPECT().Introspect().Return(expectedResponse)
	resp := provider.Introspect()
	assert.True(t, reflect.DeepEqual(resp,
		map[string]trunk.IntrospectResponse{NodeName: expectedResponse}))

	fakeTrunk1.EXPECT().Introspect().Return(expectedResponse)
	resp = provider.IntrospectNode(NodeName)
	assert.Equal(t, resp, expectedResponse)

	resp = provider.IntrospectNode("unregistered-node")
	assert.Equal(t, resp, struct{}{})
}

func TestBranchENIProvider_IntrospectKeepsTrunksOfReplacedNodes(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getProvider()
	oldInstanceID, newInstanceID := "i-old", "i-new"
	oldResponse := trunk.IntrospectResponse{TrunkENIID: "eni-old", InstanceID: oldInstanceID}
	newResponse := trunk.IntrospectResponse{TrunkENIID: "eni-new", InstanceID: newInstanceID}
	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	newTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().Introspect().Return(oldResponse).Times(2)
	newTrunk.EXPECT().Introspect().Return(newResponse).Times(2)
	provider.trunksByInstance[oldInstanceID] = trunkRegistration{NodeName, nil, oldTrunk}
	provider.trunksByInstance[newInstanceID] = trunkRegistration{NodeName, nil, newTrunk}

	response := provider.Introspect().(map[string]trunk.IntrospectResponse)
	assert.Len(t, response, 2)
	assert.Contains(t, response, NodeName)
	assert.True(t, containsIntrospectResponse(response, oldResponse))
	assert.True(t, containsIntrospectResponse(response, newResponse))

	summary := provider.IntrospectSummary().(map[string]trunk.IntrospectSummaryResponse)
	assert.Len(t, summary, 2)
	assert.Contains(t, summary, NodeName)
	assert.True(t, containsIntrospectSummary(summary, changeToIntrospectSummary(oldResponse)))
	assert.True(t, containsIntrospectSummary(summary, changeToIntrospectSummary(newResponse)))
}

func containsIntrospectResponse(responses map[string]trunk.IntrospectResponse, expected trunk.IntrospectResponse) bool {
	for _, response := range responses {
		if reflect.DeepEqual(response, expected) {
			return true
		}
	}
	return false
}

func containsIntrospectSummary(
	responses map[string]trunk.IntrospectSummaryResponse,
	expected trunk.IntrospectSummaryResponse,
) bool {
	for _, response := range responses {
		if response == expected {
			return true
		}
	}
	return false
}

func TestUnSupportedNodeEvents_Linux(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, client := getProviderAndMockK8sWrapper(ctrl)

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)

	supportedInstanceType := "f5.large"
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   NodeName,
			Labels: map[string]string{config.HasTrunkAttachedLabel: config.BooleanFalse},
		},
	}

	mockInstance.EXPECT().Os().Return(config.OSLinux).Times(1)
	mockInstance.EXPECT().Type().Return(supportedInstanceType).Times(2)
	mockInstance.EXPECT().Name().Return(NodeName).Times(1)
	client.EXPECT().GetNode(node.Name).Return(node, nil).Times(1)
	client.EXPECT().BroadcastEvent(node, "Unsupported", gomock.Any(), v1.EventTypeWarning).Times(1)

	supported := provider.IsInstanceSupported(mockInstance)
	assert.False(t, supported)
}

func TestUnSupportedNodeEvents_Windows(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider, client := getProviderAndMockK8sWrapper(ctrl)

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)

	supportedInstanceType := "m5.large"
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   NodeName,
			Labels: map[string]string{config.HasTrunkAttachedLabel: config.BooleanFalse},
		},
	}

	mockInstance.EXPECT().Os().Return(config.OSWindows).Times(1)
	mockInstance.EXPECT().Type().Return(supportedInstanceType).Times(0)
	mockInstance.EXPECT().Name().Return(NodeName).Times(0)
	client.EXPECT().GetNode(node.Name).Return(node, nil).Times(0)
	client.EXPECT().BroadcastEvent(node, "Unsupported", gomock.Any(), v1.EventTypeWarning).Times(0)

	supported := provider.IsInstanceSupported(mockInstance)
	assert.False(t, supported)
}

// A replacement instance that reuses the node name initializes inside the old instance's delayed DeleteNode window,
// as happens after EC2 private-IP reuse. The old instance's delete job must not drop the replacement's trunk.
func TestBranchENIProvider_NodeNameReusedInsideDeleteWindow(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, newInstance, _, newTrunkENIID := prepareInitResourceSuccess(ctrl, nil)
	mockWorker := provider.workerPool.(*mock_worker.MockWorker)
	mockK8sAPI := provider.apiWrapper.K8sAPI.(*mock_k8s.MockK8sWrapper)

	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().InstanceID().Return("i-0old").AnyTimes()
	oldTrunk.EXPECT().NeedsPreparation().Return(false).AnyTimes()
	oldInstance := mock_ec2.NewMockEC2Instance(ctrl)
	oldInstance.EXPECT().Name().Return(NodeName).AnyTimes()
	oldInstance.EXPECT().InstanceID().Return("i-0old").AnyTimes()
	provider.trunksByInstance["i-0old"] = trunkRegistration{NodeName, oldInstance, oldTrunk}
	var deleteJob interface{}
	mockWorker.EXPECT().SubmitJobAfter(gomock.Any(), NodeDeleteRequeueRequestDelay).
		Do(func(job interface{}, _ time.Duration) { deleteJob = job })
	mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, "i-0old").Return(nil)

	assert.NoError(t, provider.DeInitResource(oldInstance))
	assert.NoError(t, provider.InitResource(newInstance))
	_, err := provider.ProcessAsyncJob(deleteJob)
	assert.NoError(t, err)

	trunkENI, found := provider.getTrunkFromCache(NodeName)
	if assert.True(t, found, "the replacement instance's trunk must stay cached") {
		assert.Equal(t, newTrunkENIID, trunkENI.TrunkENIID())
	}
}

// A node de-initialized and initialized again inside the delete window keeps its fresh trunk: the delayed delete
// was scheduled for the superseded registration object and must no-op (issue #733's same-instance variant).
func TestBranchENIProvider_SameInstanceReinitializedInsideDeleteWindow(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, instance, state, trunkID := prepareInitResourceSuccess(ctrl, nil)
	mockWorker := provider.workerPool.(*mock_worker.MockWorker)
	instance.EXPECT().Name().Return(NodeName).AnyTimes()

	earlier := mock_ec2.NewMockEC2Instance(ctrl)
	earlier.EXPECT().Name().Return(NodeName)
	earlier.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	oldTrunk.EXPECT().Reassign(instance).Return(false, nil)
	oldTrunk.EXPECT().NeedsPreparation().Return(false).AnyTimes()
	provider.addTrunkToCache(NodeName, earlier, oldTrunk)

	var deleteJob interface{}
	mockWorker.EXPECT().SubmitJobAfter(gomock.Any(), NodeDeleteRequeueRequestDelay).
		Do(func(job interface{}, _ time.Duration) { deleteJob = job })

	assert.NoError(t, provider.DeInitResource(earlier))
	assert.NoError(t, provider.InitResource(instance))
	// The checkpoint stays untouched: no ClearCNINodeCheckpoint expectation.
	result, err := provider.ProcessAsyncJob(deleteJob)
	assert.NoError(t, err)
	assert.Empty(t, result)

	trunkENI, found := provider.getTrunkFromCache(NodeName)
	if assert.True(t, found, "a node re-initialized inside the delete window must keep a cached trunk") {
		assert.Equal(t, trunkID, trunkENI.TrunkENIID())
	}
}

// A de-initialization after the re-initialization still removes the fresh trunk and clears the checkpoint.
func TestBranchENIProvider_DeInitAfterReinitializationRemoves(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, instance, state, _ := prepareInitResourceSuccess(ctrl, nil)
	mockWorker := provider.workerPool.(*mock_worker.MockWorker)
	mockK8sAPI := provider.apiWrapper.K8sAPI.(*mock_k8s.MockK8sWrapper)
	instance.EXPECT().Name().Return(NodeName).AnyTimes()

	earlier := mock_ec2.NewMockEC2Instance(ctrl)
	earlier.EXPECT().Name().Return(NodeName)
	earlier.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	oldTrunk := mock_trunk.NewMockTrunkENI(ctrl)
	oldTrunk.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	oldTrunk.EXPECT().Reassign(instance).Return(false, nil)
	oldTrunk.EXPECT().NeedsPreparation().Return(false).AnyTimes()
	provider.addTrunkToCache(NodeName, earlier, oldTrunk)

	var jobs []interface{}
	mockWorker.EXPECT().SubmitJobAfter(gomock.Any(), NodeDeleteRequeueRequestDelay).Times(2).
		Do(func(job interface{}, _ time.Duration) { jobs = append(jobs, job) })
	mockK8sAPI.EXPECT().ClearCNINodeCheckpoint(NodeName, state.InstanceID).Return(nil)

	assert.NoError(t, provider.DeInitResource(earlier))
	assert.NoError(t, provider.InitResource(instance))
	assert.NoError(t, provider.DeInitResource(instance))

	_, err := provider.ProcessAsyncJob(jobs[0])
	assert.NoError(t, err)
	_, found := provider.getTrunkFromCache(NodeName)
	assert.True(t, found, "the superseded delete must not remove the fresh trunk")

	_, err = provider.ProcessAsyncJob(jobs[1])
	assert.NoError(t, err)
	_, found = provider.getTrunkFromCache(NodeName)
	assert.False(t, found, "the delete scheduled for the fresh trunk must remove it")
}

// The same instance registers again and initializes before the Delete of its earlier registration runs. That Delete
// must not capture the new registration's trunk.
func TestBranchENIProvider_LateDeInitKeepsTheNewRegistration(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, current, state, trunkID := prepareInitResourceSuccess(ctrl, nil)
	earlier := mock_ec2.NewMockEC2Instance(ctrl)
	earlier.EXPECT().Name().Return(NodeName)
	earlier.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()

	require.NoError(t, provider.InitResource(current))
	// Scheduling a delete would be an unexpected SubmitJobAfter call.
	require.NoError(t, provider.DeInitResource(earlier))

	trunkENI, found := provider.getTrunkFromCache(NodeName)
	require.True(t, found)
	require.Equal(t, trunkID, trunkENI.TrunkENIID())
}

// The same instance registers again while a branch ENI is created on its earlier trunk object, whose delete queue no
// job sweeps any more.
func TestBranchENIProvider_DeletesBranchENICreatedOnAReplacedTrunk(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, pods, sgp, kube := getProviderAndMocks(ctrl)
	kube.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	instance := mock_ec2.NewMockEC2Instance(ctrl)
	instance.EXPECT().InstanceID().Return("i-same").AnyTimes()
	instance.EXPECT().RestoredTrunkENIID().Return("").AnyTimes()
	instance.EXPECT().TakeNetworkInterfaces().Return([]ec2types.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("trunk"), InterfaceType: aws.String("trunk"),
		Attachment: &ec2types.InstanceNetworkInterfaceAttachment{Status: ec2types.AttachmentStatusAttached},
	}})
	instance.EXPECT().GetCustomNetworkingSpec().Return("", nil)
	instance.EXPECT().Type().Return("m5.large").AnyTimes()
	instance.EXPECT().SubnetID().Return("subnet").AnyTimes()
	instance.EXPECT().SubnetCidrBlock().Return("").AnyTimes()
	instance.EXPECT().SubnetV6CidrBlock().Return("").AnyTimes()
	instance.EXPECT().GetConnectionTrackingSpec().Return(nil, nil, nil).AnyTimes()
	ec2API := mock_api.NewMockEC2APIHelper(ctrl)
	ec2API.EXPECT().GetBranchNetworkInterface(gomock.Any()).Return(nil, nil)
	replaced := trunk.NewTrunkENI(provider.log, instance, ec2API)
	require.NoError(t, replaced.InitTrunk(nil, func([]v1.Pod) error { return nil }))
	current := mock_trunk.NewMockTrunkENI(ctrl)
	current.EXPECT().InstanceID().Return("i-same").AnyTimes()

	provider.addTrunkToCache(NodeName, nil, replaced)
	kube.EXPECT().GetNode(NodeName).Return(branchEligibleNode(NodeName, "i-same"), nil).AnyTimes()
	pods.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	pods.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	sgp.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(SecurityGroups, nil)
	ec2API.EXPECT().CreateNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any()).
		Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String("branch"), MacAddress: aws.String("mac")}, nil)
	ec2API.EXPECT().AssociateBranchToTrunk(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_, _ *string, _ int) (*awsec2.AssociateTrunkInterfaceOutput, error) {
			provider.addTrunkToCache(NodeName, nil, current)
			return &awsec2.AssociateTrunkInterfaceOutput{
				InterfaceAssociation: &ec2types.TrunkInterfaceAssociation{AssociationId: aws.String("association")},
			}, nil
		})
	ec2API.EXPECT().DisassociateTrunkInterface(aws.String("association")).Return(nil)
	ec2API.EXPECT().DeleteNetworkInterface(aws.String("branch")).Return(nil)

	result, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)
	require.NoError(t, err)
	require.True(t, result.Requeue)
}

func TestDelayedPodDeleteAfterNodeReplacement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cacheReplacement bool
		nodeErr          error
	}{
		{"both trunks", true, nil},
		{"only old trunk", false, nil},
		{"node cache unavailable", true, MockError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, kube := getProviderAndMockK8sWrapper(ctrl)
			pod := podOwningBranch(t, PodUID1, restoredBranchENIID, 1, "assoc-a")
			old, _ := newRestoredTrunkForProvider(t, ctrl, []v1.Pod{pod})
			provider.addTrunkToCache(NodeName, nil, old)
			current := branchEligibleNode(NodeName, restoredInstanceID)
			var nodeErr error
			kube.EXPECT().GetNode(NodeName).DoAndReturn(func(string) (*v1.Node, error) {
				return current, nodeErr
			}).AnyTimes()
			job := worker.NewOnDemandDeletedJob(NodeName, pod.UID)
			current, nodeErr = branchEligibleNode(NodeName, "i-new"), tc.nodeErr
			if tc.cacheReplacement {
				replacement := mock_trunk.NewMockTrunkENI(ctrl)
				replacement.EXPECT().InstanceID().Return("i-new").AnyTimes()
				replacement.EXPECT().PushBranchENIsToCoolDownQueue(PodUID1).AnyTimes()
				provider.addTrunkToCache(NodeName, nil, replacement)
			}

			result, err := provider.ProcessAsyncJob(job)
			assert.NoError(t, err)
			assert.Empty(t, result)
			assert.NotContains(t, old.Introspect().PodToBranchENI, PodUID1)
			assert.Len(t, old.Introspect().DeleteQueue, 1)
		})
	}
}

func TestInstanceRenamedBeforeDelayedDelete(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, instance, state, trunkID := prepareInitResourceSuccess(ctrl, nil)
	old := mock_trunk.NewMockTrunkENI(ctrl)
	old.EXPECT().InstanceID().Return(state.InstanceID).AnyTimes()
	old.EXPECT().NeedsPreparation().Return(false).AnyTimes()
	provider.addTrunkToCache("old-name", registration, old)
	old.EXPECT().Reassign(instance).Return(false, nil)
	deleteJob := worker.NewOnDemandDeleteNodeJob("old-name", state.InstanceID, registration)
	sweep := worker.NewOnDemandProcessDeleteQueueJob("old-name", state.InstanceID)

	assert.NoError(t, provider.InitResource(instance))
	for _, job := range []worker.OnDemandJob{sweep, deleteJob} {
		result, err := provider.ProcessAsyncJob(job)
		assert.NoError(t, err)
		assert.Empty(t, result)
	}
	current, found := provider.getTrunkFromCache(NodeName)
	if assert.True(t, found) {
		assert.Equal(t, trunkID, current.TrunkENIID())
	}
}

func TestAllocationRechecksOwnershipAfterPreparation(t *testing.T) {
	for _, change := range []string{"pod UID", "node instance"} {
		t.Run(change, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider, pods, _, kube := getProviderAndMocks(ctrl)
			old := mock_trunk.NewMockTrunkENI(ctrl)
			old.EXPECT().InstanceID().Return("i-old").AnyTimes()
			provider.addTrunkToCache(NodeName, nil, old)
			current := branchEligibleNode(NodeName, "i-old")
			kube.EXPECT().GetNode(NodeName).DoAndReturn(func(string) (*v1.Node, error) { return current, nil }).AnyTimes()
			pod := MockPod1.DeepCopy()
			pods.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
			old.EXPECT().PrepareForAllocation(gomock.Any()).Do(func(func() ([]v1.Pod, error)) {
				switch change {
				case "pod UID":
					pod.UID = "replacement"
				case "node instance":
					current = branchEligibleNode(NodeName, "i-new")
				}
			})
			pods.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(pod, nil)

			result, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)
			assert.NoError(t, err)
			assert.True(t, result.Requeue)
		})
	}
}

// A Node is absent for a moment while it registers again. A pod handled then gets no other event, so it must get its branch
// ENI from the trunk registered last.
func TestAllocationWhileTheNodeIsAbsent(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider, pods, sgp, kube := getProviderAndMocks(ctrl)
	replaced, last := mock_trunk.NewMockTrunkENI(ctrl), mock_trunk.NewMockTrunkENI(ctrl)
	replaced.EXPECT().InstanceID().Return("i-replaced")
	last.EXPECT().InstanceID().Return("i-last")
	provider.addTrunkToCache(NodeName, nil, replaced)
	provider.addTrunkToCache(NodeName, nil, last)
	kube.EXPECT().GetNode(NodeName).Return(nil, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, NodeName)).AnyTimes()
	kube.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	pods.EXPECT().GetPod(MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	pods.EXPECT().GetPodFromAPIServer(ctx, MockPodNamespace1, MockPodName1).Return(MockPod1, nil)
	sgp.EXPECT().GetMatchingSecurityGroupForPods(MockPod1).Return(SecurityGroups, nil)
	last.EXPECT().PrepareForAllocation(gomock.Any())
	last.EXPECT().CreateAndAssociateBranchENIs(MockPod1, SecurityGroups, 1).Return(EniDetails, nil)
	pods.EXPECT().AnnotatePod(MockPodNamespace1, MockPodName1, MockPodUID1, config.ResourceNamePodENI, gomock.Any())

	result, err := provider.CreateAndAnnotateResources(MockPodNamespace1, MockPodName1, 1)
	assert.NoError(t, err)
	assert.Empty(t, result)
}

func TestQueueSweepStopsWhenInstanceRenamedDuringPreparation(t *testing.T) {
	ctrl := gomock.NewController(t)
	provider := getProvider()
	old := mock_trunk.NewMockTrunkENI(ctrl)
	next := mock_trunk.NewMockTrunkENI(ctrl)
	old.EXPECT().InstanceID().Return(restoredInstanceID)
	next.EXPECT().InstanceID().Return(restoredInstanceID)
	provider.addTrunkToCache("old", nil, old)
	old.EXPECT().NeedsPreparation().Return(true)
	old.EXPECT().HasPendingDeletions().Return(true)
	old.EXPECT().PrepareForAllocation(gomock.Any()).Do(func(func() ([]v1.Pod, error)) {
		provider.addTrunkToCache("new", nil, next)
	})

	result, err := provider.ProcessDeleteQueue("old", restoredInstanceID)
	assert.NoError(t, err)
	assert.Empty(t, result)
}
