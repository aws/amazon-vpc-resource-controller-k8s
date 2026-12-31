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

package pool

import (
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

type deviationCalcTestCase struct {
	warmPoolConfig     *config.WarmPoolConfig
	warmResources      map[string][]Resource
	usedResources      map[string]Resource
	capacity           int
	expectedWarmIPSize int
	expectedMinIPSize  int
	expectedDeviation  int
	isPDPool           bool
	pendingCreate      int
}

var (
	poolConfig = &config.WarmPoolConfig{
		DesiredSize:  1,
		ReservedSize: 1,
		MaxDeviation: config.IPv4DefaultWinMaxDev,
		WarmIPTarget: config.IPv4DefaultWinWarmIPTarget,
		MinIPTarget:  config.IPv4DefaultWinMinIPTarget,
	}

	nodeName = "node-name"

	pod1 = "test/pod-1"
	pod2 = "default/pod-2"
	pod3 = "test/pod-3"

	grp1, grp2, grp3, grp4, grp5, grp6, grp7              = "grp-1", "grp-2", "grp-3", "grp-4", "grp-5", "grp-6", "grp-7"
	res1, res2, res3, res4, res5, res6, res7, res8        = "res-1", "res-2", "res-3", "res-4", "res-5", "res-6", "res-7", "res-8"
	res9, res10, res11, res12, res13, res14, res15, res16 = "res-9", "res-10", "res-11", "res-12", "res-13", "res-14", "res-15", "res-16"
	warmPoolResources                                     = map[string][]Resource{
		res3: {
			{GroupID: res3, ResourceID: res3},
		},
	}

	warmPoolResourcesPrefix = map[string][]Resource{
		grp1: {
			{GroupID: grp1, ResourceID: res1},
		},
		grp2: {
			{GroupID: grp2, ResourceID: res2},
			{GroupID: grp2, ResourceID: res3},
		},
		grp3: {
			{GroupID: grp3, ResourceID: res4},
			{GroupID: grp3, ResourceID: res5},
			{GroupID: grp3, ResourceID: res6},
		},
		grp4: {},
		grp7: {
			{GroupID: grp7, ResourceID: res1}, {GroupID: grp7, ResourceID: res2}, {GroupID: grp7, ResourceID: res3},
			{GroupID: grp7, ResourceID: res4}, {GroupID: grp7, ResourceID: res5}, {GroupID: grp7, ResourceID: res6},
			{GroupID: grp7, ResourceID: res7}, {GroupID: grp7, ResourceID: res8}, {GroupID: grp7, ResourceID: res9},
			{GroupID: grp7, ResourceID: res10}, {GroupID: grp7, ResourceID: res11}, {GroupID: grp7, ResourceID: res12},
			{GroupID: grp7, ResourceID: res13}, {GroupID: grp7, ResourceID: res14}, {GroupID: grp7, ResourceID: res15},
			{GroupID: grp7, ResourceID: res16},
		},
	}

	warmPoolResourcesSameCount = map[string][]Resource{
		grp5: {
			{GroupID: grp5, ResourceID: res1},
			{GroupID: grp5, ResourceID: res2},
		},
		grp6: {
			{GroupID: grp6, ResourceID: res3},
			{GroupID: grp6, ResourceID: res4},
		},
	}

	usedResources = map[string]Resource{
		pod1: {GroupID: res1, ResourceID: res1},
		pod2: {GroupID: res2, ResourceID: res2},
	}
)

func getMockPool(poolConfig *config.WarmPoolConfig, usedResources map[string]Resource,
	warmResources map[string][]Resource, capacity int, isPDPool bool) *pool {

	usedResourcesCopy := make(map[string]Resource, len(usedResources))
	for k, v := range usedResources {
		usedResourcesCopy[k] = Resource{GroupID: v.GroupID, ResourceID: v.ResourceID}
	}

	warmResourcesCopy := make(map[string][]Resource, len(warmResources))
	for k, resources := range warmResources {
		var resourcesCopy []Resource
		for _, res := range resources {
			resourcesCopy = append(resourcesCopy, Resource{GroupID: res.GroupID, ResourceID: res.ResourceID})
		}
		warmResourcesCopy[k] = resourcesCopy
	}

	pool := &pool{
		log:            zap.New(zap.UseDevMode(true)).WithValues("pool", "res-id/node-name"),
		warmPoolConfig: poolConfig,
		usedResources:  usedResourcesCopy,
		warmResources:  warmResourcesCopy,
		coolDownQueue:  []CoolDownResource{},
		capacity:       capacity,
		isPDPool:       isPDPool,
	}

	return pool
}

func TestPool_NewResourcePool(t *testing.T) {
	pool := NewResourcePool(zap.New(), poolConfig, usedResources, warmPoolResources, nodeName, 5, false)
	assert.NotNil(t, pool)
}

// TestPool_AssignResource tests resource is allocated to pod if present in the warm pool
func TestPool_AssignResource(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResources, 5, false)

	resourceID, shouldReconcile, err := warmPool.AssignResource(pod3)

	assert.NoError(t, err)
	assert.True(t, shouldReconcile)
	assert.Equal(t, res3, resourceID)
	assert.Equal(t, res3, warmPool.usedResources[pod3].ResourceID)
}

// TestPool_AssignResource_AlreadyAssigned tests error is returned if a pod already was allocated a resource
func TestPool_AssignResource_AlreadyAssigned(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 2, false)

	_, shouldReconcile, err := warmPool.AssignResource(pod1)

	assert.Error(t, ErrResourceAlreadyAssigned, err)
	assert.False(t, shouldReconcile)
}

// TestPool_AssignResource_AtCapacity tests error is returned if pool cannot allocate anymore resources
func TestPool_AssignResource_AtCapacity(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 2, false)

	_, shouldReconcile, err := warmPool.AssignResource(pod3)

	assert.Error(t, ErrPoolAtMaxCapacity, err)
	assert.False(t, shouldReconcile)
}

// TestPool_AssignResources_WarmPoolEmpty tests error is returned if the warm pool is empty
func TestPool_AssignResource_WarmPoolEmpty(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 5, false)

	_, shouldReconcile, err := warmPool.AssignResource(pod3)

	assert.Error(t, ErrWarmPoolEmpty, err)
	assert.True(t, shouldReconcile)
}

