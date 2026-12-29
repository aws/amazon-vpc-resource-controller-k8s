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

package prefix

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mock_ec2 "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2"
	mock_condition "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/condition"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_pool "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/pool"
	mock_eni "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/provider/ip/eni"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/pool"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/ip/eni"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	nodeName              = "node-1"
	instanceType          = "t3.medium"
	nonNitroInstanceType  = "c1.medium"
	bareMetalInstanceType = "c5.metal"

	prefix1 = "192.168.1.0/28"
	prefix2 = "192.168.2.0/28"

	nodeCapacity = 224

	pdWarmPoolConfig = &config.WarmPoolConfig{
		DesiredSize:      config.IPv4PDDefaultWPSize,
		MaxDeviation:     config.IPv4PDDefaultMaxDev,
		WarmIPTarget:     config.IPv4PDDefaultWarmIPTargetSize,
		MinIPTarget:      config.IPv4PDDefaultMinIPTargetSize,
		WarmPrefixTarget: config.IPv4PDDefaultWarmPrefixTargetSize,
	}

	vpcCNIConfig = &v1.ConfigMap{
		Data: map[string]string{
			config.EnableWindowsIPAMKey:             "true",
			config.EnableWindowsPrefixDelegationKey: "true",
			config.WarmIPTarget:                     strconv.Itoa(config.IPv4PDDefaultWarmIPTargetSize),
			config.MinimumIPTarget:                  strconv.Itoa(config.IPv4PDDefaultMinIPTargetSize),
			config.WarmPrefixTarget:                 strconv.Itoa(config.IPv4PDDefaultWarmPrefixTargetSize),
		},
	}

	vpcCNIConfigWindows = &v1.ConfigMap{
		Data: map[string]string{
			config.EnableWindowsIPAMKey:             "true",
			config.EnableWindowsPrefixDelegationKey: "true",
			config.WinWarmIPTarget:                  strconv.Itoa(config.IPv4PDDefaultWarmIPTargetSize),
			config.WinMinimumIPTarget:               strconv.Itoa(config.IPv4PDDefaultMinIPTargetSize),
			config.WinWarmPrefixTarget:              strconv.Itoa(config.IPv4PDDefaultWarmPrefixTargetSize),
		},
	}

	node = &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
	}
)

// TestNewIPv4PrefixProvider_getCapacity tests capacity of different os type
func TestNewIPv4PrefixProvider_getCapacity(t *testing.T) {
	capacityLinux := getCapacity(instanceType, config.OSLinux)
	capacityWindows := getCapacity(instanceType, config.OSWindows)
	capacityUnknown := getCapacity("x.large", "linux")

	assert.Zero(t, capacityUnknown)
	// IP(6) - 1(Primary) = 5
	assert.Equal(t, 5, capacityWindows)
	// (IP(6) - 1(Primary)) * 3(ENI) = 15
	assert.Equal(t, 15, capacityLinux)
}

// TestNewIPv4PrefixProvider_getInstanceProviderAndPool tests if the resource pool and provider is present in cache
func TestNewIPv4PrefixProvider_getInstanceProviderAndPool(t *testing.T) {
	prefixProvider := getMockIPv4PrefixProvider()
	resourcePoolAndProvider := &ResourceProviderAndPool{}
	prefixProvider.instanceProviderAndPool[nodeName] = resourcePoolAndProvider
	result, found := prefixProvider.getInstanceProviderAndPool(nodeName)

	assert.True(t, found)
	assert.Equal(t, resourcePoolAndProvider, result)
}

// TestIpv4PrefixProvider_putInstanceProviderAndPool tests put stores the resource pool and provider into the cache
func TestIpv4PrefixProvider_putInstanceProviderAndPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockPool := mock_pool.NewMockPool(ctrl)
	mockManager := mock_eni.NewMockENIManager(ctrl)

	prefixProvider := getMockIPv4PrefixProvider()
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)

	assert.Equal(t, &ResourceProviderAndPool{resourcePool: mockPool, eniManager: mockManager, capacity: nodeCapacity, isPrevPDEnabled: true},
		prefixProvider.instanceProviderAndPool[nodeName])
}

