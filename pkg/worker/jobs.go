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

package worker

import "k8s.io/apimachinery/pkg/types"

// Operations are the supported operations for on demand resource handler
type Operations string

const (
	OperationProcessDeleteQueue Operations = "ProcessDeleteQueue"
	// OperationReconcileNode represents a reconcile operation that reclaims dangling network interfaces using local cache
	OperationReconcileNode Operations = "ReconcileNode"
	// OperationCreate represents pods that are in created state
	OperationCreate Operations = "Create"
	// OperationDelete represents pods that have been deleted
	OperationDeleted Operations = "Deleted"
	// OperationDeleting represents pods that are being deleted
	OperationDeleting Operations = "Deleting"
	// OperationReconcileNotRequired represents job that don't need execution
	OperationReconcileNotRequired Operations = "NoReconcile"
	// OperationReSyncPool represents a job to re-sync a dirty pool
	OperationReSyncPool Operations = "ReSyncPool"
	// OperationDeleteNode represents the job to delete the node
	OperationDeleteNode Operations = "NodeDelete"
	// OperationClearCheckpoint represents the job that clears a removed node's CNINode checkpoint
	OperationClearCheckpoint Operations = "ClearCheckpoint"
)

// OnDemandJob represents the job that will be executed by the respective worker
type OnDemandJob struct {
	// Operation is the type of operation to perform on the given pod
	Operation Operations
	// UID is the unique ID of the pod
	UID string
	// PodName is the name of the pod
	PodName string
	// PodNamespace is the pod's namespace
	PodNamespace string
	// RequestCount is the number of resources to create for operations of type Create. Optional for other operations
	RequestCount int
	// NodeName is the k8s node name
	NodeName string
	// InstanceID is the EC2 instance the job was submitted for, set when the node name can be reused by a new instance
	InstanceID string
	// Registration is the node registration a DeleteNode job was scheduled for; the delete no-ops once the instance has
	// registered again, so a re-initialized node keeps its trunk.
	Registration any `json:"-"`
}

// NewOnDemandDeleteJob returns an on demand job for operation Create or Update
func NewOnDemandCreateJob(podNamespace string, podName string, requestCount int) OnDemandJob {
	return OnDemandJob{
		Operation:    OperationCreate,
		PodNamespace: podNamespace,
		PodName:      podName,
		RequestCount: requestCount,
	}
}

// NewOnDemandDeleteJob returns an on demand job for operation Deleted
func NewOnDemandDeletedJob(nodeName string, uid types.UID) OnDemandJob {
	return OnDemandJob{
		Operation: OperationDeleted,
		NodeName:  nodeName,
		UID:       string(uid),
	}
}

// NewOnDemandReconcileJob returns a reconcile job
func NewOnDemandReconcileNodeJob(nodeName string) OnDemandJob {
	return OnDemandJob{
		Operation: OperationReconcileNode,
		NodeName:  nodeName,
	}
}

// NewOnDemandProcessDeleteQueueJob returns a process delete queue job.
func NewOnDemandProcessDeleteQueueJob(nodeName string, instanceID string) OnDemandJob {
	return OnDemandJob{
		Operation:  OperationProcessDeleteQueue,
		NodeName:   nodeName,
		InstanceID: instanceID,
	}
}

// NewOnDemandDeleteNodeJob returns a delete node job for the given instance and its registration at scheduling time.
// The delete applies only while the cache still holds that exact registration, so a node re-initialized inside the
// delete window keeps its trunk (issue #733).
func NewOnDemandDeleteNodeJob(nodeName string, instanceID string, registration any) OnDemandJob {
	return OnDemandJob{
		Operation:    OperationDeleteNode,
		NodeName:     nodeName,
		InstanceID:   instanceID,
		Registration: registration,
	}
}

// NewOnDemandClearCheckpointJob returns a job that clears the CNINode checkpoint of a node no longer managed
func NewOnDemandClearCheckpointJob(nodeName, instanceID string) OnDemandJob {
	return OnDemandJob{
		Operation:  OperationClearCheckpoint,
		InstanceID: instanceID,
		NodeName:   nodeName,
	}
}

// WarmPool identifies the pool that queued a job, even when another pool reuses the node name.
type WarmPool interface {
	ReconcilePool() *WarmPoolJob
}

// WarmPoolJob represents the job for a resource handler for warm pool resources
type WarmPoolJob struct {
	Pool WarmPool `json:"-"`
	// Operation is the type of operation on warm pool
	Operations Operations
	// Resources can hold the resource to delete or the created resources
	Resources []string
	// ResourceCount is the number of resource to be created
	ResourceCount int
	// NodeName is the name of the node
	NodeName string
}

// NewWarmPoolCreateJob returns a job on warm pool of resource
func NewWarmPoolCreateJob(nodeName string, count int) *WarmPoolJob {
	return &WarmPoolJob{
		Operations:    OperationCreate,
		NodeName:      nodeName,
		ResourceCount: count,
	}
}

// NewWarmPoolReSyncJob returns a job to re-sync the warm pool with upstream
func NewWarmPoolReSyncJob(nodeName string) *WarmPoolJob {
	return &WarmPoolJob{
		Operations: OperationReSyncPool,
		NodeName:   nodeName,
	}
}

func NewWarmPoolDeleteJob(nodeName string, resourcesToDelete []string) *WarmPoolJob {
	return &WarmPoolJob{
		Operations:    OperationDeleted,
		NodeName:      nodeName,
		Resources:     resourcesToDelete,
		ResourceCount: len(resourcesToDelete),
	}
}

func NewWarmProcessDeleteQueueJob(nodeName string, pool WarmPool) *WarmPoolJob {
	return &WarmPoolJob{
		Operations: OperationProcessDeleteQueue,
		NodeName:   nodeName,
		Pool:       pool,
	}
}