// TestPool_AssignResource_CoolDown tests error is returned if the resource are being cooled down
func TestPool_AssignResource_CoolDown(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)
	warmPool.coolDownQueue = append(warmPool.coolDownQueue, CoolDownResource{
		Resource: Resource{GroupID: res3, ResourceID: res3}})

	_, shouldReconcile, err := warmPool.AssignResource(pod3)

	assert.Error(t, ErrResourceAreBeingCooledDown, err)
	assert.False(t, shouldReconcile)
}

// TestPool_FreeResource tests no error is returned on freeing a used resource
func TestPool_FreeResource(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	shouldReconcile, err := warmPool.FreeResource(pod2, res2)
	_, present := warmPool.usedResources[pod2]

	assert.NoError(t, err)
	assert.True(t, shouldReconcile)
	assert.False(t, present)
	assert.Equal(t, res2, warmPool.coolDownQueue[0].Resource.ResourceID)
}

// TestPool_FreeResource_isNotAssigned test error is returned if trying to free a resource that doesn't belong to any
// owner
func TestPool_FreeResource_isNotAssigned(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	shouldReconcile, err := warmPool.FreeResource(pod3, res3)

	assert.Error(t, ErrResourceDoesntExist, err)
	assert.False(t, shouldReconcile)
}

// TestPool_FreeResource_IncorrectOwner tests error is returned if incorrect owner id is passed
func TestPool_FreeResource_IncorrectOwner(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	shouldReconcile, err := warmPool.FreeResource(pod2, res1)

	assert.Error(t, ErrIncorrectResourceOwner, err)
	assert.False(t, shouldReconcile)
}

// TestPool_UpdatePool_OperationCreate_Succeed tests resources are added to the warm pool if resource are created
// successfully
func TestPool_UpdatePool_OperationCreate_Succeed(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	createdResources := []string{res3, res4}
	shouldReconcile := warmPool.UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     createdResources,
		ResourceCount: 2,
	}, true, false)

	warmResources := make(map[string][]Resource)
	warmResources[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	warmResources[res4] = []Resource{{GroupID: res4, ResourceID: res4}}
	// Resources should be added to warm pool
	assert.Equal(t, warmResources, warmPool.warmResources)
	assert.False(t, shouldReconcile)
}

// TestPool_UpdatePool_OperationCreate_Failed tests that reconciler is triggered when create operation fails
func TestPool_UpdatePool_OperationCreate_Failed(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	shouldReconcile := warmPool.UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationCreate,
		Resources:     nil,
		ResourceCount: 2,
	}, false, false)

	assert.True(t, shouldReconcile)
	assert.True(t, warmPool.reSyncRequired)
}

// TestPool_UpdatePool_OperationDelete tests that reconciler is not triggered again if delete operation succeeds
func TestPool_UpdatePool_OperationDelete_Succeed(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	shouldReconcile := warmPool.UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     nil,
		ResourceCount: 1,
	}, true, false)

	// Assert resources are not added back to the warm pool
	assert.Zero(t, len(warmPool.warmResources))
	assert.False(t, shouldReconcile)
}

// TestPool_UpdatePool_OperationDelete_Failed tests resources are added back to the warm pool if delete fails
func TestPool_UpdatePool_OperationDelete_Failed(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)
	failedResources := []string{res3, res4}
	shouldReconcile := warmPool.UpdatePool(&worker.WarmPoolJob{
		Operations:    worker.OperationDeleted,
		Resources:     failedResources,
		ResourceCount: 2,
	}, false, false)

	failed := make(map[string][]Resource)
	failed[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	failed[res4] = []Resource{{GroupID: res4, ResourceID: res4}}

	// Assert resources are added back to the warm pool
	assert.Equal(t, failed, warmPool.warmResources)
	assert.True(t, shouldReconcile)
}

// TestPool_ProcessCoolDownQueue tests that item are added back to the warm pool once they have cooled down
func TestPool_ProcessCoolDownQueue(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)
	warmPool.coolDownQueue = []CoolDownResource{
		{Resource: Resource{GroupID: res3, ResourceID: res3}, DeletionTimestamp: time.Now().Add(-time.Second * 33)},
		{Resource: Resource{GroupID: res4, ResourceID: res4}, DeletionTimestamp: time.Now().Add(-time.Second * 32)},
		{Resource: Resource{GroupID: res5, ResourceID: res5}, DeletionTimestamp: time.Now().Add(-time.Second * 10)},
	}

	expectedWarm := make(map[string][]Resource)
	expectedWarm[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	expectedWarm[res4] = []Resource{{GroupID: res4, ResourceID: res4}}

	needFurtherProcessing := warmPool.ProcessCoolDownQueue()

	// As resource 5 is yet not deleted
	assert.True(t, needFurtherProcessing)
	// Assert resources are added back to the warm pool
	assert.Equal(t, expectedWarm, warmPool.warmResources)
	// Assert resource that is not cooled down is still in the queue
	assert.Equal(t, res5, warmPool.coolDownQueue[0].Resource.ResourceID)
}

// TestPool_ProcessCoolDownQueue_NoFurtherProcessingRequired tests that if all the items of the cool down queue are
// processed it should be empty
func TestPool_ProcessCoolDownQueue_NoFurtherProcessingRequired(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 3, false)

	warmPool.coolDownQueue = []CoolDownResource{
		{Resource: Resource{GroupID: res3, ResourceID: res3}, DeletionTimestamp: time.Now().Add(-time.Second * 33)}}

	needFurtherProcessing := warmPool.ProcessCoolDownQueue()

	// Cool down queue should now be empty
	assert.Zero(t, len(warmPool.coolDownQueue))
	assert.False(t, needFurtherProcessing)
}

// TestPool_getPendingResources tests total pending resource returns the pending create and pending delete items
func TestPool_getPendingResources(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 7, false)
	warmPool.pendingCreate = 2
	warmPool.pendingDelete = 3

	assert.Equal(t, 5, warmPool.pendingDelete+warmPool.pendingCreate)
}