// TestIpv4PrefixProvider_updatePoolAndReconcileIfRequired_NoFurtherReconcile tests pool is updated and reconciliation is not
// performed again
func TestIpv4PrefixProvider_updatePoolAndReconcileIfRequired_NoFurtherReconcile(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockWorker := mock_worker.NewMockWorker(ctrl)
	mockPool := mock_pool.NewMockPool(ctrl)
	provider := ipv4PrefixProvider{workerPool: mockWorker}

	job := &worker.WarmPoolJob{Operations: worker.OperationCreate}

	mockPool.EXPECT().UpdatePool(job, true, true).Return(false)

	provider.updatePoolAndReconcileIfRequired(mockPool, job, true, true)
}

// TestIpv4Provider_updatePoolAndReconcileIfRequired_ReconcileRequired tests pool is updated and reconciliation is
// performed again and the job submitted to the worker
func TestIpv4Provider_updatePoolAndReconcileIfRequired_ReconcileRequired(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockWorker := mock_worker.NewMockWorker(ctrl)
	mockPool := mock_pool.NewMockPool(ctrl)
	provider := ipv4PrefixProvider{workerPool: mockWorker}

	job := &worker.WarmPoolJob{Operations: worker.OperationCreate}

	mockPool.EXPECT().UpdatePool(job, true, true).Return(true)
	mockPool.EXPECT().ReconcilePool().Return(job)
	mockWorker.EXPECT().SubmitJob(job)

	provider.updatePoolAndReconcileIfRequired(mockPool, job, true, true)
}

// TestIpv4PrefixProvider_DeleteIPv4PrefixAndUpdatePool tests job with empty resources is passed back if some resource
// fail to delete
func TestIpv4PrefixProvider_DeleteIPv4PrefixAndUpdatePool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	provider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	resourcesToDelete := []string{prefix1, prefix2}

	deleteJob := &worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     resourcesToDelete,
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}

	mockManager.EXPECT().DeleteIPV4Resource(resourcesToDelete, config.ResourceTypeIPv4Prefix, nil, gomock.Any()).Return([]string{}, nil)
	mockPool.EXPECT().UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     []string{},
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}, true, true).Return(false)

	provider.ProcessAsyncJob(deleteJob)
}

// TestIpv4PrefixProvider_DeletePrivateIPv4AndUpdatePool_SomeResourceFail tests if some resource fail to delete those resources
// are passed back inside the job to the resource pool
func TestIpv4PrefixProvider_DeletePrivateIPv4AndUpdatePool_SomeResourceFail(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	prefixProvider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	resourcesToDelete := []string{prefix1, prefix2}
	failedResources := []string{prefix2}

	deleteJob := worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     resourcesToDelete,
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}

	mockManager.EXPECT().DeleteIPV4Resource(resourcesToDelete, config.ResourceTypeIPv4Prefix, nil, gomock.Any()).Return(failedResources, nil)
	mockPool.EXPECT().UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     failedResources,
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}, true, true).Return(false)

	prefixProvider.ProcessAsyncJob(&deleteJob)
}

// TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool tests if resources are created then the job object is updated
// with the resources and the pool is updated
func TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	prefixProvider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	createdResources := []string{prefix1, prefix2}

	createJob := &worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     []string{},
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}

	mockManager.EXPECT().CreateIPV4Resource(2, config.ResourceTypeIPv4Prefix, nil, gomock.Any()).Return(createdResources, nil)
	mockPool.EXPECT().UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     createdResources,
		ResourceCount: 2,
		NodeName:      nodeName,
		Pool:          mockPool,
	}, true, true).Return(false)

	prefixProvider.ProcessAsyncJob(createJob)
}

// TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool_Fail tests that if some create fails then the pool is
// updated with the created resources and success status as false
func TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool_Fail(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockWorker := mock_worker.NewMockWorker(ctrl)
	prefixProvider := ipv4PrefixProvider{instanceProviderAndPool: map[string]*ResourceProviderAndPool{}, workerPool: mockWorker,
		log: zap.New(zap.UseDevMode(true)).WithName("prefix provider")}
	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	createdResources := []string{prefix1, prefix2}

	createJob := &worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     []string{},
		ResourceCount: 3,
		NodeName:      nodeName,
		Pool:          mockPool,
	}

	mockManager.EXPECT().CreateIPV4Resource(3, config.ResourceTypeIPv4Prefix, nil, gomock.Any()).Return(createdResources,
		fmt.Errorf("failed"))
	mockPool.EXPECT().UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     createdResources,
		ResourceCount: 3,
		NodeName:      nodeName,
		Pool:          mockPool,
	}, false, true).Return(true)

	job := &worker.WarmPoolJob{Operations: worker.OperationCreate}
	mockPool.EXPECT().ReconcilePool().Return(job)
	mockWorker.EXPECT().SubmitJob(job)

	prefixProvider.ProcessAsyncJob(createJob)
}

// TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool_Fail_InsufficientCidrBlocks tests that if some create fails then the pool is
// updated with the created resources and success status as false
func TestIPv4PrefixProvider_CreateIPv4PrefixAndUpdatePool_Fail_InsufficientCidrBlocks(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)

	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper}, config: pdWarmPoolConfig,
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider")}

	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	createdResources := []string{prefix1, prefix2}

	createJob := &worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     []string{},
		ResourceCount: 3,
		NodeName:      nodeName,
		Pool:          mockPool,
	}

	mockManager.EXPECT().CreateIPV4Resource(3, config.ResourceTypeIPv4Prefix, nil, gomock.Any()).Return(createdResources,
		fmt.Errorf("InsufficientCidrBlocks: The specified subnet does not have enough free cidr blocks to satisfy the request. Status"))

	// Since InsufficientCidrBlocks error is not retryable, didSucceed was not set as false to not re-sync or reconcile the pool.
	// Also set prefixAvailable as false to notify pool
	mockPool.EXPECT().UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     createdResources,
		ResourceCount: 3,
		NodeName:      nodeName,
		Pool:          mockPool,
	}, true, false).Return(false)

	mockK8sWrapper.EXPECT().GetNode(nodeName).Return(node, nil).Times(1)
	mockK8sWrapper.EXPECT().BroadcastEvent(node, utils.InsufficientCidrBlocksReason, utils.ErrInsufficientCidrBlocks.Error(), v1.EventTypeWarning).Times(1)
	prefixProvider.ProcessAsyncJob(createJob)
}

// TestIPv4PrefixProvider_ReSyncPool
func TestIPv4PrefixProvider_ReSyncPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	prefixProvider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	mockPool.EXPECT().Use().Return(func() {}, true).Times(2)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, true)
	resources := []string{prefix1, prefix2}

	reSyncJob := &worker.WarmPoolJob{
		Operations: worker.OperationReSyncPool,
		NodeName:   nodeName,
		Pool:       mockPool,
	}

	// When error occurs, pool should not be re-synced
	mockManager.EXPECT().InitResources(prefixProvider.apiWrapper.EC2API).Return(nil, fmt.Errorf(""))
	prefixProvider.ProcessAsyncJob(reSyncJob)

	// When no error occurs, pool should be re-synced
	ipV4Resources := &eni.IPv4Resource{IPv4Prefixes: resources}
	mockManager.EXPECT().InitResources(prefixProvider.apiWrapper.EC2API).Return(ipV4Resources, nil)
	mockPool.EXPECT().ReSync(resources)
	prefixProvider.ProcessAsyncJob(reSyncJob)
}

// TestIPv4PrefixProvider_SubmitAsyncJob tests that the job is submitted to the worker on calling SubmitAsyncJob
func TestIPv4PrefixProvider_SubmitAsyncJob(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockWorker := mock_worker.NewMockWorker(ctrl)
	prefixProvider := ipv4PrefixProvider{workerPool: mockWorker}

	job := worker.NewWarmPoolDeleteJob(nodeName, nil)

	mockWorker.EXPECT().SubmitJob(job)

	prefixProvider.SubmitAsyncJob(job)
}