// TestPool_ReconcilePool_MaxCapacity tests reconciliation doesn't happen if the pod is at max capacity
func TestPool_ReconcilePool_MaxCapacity(t *testing.T) {
	warmResources := make(map[string][]Resource)
	warmResources[res1] = []Resource{{GroupID: res1, ResourceID: res1}}

	warmPool := getMockPool(poolConfig, usedResources, warmResources, 6, false)
	warmPool.pendingCreate = 1
	warmPool.pendingDelete = 1

	warmPool.coolDownQueue = append(warmPool.coolDownQueue, CoolDownResource{
		Resource: Resource{GroupID: res4, ResourceID: res4}})

	// used = 2, warm = 1, total pending = 2, cool down queue = 1, total = 6 & capacity = 6 => At max capacity
	job := warmPool.ReconcilePool()

	// no need to reconcile
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationReconcileNotRequired}, job)
}

// TestPool_ReconcilePool_NotRequired tests if the deviation from warm pool is equal to or less than the max deviation
// then reconciliation is not triggered
func TestPool_ReconcilePool_NotRequired(t *testing.T) {
	usedResourcesEmpty := map[string]Resource{}
	warmPoolResourcesEmpty := map[string][]Resource{}
	poolConfig.WarmIPTarget = 2
	poolConfig.MinIPTarget = 0
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmPoolResourcesEmpty, 7, false)
	warmPool.pendingCreate = 2

	job := warmPool.ReconcilePool()

	// deviation = 2(warmIPTarget) - 2(actual warmpool size + pending create) = 0
	// 0(deviation) > 0(max deviation) => false,
	// so no need create right now
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationReconcileNotRequired}, job)
}

// TestPool_ReconcilePool tests job with operation type create is returned when the warm pool deviates form max deviation
func TestPool_ReconcilePool_Create(t *testing.T) {
	usedResourcesEmpty := map[string]Resource{}
	warmPoolResourcesEmpty := map[string][]Resource{}
	poolConfig.WarmIPTarget = 2
	poolConfig.MinIPTarget = 0
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmPoolResourcesEmpty, 7, false)

	job := warmPool.ReconcilePool()

	// deviation = 2(warmIPTarget) - 0(actual warm pool size + pending create) = 0
	// 2 (deviation) >= 0 (max deviation) => true, so need to create 2 resources
	// create (deviation)2 resources
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationCreate, ResourceCount: 2}, job)
	assert.Equal(t, 2, warmPool.pendingCreate)
}

// TestPool_ReconcilePool_Create_LimitByMaxCapacity tests when the warm pool deviates from max deviation and the deviation
// is greater than the capacity of the pool, then only resources upto the max capacity are created
func TestPool_ReconcilePool_Create_LimitByMaxCapacity(t *testing.T) {
	usedResources6 := map[string]Resource{
		res1: {GroupID: grp1, ResourceID: res1},
		res2: {GroupID: grp2, ResourceID: res2},
		res3: {GroupID: grp3, ResourceID: res3},
		res4: {GroupID: grp4, ResourceID: res4},
		res5: {GroupID: grp5, ResourceID: res5},
		res6: {GroupID: grp6, ResourceID: res6},
	}
	warmPoolResourcesEmpty := map[string][]Resource{}
	poolConfig.WarmIPTarget = 2
	poolConfig.MinIPTarget = 0
	warmPool := getMockPool(poolConfig, usedResources6, warmPoolResourcesEmpty, 7, false)

	job := warmPool.ReconcilePool()

	// deviation = 2(warmIPTarget) - 0(actual warmpool size + pending create) = 2
	// 2 (deviation) >= 0 (max deviation) => true, so need to create 2 resources
	// 6 resources are already pending creation when the ENI has a capacity of 7
	// Since the remaining capacity is just 1, so we create 1 resource instead
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationCreate, ResourceCount: 1}, job)
	assert.Equal(t, 1, warmPool.pendingCreate)
}

// TestPool_ReconcilePool_Delete_NotRequired tests that if the warm pool is over the desired warm pool size but has not
// exceeded the max deviation then we don't return a delete job
func TestPool_ReconcilePool_Delete_NotRequired(t *testing.T) {
	usedResourcesEmpty := map[string]Resource{}
	poolConfig.WarmIPTarget = 2
	poolConfig.MinIPTarget = 0
	poolConfig.MaxDeviation = 1
	warmResources3 := make(map[string][]Resource)
	warmResources3[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	warmResources3[res4] = []Resource{{GroupID: res4, ResourceID: res4}}
	warmResources3[res5] = []Resource{{GroupID: res5, ResourceID: res5}}
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmResources3, 7, false)

	job := warmPool.ReconcilePool()

	// deviation = 2(warmIPTarget) - 3(actual warmpool size) = -1,
	// -1 (deviation) > 1 (max deviation) => false, so no need delete
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationReconcileNotRequired}, job)
	assert.Equal(t, warmPool.pendingDelete, 0)
}

// TestPool_ReconcilePool_Delete tests that if the warm pool is over the desired warm pool size and has exceed the max
// deviation then we issue a return a delete job
func TestPool_ReconcilePool_Delete(t *testing.T) {
	usedResourcesEmpty := make(map[string]Resource)
	poolConfig.WarmIPTarget = 2
	poolConfig.MinIPTarget = 0
	warmResources4 := map[string][]Resource{
		res1: {{GroupID: res3, ResourceID: res1}},
		res2: {{GroupID: res3, ResourceID: res2}},
		res3: {{GroupID: res3, ResourceID: res3}},
		res4: {{GroupID: res3, ResourceID: res4}},
	}
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmResources4, 7, false)

	job := warmPool.ReconcilePool()
	// deviation = 2(warmIPTarget) - 4(actual warmpool) = -2,
	//|-2| (deviation) > 0(max deviation) => true, need to delete
	// since the warm resources is a map, there is no particular order to delete ip address from secondary ip pool,
	// we can't assert which two ips would get deleted here
	assert.Equal(t, 2, job.ResourceCount)
	assert.Equal(t, worker.OperationDeleted, job.Operations)
	assert.Equal(t, 2, warmPool.pendingDelete)
}

func TestPool_Reconcile_ReSync(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, map[string][]Resource{}, 4, false)

	warmPool.reSyncRequired = true
	warmPool.nodeName = nodeName

	job := warmPool.ReconcilePool()
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationReSyncPool, NodeName: nodeName}, job)

	warmPool.pendingDelete = 1
	job = warmPool.ReconcilePool()
	assert.Equal(t, job, &worker.WarmPoolJob{
		Pool:       warmPool,
		Operations: worker.OperationReconcileNotRequired,
	})
}

func TestPool_ReSync(t *testing.T) {
	warm := make(map[string][]Resource)
	warm[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	warm[res4] = []Resource{{GroupID: res4, ResourceID: res4}}

	warm2 := make(map[string][]Resource)
	warm2[res3] = []Resource{{GroupID: res3, ResourceID: res3}}
	warm2[res7] = []Resource{{GroupID: res7, ResourceID: res7}}

	coolDown := []CoolDownResource{
		{Resource: Resource{GroupID: res5, ResourceID: res5}},
		{Resource: Resource{GroupID: res6, ResourceID: res6}},
	}

	tests := []struct {
		name string

		shouldResync bool

		warmPool      map[string][]Resource
		coolDownQueue []CoolDownResource

		expectedWarmPool      map[string][]Resource
		expectedCoolDownQueue []CoolDownResource

		upstreamResources []string
	}{
		{
			name:                  "when re-sync flag is not set, don't sync",
			shouldResync:          false,
			warmPool:              warm,
			coolDownQueue:         coolDown,
			expectedWarmPool:      warm,
			expectedCoolDownQueue: coolDown,
		},
		{
			name:                  "when upstream and pool state match",
			shouldResync:          true,
			warmPool:              warm,
			coolDownQueue:         coolDown,
			expectedWarmPool:      warm,
			expectedCoolDownQueue: coolDown,
			upstreamResources:     []string{res1, res2, res3, res4, res5, res6},
		},
		{
			name:                  "when upstream and pool are out of sync",
			shouldResync:          true,
			warmPool:              warm,
			coolDownQueue:         coolDown,
			expectedWarmPool:      warm2,
			expectedCoolDownQueue: []CoolDownResource{{Resource: Resource{GroupID: res6, ResourceID: res6}}},
			//Resource 4, 6 and got deleted from upstream and resource 7 added
			upstreamResources: []string{res1, res2, res3, res6, res7},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			warmPool := getMockPool(poolConfig, usedResources, test.warmPool, 7, false)
			warmPool.coolDownQueue = test.coolDownQueue
			warmPool.reSyncRequired = test.shouldResync

			warmPool.ReSync(test.upstreamResources)

			assert.False(t, warmPool.reSyncRequired)
			assert.True(t, reflect.DeepEqual(warmPool.usedResources, usedResources))
			assert.True(t, reflect.DeepEqual(warmPool.warmResources, test.expectedWarmPool))
			assert.ElementsMatch(t, warmPool.coolDownQueue, test.expectedCoolDownQueue)
		})
	}
}

func TestPool_GetAssignedResource(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, nil, 7, false)

	resID, found := warmPool.GetAssignedResource(pod1)
	assert.True(t, found)
	assert.Equal(t, resID, res1)

	resID, found = warmPool.GetAssignedResource(pod3)
	assert.False(t, found)
	assert.Equal(t, resID, "")
}

func TestPool_Introspect(t *testing.T) {
	coolingResources := []CoolDownResource{{
		Resource: Resource{GroupID: res6, ResourceID: res6},
	}}
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResources, 7, false)
	warmPool.coolDownQueue = coolingResources
	resp := warmPool.Introspect()
	assert.True(t, reflect.DeepEqual(warmPool.usedResources, resp.UsedResources))
	assert.True(t, reflect.DeepEqual(warmPool.warmResources, resp.WarmResources))
	assert.ElementsMatch(t, warmPool.coolDownQueue, resp.CoolingResources)
}

func TestPool_SetToDraining_SecondaryIP_Pool(t *testing.T) {
	usedResourcesEmpty := map[string]Resource{}
	warmPoolResources2 := map[string][]Resource{
		res2: {{GroupID: res2, ResourceID: res2}},
		res3: {{GroupID: res3, ResourceID: res3}},
	}
	poolConfig.WarmIPTarget = 1
	poolConfig.MinIPTarget = 0
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmPoolResources2, 7, false)
	job := warmPool.SetToDraining()

	// Both 2 warm secondary IP addresses need to be deleted, warm pool should drain to zero
	assert.Equal(t, worker.OperationDeleted, job.Operations)
	expectedDeletedCount := 2
	assert.Equal(t, expectedDeletedCount, job.ResourceCount)
	assert.Equal(t, expectedDeletedCount, len(job.Resources))
	assert.Equal(t, expectedDeletedCount, warmPool.pendingDelete)
	assert.Equal(t, 0, warmPool.pendingCreate)
}

func TestPool_SetToDraining_PD_Pool(t *testing.T) {
	usedResourcesPrefix := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
		pod2: {GroupID: grp2, ResourceID: res2},
		pod3: {GroupID: grp3, ResourceID: res4},
	}
	warmPool := getMockPool(poolConfig, usedResourcesPrefix, warmPoolResourcesPrefix, 224, true)
	job := warmPool.SetToDraining()

	// there's only 1 free group grp-7, so the job is deleting 1 prefix and pendingDelete is 16 ips
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationDeleted, Resources: []string{"grp-7"}, ResourceCount: 1}, job)
	assert.Equal(t, 16, warmPool.pendingDelete)
}

func TestPool_SetToActive_SecondaryIP_Pool(t *testing.T) {
	usedResourcesEmpty := map[string]Resource{}
	warmPoolResources1 := map[string][]Resource{
		res3: {
			{GroupID: res3, ResourceID: res3},
		},
	}
	poolConfig.WarmIPTarget = 1
	poolConfig.MinIPTarget = 0
	warmPool := getMockPool(poolConfig, usedResourcesEmpty, warmPoolResources1, 7, false)
	newConfig := &config.WarmPoolConfig{
		DesiredSize:  4,
		WarmIPTarget: 4,
	}
	job := warmPool.SetToActive(newConfig)

	// 3 secondary IP addresses need to be created
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationCreate, ResourceCount: 3}, job)
	assert.Equal(t, 3, warmPool.pendingCreate)
}