// TestIPv4PrefixProvider_UpdateResourceCapacity_FromFromIPToPD tests the warm pool is set to active when PD mode is enabled and
// resource capacity is updated by calling the k8s wrapper
func TestIPv4PrefixProvider_UpdateResourceCapacity_FromFromIPToPD(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	mockWorker := mock_worker.NewMockWorker(ctrl)

	// prefix provider starts with empty warm pool config since PD was disabled
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper}, workerPool: mockWorker, config: pdWarmPoolConfig,
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}

	for _, c := range []*v1.ConfigMap{vpcCNIConfig, vpcCNIConfigWindows} {
		mockK8sWrapper.EXPECT().GetConfigMap(config.VpcCniConfigMapName, config.KubeSystemNamespace).Return(c, nil)
		mockPool := mock_pool.NewMockPool(ctrl)
		mockManager := mock_eni.NewMockENIManager(ctrl)
		prefixProvider.putInstanceProviderAndPool(nodeName, mockInstance, mockPool, mockManager, nodeCapacity, true)
		mockConditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(true)

		job := &worker.WarmPoolJob{Operations: worker.OperationCreate}
		mockPool.EXPECT().SetToActive(pdWarmPoolConfig).Return(job)
		mockWorker.EXPECT().SubmitJob(job)

		mockInstance.EXPECT().Name().Return(nodeName).Times(2)
		mockInstance.EXPECT().Type().Return(instanceType)
		mockInstance.EXPECT().Os().Return(config.OSWindows)
		mockInstance.EXPECT().InstanceID().Return("i-current")
		mockK8sWrapper.EXPECT().AdvertiseCapacityIfNotSet(nodeName, "i-current", config.ResourceNameIPAddress, 224).Return(nil)

		err := prefixProvider.UpdateResourceCapacity(mockInstance)
		assert.NoError(t, err)
	}
}

// TestIPv4PrefixProvider_UpdateResourceCapacity_FromFromPDToIP tests the warm pool is drained when PD is disabled
func TestIPv4PrefixProvider_UpdateResourceCapacity_FromFromPDToIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	mockWorker := mock_worker.NewMockWorker(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper}, workerPool: mockWorker, config: pdWarmPoolConfig,
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}

	mockPool := mock_pool.NewMockPool(ctrl)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, mockInstance, mockPool, mockManager, nodeCapacity, true)
	mockConditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(false)

	job := &worker.WarmPoolJob{Operations: worker.OperationDeleted}
	mockPool.EXPECT().SetToDraining().Return(job)
	mockWorker.EXPECT().SubmitJob(job)
	mockInstance.EXPECT().Name().Return(nodeName).Times(1)

	err := prefixProvider.UpdateResourceCapacity(mockInstance)
	assert.NoError(t, err)
}

// TestIPv4PrefixProvider_UpdateResourceCapacity_FromPDToPD tests the resource capacity is not updated when PD mode stays enabled
func TestIPv4PrefixProvider_UpdateResourceCapacity_FromPDToPD(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	mockWorker := mock_worker.NewMockWorker(ctrl)

	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper}, workerPool: mockWorker, config: pdWarmPoolConfig,
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}

	mockPool := mock_pool.NewMockPool(ctrl)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, mockInstance, mockPool, mockManager, nodeCapacity, true)

	for _, c := range []*v1.ConfigMap{vpcCNIConfig, vpcCNIConfigWindows} {
		mockConditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(true)
		mockK8sWrapper.EXPECT().GetConfigMap(config.VpcCniConfigMapName, config.KubeSystemNamespace).Return(c, nil)

		job := &worker.WarmPoolJob{Operations: worker.OperationCreate}
		mockPool.EXPECT().SetToActive(pdWarmPoolConfig).Return(job)
		mockWorker.EXPECT().SubmitJob(job)

		mockInstance.EXPECT().Name().Return(nodeName).Times(2)
		mockInstance.EXPECT().Type().Return(instanceType)
		mockInstance.EXPECT().Os().Return(config.OSWindows)
		mockInstance.EXPECT().InstanceID().Return("i-current")
		mockK8sWrapper.EXPECT().AdvertiseCapacityIfNotSet(nodeName, "i-current", config.ResourceNameIPAddress, 224).Return(nil)

		err := prefixProvider.UpdateResourceCapacity(mockInstance)
		assert.NoError(t, err)
	}
}