func TestPool_SetToActive_PD_Pool(t *testing.T) {
	emptyConfig := &config.WarmPoolConfig{}
	warmPool := getMockPool(emptyConfig, usedResources, nil, 224, true)
	// note that without passing any values for warm targets, the pool still uses its default values
	newConfig := &config.WarmPoolConfig{DesiredSize: config.IPv4PDDefaultWPSize, WarmPrefixTarget: 1}
	job := warmPool.SetToActive(newConfig)

	// no warm resource, will allocate 1 prefix to satisfy default warm pool config
	assert.Equal(t, &worker.WarmPoolJob{Pool: warmPool, Operations: worker.OperationCreate, ResourceCount: 1}, job)
	assert.Equal(t, 16, warmPool.pendingCreate)
}

func TestFindFreeGroup(t *testing.T) {
	groupIDs := findFreeGroup(warmPoolResources, 1)
	assert.ElementsMatch(t, []string{res3}, groupIDs)

	// empty warm pool should return empty group id since no group has resource
	groupIDs = findFreeGroup(nil, 1)
	assert.ElementsMatch(t, []string{}, groupIDs)

	// grp3 with 3 resources is deemed free, the others don't have enough resources available
	groupIDs = findFreeGroup(warmPoolResourcesPrefix, 3)
	assert.ElementsMatch(t, []string{grp3}, groupIDs)
}

func TestFindMinGroup(t *testing.T) {
	// should not return grp4 since empty resource group is ignored
	groupID, count := findMinGroup(warmPoolResourcesPrefix)
	assert.Equal(t, grp1, groupID)
	assert.Equal(t, 1, count)

	// since grp5 and grp6 have same number of resources, it will return one of them
	_, count = findMinGroup(warmPoolResourcesSameCount)
	assert.Equal(t, 2, count)
}

func TestAssignResourceFromAnyGroup_SecondaryIP_Pool(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResources, 7, false)
	resource := warmPool.assignResourceFromAnyGroup()
	// since there's only one resource in the map, we can assert which resource is returned
	assert.Equal(t, Resource{GroupID: res3, ResourceID: res3}, resource)
}

func TestAssignResourceFromAnyGroup_PD_Pool(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResourcesPrefix, 7, true)
	resource := warmPool.assignResourceFromAnyGroup()
	// since it can assign any resource from the map, it's hard to assert which resource is assigned
	assert.NotNil(t, resource)
	assert.Equal(t, numResourcesFromMap(warmPoolResourcesPrefix)-1, numResourcesFromMap(warmPool.warmResources))
}

func TestAssignResourceFromMinGroup_SecondaryIP_Pool(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResources, 7, false)
	resource := warmPool.assignResourceFromMinGroup()
	// res3 is the min group with only one resource free
	assert.Equal(t, Resource{GroupID: res3, ResourceID: res3}, resource)
}

func TestAssignResourceFromMinGroup_PD_Pool(t *testing.T) {
	warmPool := getMockPool(poolConfig, usedResources, warmPoolResourcesPrefix, 7, true)
	resource := warmPool.assignResourceFromMinGroup()
	// grp1 is the min group with only one resource free
	assert.Equal(t, Resource{GroupID: grp1, ResourceID: res1}, resource)

	// next min group is grp2 with 2 resources free
	resource2 := warmPool.assignResourceFromMinGroup()
	assert.Equal(t, grp2, resource2.GroupID)

	resource3 := warmPool.assignResourceFromMinGroup()
	assert.Equal(t, grp2, resource3.GroupID)

	// next min group is grp3 with 3 resources free
	resource4 := warmPool.assignResourceFromMinGroup()
	assert.Equal(t, grp3, resource4.GroupID)
}

func TestGetPDDeviation_TargetNotSet(t *testing.T) {
	// since no target is specified, will use default values here
	pdPool := getMockPool(poolConfig, nil, nil, 224, true)
	deviation := pdPool.getPDDeviation()

	// pool is empty, default warm ip target is 1, default minimum ip target is 3
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_InvalidTarget_Zero(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, nil, 224, true)

	deviation := pdPool.getPDDeviation()

	// since invalid target is specified, will use default values here
	assert.Equal(t, config.IPv4PDDefaultWarmIPTargetSize, pdPool.warmPoolConfig.WarmIPTarget)
	assert.Equal(t, config.IPv4PDDefaultMinIPTargetSize, pdPool.warmPoolConfig.MinIPTarget)
	assert.Equal(t, config.IPv4PDDefaultWarmPrefixTargetSize, pdPool.warmPoolConfig.WarmPrefixTarget)
	// pool is empty, need 1 more prefix (i.e. 16 ips) to satisfy the default targets
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_InvalidTarget_Negative(t *testing.T) {
	poolConfig.MinIPTarget = -20
	poolConfig.WarmIPTarget = -10
	poolConfig.WarmPrefixTarget = -100
	pdPool := getMockPool(poolConfig, nil, nil, 7, false)

	deviation := pdPool.getPDDeviation()

	// since invalid target is specified, will use default values here
	assert.Equal(t, config.IPv4PDDefaultWarmIPTargetSize, pdPool.warmPoolConfig.WarmIPTarget)
	assert.Equal(t, config.IPv4PDDefaultMinIPTargetSize, pdPool.warmPoolConfig.MinIPTarget)
	assert.Equal(t, -100, pdPool.warmPoolConfig.WarmPrefixTarget)
	// pool is empty, need 1 more prefix (i.e. 16 ips) to satisfy the default targets
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_InvalidTarget_Negative_WarmPrefixTarget(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = -100
	pdPool := getMockPool(poolConfig, nil, nil, 7, false)

	deviation := pdPool.getPDDeviation()

	// since invalid target is specified, will use default values here
	assert.Equal(t, config.IPv4PDDefaultWarmIPTargetSize, pdPool.warmPoolConfig.WarmIPTarget)
	assert.Equal(t, config.IPv4PDDefaultMinIPTargetSize, pdPool.warmPoolConfig.MinIPTarget)
	assert.Equal(t, -100, pdPool.warmPoolConfig.WarmPrefixTarget)
	// pool is empty, need 1 more prefix (i.e. 16 ips) to satisfy the default targets
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_WarmPrefixTarget_NeedMore(t *testing.T) {
	// since min ip target and warm ip target are 0, warm prefix target is effective
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 2
	pdPool := getMockPool(poolConfig, usedResources, warmPoolResourcesPrefix, 224, true)

	deviation := pdPool.getPDDeviation()

	// since 1 prefix free, need 1 more prefix to satisfy the warm prefix target of 2
	assert.Equal(t, 1, len(findFreeGroup(warmPoolResourcesPrefix, NumIPv4AddrPerPrefix)))
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_MinIPTarget_NeedLess(t *testing.T) {
	poolConfig.MinIPTarget = 10
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)
	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, min ip target needs 10 (1 prefix) - 22 (2 prefix) = -1 prefix changed, which is -16 deviation in ips
	assert.Equal(t, -16, deviation)
}

func TestGetPDDeviation_MinIPTarget_NeedLess_NoChange(t *testing.T) {
	poolConfig.MinIPTarget = 20
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)
	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, min ip target needs 20 (2 prefix) - 22 (2 prefix) = 0 prefix changed, which is 0 deviation in ips
	assert.Equal(t, 0, deviation)
}

func TestGetPDDeviation_MinIPTarget_NeedMore(t *testing.T) {
	poolConfig.MinIPTarget = 33
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)

	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, min ip target needs 33 (3 prefix) - 22 (2 prefix) = 1 prefix changed, which is 16 deviation in ips
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_MinIPTarget_NeedMore_NoChange(t *testing.T) {
	poolConfig.MinIPTarget = 25
	poolConfig.WarmIPTarget = 0
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)

	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, min ip target needs 25 (2 prefix) - 22 (2 prefix) = 0 prefix changed, which is 0 deviation in ips
	assert.Equal(t, 0, deviation)
}

func TestGetPDDeviation_WarmIPTarget_NeedLess(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 5
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)
	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, warm ip target needs 5 (1 prefix) - 22 (2 prefix) = -1 prefix changed, which is -16 deviation in ips
	assert.Equal(t, -16, deviation)
}

func TestGetPDDeviation_WarmIPTarget_NeedLess_NoChange(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 17
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)
	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, warm ip target needs 17 (2 prefix) - 22 (2 prefix) = 0 prefix changed, which is 0 deviation in ips
	assert.Equal(t, 0, deviation)
}

func TestGetPDDeviation_WarmIPTarget_NeedMore(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 33
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)

	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, warm ip target needs 33 (3 prefix) - 22 (2 prefix) = 1 prefix changed, which is 16 deviation in ips
	assert.Equal(t, 16, deviation)
}

func TestGetPDDeviation_WarmIPTarget_NeedMore_NoChange(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 30
	poolConfig.WarmPrefixTarget = 0
	pdPool := getMockPool(poolConfig, nil, warmPoolResourcesPrefix, 224, true)

	deviation := pdPool.getPDDeviation()
	// currently 22 warm resources, warm ip target needs 30 (2 prefix) - 22 (2 prefix) = 0 prefix changed, which is 0 deviation in ips
	assert.Equal(t, 0, deviation)
}

func TestNumResourcesFromMap(t *testing.T) {
	count := numResourcesFromMap(warmPoolResourcesPrefix)
	assert.Equal(t, 22, count)

	count = numResourcesFromMap(map[string][]Resource{grp5: {Resource{grp5, res5}}})
	assert.Equal(t, 1, count)

	count = numResourcesFromMap(map[string][]Resource{})
	assert.Equal(t, 0, count)

	count = numResourcesFromMap(map[string][]Resource{grp5: {}})
	assert.Equal(t, 0, count)
}

// TestCalcSecondaryIPDeviation_PDDisabledAndInvalidZeroTargets tests the pool calculation when prefix delegation is disabled, and secondary IP mode is active
// Zero values for minIPTarget and warmIPTarget are permitted because the user should have the flexibility to configure as little as zero minimum and warm IP targets
// Note that at current time, implementation in 'loader.go' prevents these zero values from being propagated, and instead overrides warm-ip-target with a default value of 1 so warmpool always has an available IP
func TestCalcSecondaryIPDeviation_PDDisabledAndInvalidZeroTargets(t *testing.T) {
	poolConfig.MinIPTarget = 0
	poolConfig.WarmIPTarget = 0
	pdPool := getMockPool(poolConfig, nil, nil, 7, false)

	deviation := pdPool.calculateSecondaryIPDeviation()
	assert.Equal(t, 0, pdPool.warmPoolConfig.WarmIPTarget)
	assert.Equal(t, 0, pdPool.warmPoolConfig.MinIPTarget)
	assert.Equal(t, 0, deviation)
}

func TestCalcSecondaryIPDeviation_InvalidMinIPTargetSet_UsesDefaultConfig(t *testing.T) {
	createTestCase := func(minIPTarget int) deviationCalcTestCase {
		return deviationCalcTestCase{
			warmPoolConfig: &config.WarmPoolConfig{
				DesiredSize: 1,
				MinIPTarget: minIPTarget,
			},
			isPDPool:           false,
			warmResources:      map[string][]Resource{},
			usedResources:      map[string]Resource{},
			capacity:           14,
			expectedMinIPSize:  config.IPv4DefaultWinMinIPTarget,
			expectedWarmIPSize: config.IPv4DefaultWinWarmIPTarget,
			expectedDeviation:  0,
		}
	}
	testCases := map[string]deviationCalcTestCase{
		"InvalidNegativeValue1": createTestCase(-1),
		"InvalidNegativeValue2": createTestCase(-10),
		"InvalidNegativeValue3": createTestCase(-100),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sIPPool := getMockPool(tc.warmPoolConfig, tc.usedResources, tc.warmResources, tc.capacity, tc.isPDPool)
			sIPPool.calculateSecondaryIPDeviation()
			assert.Equal(t, tc.expectedMinIPSize, sIPPool.warmPoolConfig.MinIPTarget)
		})
	}
}