// TestIPv4PrefixProvider_UpdateResourceCapacity_FromIPToIP tests the resource capacity is not updated when secondary IP mode stays enabled
func TestIPv4PrefixProvider_UpdateResourceCapacity_FromIPToIP(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}

	mockPool := mock_pool.NewMockPool(ctrl)
	mockManager := mock_eni.NewMockENIManager(ctrl)
	mockInstance.EXPECT().Name().Return(nodeName).Times(1)
	prefixProvider.putInstanceProviderAndPool(nodeName, mockInstance, mockPool, mockManager, nodeCapacity, false)
	mockConditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(false)

	err := prefixProvider.UpdateResourceCapacity(mockInstance)
	assert.NoError(t, err)
}

// TestIpv4PrefixProvider_GetPool
func TestIpv4PrefixProvider_GetPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	prefixProvider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, nil, nodeCapacity, true)

	pool, found := prefixProvider.GetPool(nodeName)
	assert.True(t, found)
	assert.Equal(t, mockPool, pool)
}

// TestIpv4PrefixProvider_Introspect
func TestIpv4PrefixProvider_Introspect(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	prefixProvider := getMockIPv4PrefixProvider()
	mockPool := mock_pool.NewMockPool(ctrl)
	prefixProvider.putInstanceProviderAndPool(nodeName, nil, mockPool, nil, nodeCapacity, true)
	expectedResp := pool.IntrospectResponse{}

	mockPool.EXPECT().Introspect().Return(expectedResp)
	resp := prefixProvider.Introspect()
	assert.True(t, reflect.DeepEqual(resp, map[string]pool.IntrospectResponse{nodeName: expectedResp}))

	mockPool.EXPECT().Introspect().Return(expectedResp)
	resp = prefixProvider.IntrospectNode(nodeName)
	assert.Equal(t, resp, expectedResp)

	resp = prefixProvider.IntrospectNode("unregistered-node")
	assert.Equal(t, resp, struct{}{})
}

func getMockIPv4PrefixProvider() ipv4PrefixProvider {
	return ipv4PrefixProvider{instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log: zap.New(zap.UseDevMode(true)).WithName("prefix provider")}
}

// TestIsInstanceSupported tests that if the instance type is nitro, return true
func TestIsInstanceSupported(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}
	mockInstance.EXPECT().Name().Return(nodeName)
	mockInstance.EXPECT().Type().Return(instanceType)
	mockInstance.EXPECT().Os().Return(config.OSWindows)

	assert.Equal(t, true, prefixProvider.IsInstanceSupported(mockInstance))
}

// TestIsInstanceSupported_BareMetal tests that if the instance type is bare metal, return true
func TestIsInstanceSupported_BareMetal(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}
	mockInstance.EXPECT().Name().Return(nodeName)
	mockInstance.EXPECT().Type().Return(bareMetalInstanceType)
	mockInstance.EXPECT().Os().Return(config.OSWindows)

	assert.Equal(t, true, prefixProvider.IsInstanceSupported(mockInstance))
}

// TestIsInstanceSupported_Linux tests that if the instance type is Linux, broadcast Unsupported event and return false
func TestIsInstanceSupported_Linux(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}
	mockInstance.EXPECT().Os().Return(config.OSLinux)

	assert.Equal(t, false, prefixProvider.IsInstanceSupported(mockInstance))
}