func TestCalcSecondaryIPDeviation_InvalidWarmIPTargetSet_UsesDefaultConfig(t *testing.T) {
	createTestCase := func(warmIPTarget int) deviationCalcTestCase {
		return deviationCalcTestCase{
			warmPoolConfig: &config.WarmPoolConfig{
				DesiredSize:  1,
				WarmIPTarget: warmIPTarget,
			},
			isPDPool:           false,
			warmResources:      map[string][]Resource{},
			usedResources:      map[string]Resource{},
			capacity:           14,
			expectedMinIPSize:  config.IPv4DefaultWinMinIPTarget,
			expectedWarmIPSize: config.IPv4DefaultWinWarmIPTarget,
			expectedDeviation:  config.IPv4DefaultWinMinIPTarget,
		}
	}
	testCases := map[string]deviationCalcTestCase{
		"InvalidNegativeValue1": createTestCase(-1),
		"InvalidNegativeValue2": createTestCase(-10),
		"InvalidNegativeValue3": createTestCase(-100),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sIPPool := getMockPool(tc.warmPoolConfig, tc.usedResources, tc.warmResources, tc.capacity, tc.isPDPool)
			sIPPool.calculateSecondaryIPDeviation()
			assert.Equal(t, tc.expectedWarmIPSize, sIPPool.warmPoolConfig.WarmIPTarget)
		})
	}
}

func TestCalcSecondaryIPDeviation_OnlyWarmIPTargetSetToNonZero_ExpectedDeviation(t *testing.T) {
	createTestCase := func(warmIPTarget int, pendingCreate int, expectedDeviation int, warmResources map[string][]Resource, usedResources map[string]Resource) deviationCalcTestCase {
		return deviationCalcTestCase{
			warmPoolConfig: &config.WarmPoolConfig{
				DesiredSize:  1,
				WarmIPTarget: warmIPTarget,
				MinIPTarget:  0,
			},
			isPDPool:           false,
			pendingCreate:      pendingCreate,
			warmResources:      warmResources,
			usedResources:      usedResources,
			expectedWarmIPSize: warmIPTarget,
			expectedMinIPSize:  0,
			expectedDeviation:  expectedDeviation,
		}
	}

	usedResourcesEmpty := map[string]Resource{}
	usedResources1 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
	}
	usedResources2 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
		pod2: {GroupID: grp2, ResourceID: res2},
	}
	warmResourcesEmpty := make(map[string][]Resource)
	warmResources1 := make(map[string][]Resource)
	warmResources1[res1] = []Resource{{GroupID: res1, ResourceID: res1}}
	warmResources2 := make(map[string][]Resource)
	warmResources2[res1] = []Resource{{GroupID: res1, ResourceID: res1}, {GroupID: res2, ResourceID: res2}}

	testCases := map[string]deviationCalcTestCase{
		"ResourcesNeedToBeDeleted1":             createTestCase(1, 0, -1, warmResources2, usedResourcesEmpty),
		"NoResourcesInUseNoWarmNoPendingCreate": createTestCase(3, 0, 3, warmResourcesEmpty, usedResourcesEmpty),
		"SomePendingResourcesScenario1":         createTestCase(2, 2, 0, warmResourcesEmpty, usedResourcesEmpty),
		"SomePendingResourcesScenario2":         createTestCase(2, 1, 1, warmResourcesEmpty, usedResourcesEmpty),
		"SomeWarmResourcesScenario1":            createTestCase(2, 0, 1, warmResources1, usedResourcesEmpty),
		"SomeWarmResourcesScenario2":            createTestCase(2, 0, 0, warmResources2, usedResourcesEmpty),
		"SomeUsedResourcesScenario1":            createTestCase(2, 0, 2, warmResourcesEmpty, usedResources1),
		"SomeUsedResourcesScenario2":            createTestCase(2, 0, 2, warmResourcesEmpty, usedResources2),
		"ComplexScenario1":                      createTestCase(3, 1, 0, warmResources2, usedResources1),
		"ComplexScenario2":                      createTestCase(3, 2, 0, warmResources1, usedResources2),
		"ComplexScenario3":                      createTestCase(3, 1, 0, warmResources2, usedResources2),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sIPPool := getMockPool(tc.warmPoolConfig, tc.usedResources, tc.warmResources, tc.capacity, tc.isPDPool)
			sIPPool.pendingCreate = tc.pendingCreate
			deviation := sIPPool.calculateSecondaryIPDeviation()
			assert.Equal(t, tc.expectedWarmIPSize, sIPPool.warmPoolConfig.WarmIPTarget)
			assert.Equal(t, tc.expectedMinIPSize, sIPPool.warmPoolConfig.MinIPTarget)
			assert.Equal(t, tc.expectedDeviation, deviation)
		})
	}
}