// TestIsInstanceSupported_NonNitro tests that if the instance type is non-nitro, broadcast Unsupported event and return false
func TestIsInstanceSupported_NonNitro(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}
	mockInstance.EXPECT().Type().Return(nonNitroInstanceType)
	mockInstance.EXPECT().Os().Return(config.OSWindows)
	mockInstance.EXPECT().Name().Return(nodeName)
	mockK8sWrapper.EXPECT().GetNode(nodeName).Return(node, nil).Times(1)
	mockK8sWrapper.EXPECT().BroadcastEvent(node, "Unsupported", gomock.Any(), v1.EventTypeWarning).Times(1)

	assert.Equal(t, false, prefixProvider.IsInstanceSupported(mockInstance))
}

// TestIsInstanceSupported_NotFound tests that if the instance type is not found in vpc limits, broadcast Unsupported event and return false
func TestIsInstanceSupported_NotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockInstance := mock_ec2.NewMockEC2Instance(ctrl)
	mockK8sWrapper := mock_k8s.NewMockK8sWrapper(ctrl)
	mockConditions := mock_condition.NewMockConditions(ctrl)
	prefixProvider := ipv4PrefixProvider{apiWrapper: api.Wrapper{K8sAPI: mockK8sWrapper},
		instanceProviderAndPool: map[string]*ResourceProviderAndPool{},
		log:                     zap.New(zap.UseDevMode(true)).WithName("prefix provider"), conditions: mockConditions}
	mockInstance.EXPECT().Type().Return("zzz")
	mockInstance.EXPECT().Os().Return(config.OSWindows)
	mockInstance.EXPECT().Name().Return(nodeName)
	mockK8sWrapper.EXPECT().GetNode(nodeName).Return(node, nil).Times(1)
	mockK8sWrapper.EXPECT().BroadcastEvent(node, "Unsupported", gomock.Any(), v1.EventTypeWarning).Times(1)

	assert.Equal(t, false, prefixProvider.IsInstanceSupported(mockInstance))
}

// A job of a pool that was retired after the job looked it up does nothing, and teardown retires the pool.
func TestPoolIsRetiredWithItsRegistration(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockPool, instance := mock_pool.NewMockPool(ctrl), mock_ec2.NewMockEC2Instance(ctrl)
	instance.EXPECT().Name().Return(nodeName)
	p := getMockIPv4PrefixProvider()
	p.putInstanceProviderAndPool(nodeName, instance, mockPool, nil, nodeCapacity, false)

	mockPool.EXPECT().Use().Return(nil, false)
	_, err := p.ProcessAsyncJob(&worker.WarmPoolJob{Pool: mockPool, NodeName: nodeName, Operations: worker.OperationProcessDeleteQueue})
	assert.NoError(t, err)

	mockPool.EXPECT().Retire().Do(func() {
		_, found := p.GetPool(nodeName) // also proves that the provider lock is free for the jobs Retire waits for
		assert.False(t, found)
	})
	assert.NoError(t, p.DeInitResource(instance))
}

// The job holds the pool while it changes the instance in EC2, and until the pool has the result.
func TestPoolIsUsedDuringTheEC2Call(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockPool, mockManager := mock_pool.NewMockPool(ctrl), mock_eni.NewMockENIManager(ctrl)
	p := getMockIPv4PrefixProvider()
	p.putInstanceProviderAndPool(nodeName, nil, mockPool, mockManager, nodeCapacity, false)
	inUse := false
	mockPool.EXPECT().Use().DoAndReturn(func() (func(), bool) {
		inUse = true
		return func() { inUse = false }, true
	})
	mockManager.EXPECT().DeleteIPV4Resource(gomock.Any(), config.ResourceTypeIPv4Prefix, gomock.Any(), gomock.Any()).
		Do(func(_, _, _, _ interface{}) { assert.True(t, inUse) }).Return(nil, nil)
	mockPool.EXPECT().UpdatePool(gomock.Any(), true, gomock.Any()).
		Do(func(_, _, _ interface{}) { assert.True(t, inUse) }).Return(false)

	_, err := p.ProcessAsyncJob(&worker.WarmPoolJob{Pool: mockPool, NodeName: nodeName, Operations: worker.OperationDeleted})
	assert.NoError(t, err)
	assert.False(t, inUse)
}