func TestCalcSecondaryIPDeviation_OnlyMinIPTargetSetToNonZero_ExpectedDeviation(t *testing.T) {
	createTestCase := func(minIPTarget int, pendingCreate int, expectedDeviation int, warmResources map[string][]Resource, usedResources map[string]Resource) deviationCalcTestCase {
		return deviationCalcTestCase{
			warmPoolConfig: &config.WarmPoolConfig{
				DesiredSize:  1,
				WarmIPTarget: 1,
				MinIPTarget:  minIPTarget,
			},
			isPDPool:           false,
			pendingCreate:      pendingCreate,
			warmResources:      warmResources,
			usedResources:      usedResources,
			expectedMinIPSize:  minIPTarget,
			expectedWarmIPSize: 1,
			expectedDeviation:  expectedDeviation,
		}
	}

	usedResourcesEmpty := map[string]Resource{}
	usedResources1 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
	}
	usedResources2 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
		pod2: {GroupID: grp2, ResourceID: res2},
	}
	warmResourcesEmpty := make(map[string][]Resource)
	warmResources1 := make(map[string][]Resource)
	warmResources1[res1] = []Resource{{GroupID: res1, ResourceID: res1}}
	warmResources2 := make(map[string][]Resource)
	warmResources2[res1] = []Resource{{GroupID: res1, ResourceID: res1}, {GroupID: res2, ResourceID: res2}}

	testCases := map[string]deviationCalcTestCase{
		"ResourcesNeedToBeDeleted":              createTestCase(0, 0, -1, warmResources2, usedResourcesEmpty),
		"NoResourcesInUseNoWarmNoPendingCreate": createTestCase(3, 0, 3, warmResourcesEmpty, usedResourcesEmpty),
		"SomePendingResourcesScenario1":         createTestCase(2, 2, 0, warmResourcesEmpty, usedResourcesEmpty),
		"SomePendingResourcesScenario2":         createTestCase(2, 1, 1, warmResourcesEmpty, usedResourcesEmpty),
		"SomeWarmResourcesScenario1":            createTestCase(2, 0, 1, warmResources1, usedResourcesEmpty),
		"SomeWarmResourcesScenario2":            createTestCase(2, 0, 0, warmResources2, usedResourcesEmpty),
		"SomeUsedResourcesScenario1":            createTestCase(2, 0, 1, warmResourcesEmpty, usedResources1),
		"SomeUsedResourcesScenario2":            createTestCase(2, 0, 1, warmResourcesEmpty, usedResources2),
		"ComplexScenario1":                      createTestCase(5, 1, 2, warmResources1, usedResources1),
		"ComplexScenario2":                      createTestCase(5, 3, -2, warmResources2, usedResources2),
		"ComplexScenario3":                      createTestCase(5, 2, 0, warmResources2, usedResources1),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sIPPool := getMockPool(tc.warmPoolConfig, tc.usedResources, tc.warmResources, tc.capacity, tc.isPDPool)
			sIPPool.pendingCreate = tc.pendingCreate
			deviation := sIPPool.calculateSecondaryIPDeviation()
			assert.Equal(t, tc.expectedWarmIPSize, sIPPool.warmPoolConfig.WarmIPTarget)
			assert.Equal(t, tc.expectedMinIPSize, sIPPool.warmPoolConfig.MinIPTarget)
			assert.Equal(t, tc.expectedDeviation, deviation)
		})
	}
}

func TestCalcSecondaryIPDeviation_MinIPTargetAndWarmIPTargetSet_ExpectedDeviation(t *testing.T) {
	createTestCase := func(minIPTarget int, warmIPTarget int, pendingCreate int, expectedDeviation int, warmResources map[string][]Resource, usedResources map[string]Resource) deviationCalcTestCase {
		return deviationCalcTestCase{
			warmPoolConfig: &config.WarmPoolConfig{
				DesiredSize:  1,
				WarmIPTarget: warmIPTarget,
				MinIPTarget:  minIPTarget,
			},
			isPDPool:           false,
			pendingCreate:      pendingCreate,
			warmResources:      warmResources,
			usedResources:      usedResources,
			expectedMinIPSize:  minIPTarget,
			expectedWarmIPSize: warmIPTarget,
			expectedDeviation:  expectedDeviation,
		}
	}

	usedResourcesEmpty := map[string]Resource{}
	usedResources1 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
	}
	usedResources2 := map[string]Resource{
		pod1: {GroupID: grp1, ResourceID: res1},
		pod2: {GroupID: grp2, ResourceID: res2},
	}
	warmResourcesEmpty := make(map[string][]Resource)
	warmResources1 := make(map[string][]Resource)
	warmResources1[res1] = []Resource{{GroupID: res1, ResourceID: res1}}
	warmResources2 := make(map[string][]Resource)
	warmResources2[res1] = []Resource{{GroupID: res1, ResourceID: res1}, {GroupID: res2, ResourceID: res2}}
	warmResources5 := make(map[string][]Resource)
	warmResources5[res1] = []Resource{
		{GroupID: res1, ResourceID: res1},
		{GroupID: res2, ResourceID: res2},
		{GroupID: res3, ResourceID: res3},
		{GroupID: res4, ResourceID: res4},
		{GroupID: res5, ResourceID: res5},
	}

	testCases := map[string]deviationCalcTestCase{
		"Scenario1": createTestCase(1, 1, 0, 1, warmResourcesEmpty, usedResourcesEmpty),
		"Scenario2": createTestCase(5, 2, 0, 3, warmResources2, usedResourcesEmpty),
		"Scenario3": createTestCase(5, 2, 0, 0, warmResources5, usedResourcesEmpty),
		"Scenario4": createTestCase(0, 1, 0, -4, warmResources5, usedResourcesEmpty),
		"Scenario5": createTestCase(4, 5, 2, 1, warmResources2, usedResources1),
		"Scenario6": createTestCase(10, 5, 1, 7, warmResources1, usedResources1),
		"Scenario7": createTestCase(12, 12, 5, 5, warmResources2, usedResources2),
		"Scenario8": createTestCase(0, 1, 0, 0, warmResources1, usedResources1),
		"Scenario9": createTestCase(2, 1, 0, -1, warmResources2, usedResources1),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sIPPool := getMockPool(tc.warmPoolConfig, tc.usedResources, tc.warmResources, tc.capacity, tc.isPDPool)
			sIPPool.pendingCreate = tc.pendingCreate
			deviation := sIPPool.calculateSecondaryIPDeviation()
			assert.Equal(t, tc.expectedWarmIPSize, sIPPool.warmPoolConfig.WarmIPTarget)
			assert.Equal(t, tc.expectedMinIPSize, sIPPool.warmPoolConfig.MinIPTarget)
			assert.Equal(t, tc.expectedDeviation, deviation)
		})
	}
}

func TestPool_RetireWaitsForItsUsers(t *testing.T) {
	p := getMockPool(poolConfig, usedResources, warmPoolResources, 5, false)
	release, ok := p.Use()
	assert.True(t, ok)

	retired := make(chan struct{})
	go func() {
		p.Retire()
		close(retired)
	}()
	for p.use.TryRLock() { // fails once Retire waits
		p.use.RUnlock()
		runtime.Gosched()
	}
	select {
	case <-retired:
		assert.Fail(t, "the pool was retired while it was used")
	default:
	}
	release()
	<-retired
	_, ok = p.Use()
	assert.False(t, ok)
}
