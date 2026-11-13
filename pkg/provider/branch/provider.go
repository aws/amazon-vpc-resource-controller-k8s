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
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/vpc"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/condition"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	rcHealthz "github.com/aws/amazon-vpc-resource-controller-k8s/pkg/healthz"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/pool"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/cooldown"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/trunk"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"
	"github.com/aws/smithy-go"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	operationCreateBranchENI   = "create_branch_eni"
	operationAnnotateBranchENI = "annotate_branch_eni"
	operationInitTrunk         = "init_trunk"
	resourceCountLabel         = "resource_count"
	operationLabel             = "branch_provider_operation"

	ReasonSecurityGroupRequested    = "SecurityGroupRequested"
	ReasonResourceAllocated         = "ResourceAllocated"
	ReasonBranchAllocationFailed    = "BranchAllocationFailed"
	ReasonBranchENIAnnotationFailed = "BranchENIAnnotationFailed"

	ReasonTrunkENICreationFailed = "TrunkENICreationFailed"

	RestoredNodeCheckGracePeriod   = 10 * time.Minute
	RestoredNodeCheckRatePerSecond = 3
	restoredNodeCheckBurst         = 1
	preparationRetryPeriod         = time.Second
	// deletedNodeHoldPeriod bounds how long DeleteNode keeps an unprepared restored trunk with queued branch ENIs,
	// so the delete-queue job can prepare and drain it once EC2 answers again.
	deletedNodeHoldPeriod      = 10 * time.Minute
	deletedNodeRetryPeriod     = 30 * time.Second
	checkpointClearRetryPeriod = 30 * time.Second
)

var (
	branchProviderOperationsErrCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "branch_provider_operations_err_count",
			Help: "The number of errors encountered for branch provider operations",
		},
		[]string{operationLabel},
	)

	branchProviderOperationLatency = prometheus.NewSummaryVec(
		prometheus.SummaryOpts{
			Name:       "branch_provider_operation_latency",
			Help:       "Branch Provider operations latency in seconds",
			Objectives: map[float64]float64{0: 0, 0.5: 0.05, 0.9: 0.01, 0.99: 0.001, 1: 0},
		},
		[]string{operationLabel, resourceCountLabel},
	)

	cniNodeCheckpointPersistErrCount = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "cninode_checkpoint_persist_error_total",
			Help: "The number of failures to write or clear the CNINode checkpoint",
		},
	)

	deleteQueueRequeueRequest = ctrl.Result{RequeueAfter: time.Second * 30, Requeue: true}

	// NodeDeleteRequeueRequestDelay represents the time after which the resources belonging to a node will be cleaned
	// up after receiving the actual node delete event.
	NodeDeleteRequeueRequestDelay = time.Minute * 1

	prometheusRegistered = false

	ErrTrunkExistInCache = fmt.Errorf("trunk eni already exist in cache")
	ErrTrunkNotInCache   = fmt.Errorf("trunk eni not present in cache")
	ErrMissingInstanceID = errors.New("instance ID is required")
)

// branchENIProvider provides branch ENI to all nodes that support Trunk network interface
type branchENIProvider struct {
	// log is the logger initialized with branch eni provider value
	log logr.Logger
	// lock to prevent concurrent writes to the trunk eni map
	lock sync.RWMutex
	// trunkENICache is the map of EC2 instance ID to the trunk ENI. A Kubernetes
	// Node name can be reused while the old instance's delayed cleanup is pending.
	trunkENICache map[string]trunk.TrunkENI
	// trunkNodeNames records the Kubernetes Node name for each cache key. It is
	// retained only to locate a trunk for a delete event that no longer has a Node.
	trunkNodeNames map[string]string
	// workerPool is the worker pool and queue for submitting async job
	workerPool worker.Worker
	// apiWrapper
	apiWrapper api.Wrapper
	conditions condition.Conditions
	ctx        context.Context
	checker    healthz.Checker
	// heldDeletes records when DeleteNode first kept each node's trunk for its pending deletions.
	heldDeletesLock sync.Mutex
	heldDeletes     map[string]time.Time
}

// NewBranchENIProvider returns the Branch ENI Provider for all nodes across the cluster
func NewBranchENIProvider(logger logr.Logger, wrapper api.Wrapper,
	worker worker.Worker, _ config.ResourceConfig, conditions condition.Conditions, ctx context.Context,
) provider.ResourceProvider {
	prometheusRegister()
	trunk.PrometheusRegister()

	provider := &branchENIProvider{
		apiWrapper:     wrapper,
		log:            logger,
		workerPool:     worker,
		trunkENICache:  make(map[string]trunk.TrunkENI),
		trunkNodeNames: make(map[string]string),
		conditions:     conditions,
		ctx:            ctx,
	}
	provider.checker = provider.check()
	return provider
}

// prometheusRegister registers prometheus metrics
func prometheusRegister() {
	if !prometheusRegistered {
		metrics.Registry.MustRegister(
			branchProviderOperationsErrCount,
			branchProviderOperationLatency,
			cniNodeCheckpointPersistErrCount)
		// Expose the series the metrics agent reads at 0, so a scraper that baselines a new family keeps the first error.
		for _, operation := range []string{"prepare_trunk_for_allocation", "drop_unprepared_trunk"} {
			branchProviderOperationsErrCount.WithLabelValues(operation)
		}

		prometheusRegistered = true
	}
}

// timeSinceSeconds returns the time elapsed in seconds from the start time
func timeSinceSeconds(start time.Time) float64 {
	return float64(time.Since(start).Seconds())
}

// InitResources initialized the resource for the given node name. The initialized trunk ENI is stored in
// cache for use in future Create/Delete Requests
func (b *branchENIProvider) InitResource(instance ec2.EC2Instance) error {
	nodeName := instance.Name()
	log := b.log.WithValues("nodeName", nodeName)
	instanceID := instance.InstanceID()
	if instanceID == "" {
		return fmt.Errorf("initializing trunk for %s: %w", nodeName, ErrMissingInstanceID)
	}
	trunkENI := trunk.NewTrunkENI(log, instance, b.apiWrapper.EC2API)

	// Initialize the Trunk ENI
	start := time.Now()

	podList, err := b.apiWrapper.PodAPI.GetRunningPodsOnNode(nodeName)
	if err != nil {
		log.Error(err, "failed to get list of pod on node")
		return err
	}

	if err := trunkENI.InitTrunk(podList); err != nil {
		// If it's an AWS Error, get the exit code without the error message to avoid
		// broadcasting multiple different messaged events

		var apiErr smithy.APIError

		if errors.As(err, &apiErr) {

			node, errGetNode := b.apiWrapper.K8sAPI.GetNode(instance.Name())
			if errGetNode != nil {
				return fmt.Errorf("failed to get node for event advertisment: %v: %v", errGetNode, err)
			}
			eventMessage := fmt.Sprintf("Failed to create trunk interface: "+
				"Error Code: %s", apiErr.ErrorCode())
			if apiErr.ErrorCode() == "UnauthorizedOperation" {
				// Append resolution to the event message for users for common error
				eventMessage = fmt.Sprintf("%s: %s", eventMessage,
					"Please verify the cluster IAM role has AmazonEKSVPCResourceController policy")
			}
			b.apiWrapper.K8sAPI.BroadcastEvent(node, ReasonTrunkENICreationFailed, eventMessage, v1.EventTypeWarning)
		}

		utils.SendNodeEventWithNodeName(b.apiWrapper.K8sAPI, nodeName, utils.NodeTrunkFailedInitializationReason, "The node failed initializing trunk interface", v1.EventTypeNormal, b.log)
		branchProviderOperationsErrCount.WithLabelValues("init").Inc()
		return fmt.Errorf("initializing trunk, %w", err)
	}
	branchProviderOperationLatency.WithLabelValues(operationInitTrunk, "1").Observe(timeSinceSeconds(start))
	// Add the Trunk ENI to cache if it does not already exist
	if err := b.addTrunkToCache(nodeName, trunkENI); err != nil {
		if err != ErrTrunkExistInCache {
			branchProviderOperationsErrCount.WithLabelValues("add_trunk_to_cache").Inc()
			return err
		}
	}
	// A failed write only disables fast restore on the next controller restart.
	b.persistCNINodeCheckpoint(nodeName, instance, trunkENI)
	b.SubmitAsyncJob(worker.NewOnDemandProcessDeleteQueueJob(nodeName, instanceID))
	b.log.Info("initialized the resource provider successfully")
	utils.SendNodeEventWithNodeName(b.apiWrapper.K8sAPI, nodeName, utils.NodeTrunkInitiatedReason, "The node has trunk interface initialized successfully", v1.EventTypeNormal, b.log)
	return nil
}

func (b *branchENIProvider) persistCNINodeCheckpoint(
	nodeName string,
	instance ec2.EC2Instance,
	trunkENI trunk.TrunkENI,
) {
	state := instance.BuildNodeNetworkState()
	if err := b.apiWrapper.K8sAPI.PatchCNINodeCheckpoint(
		nodeName,
		state,
		trunkENI.TrunkENIID(),
	); err != nil {
		cniNodeCheckpointPersistErrCount.Inc()
		b.log.Error(err, "failed to persist CNINode checkpoint", "node", nodeName)
	}
}

func (b *branchENIProvider) prepareTrunkForAllocation(
	nodeName string,
	trunkENI trunk.TrunkENI,
) error {
	instance, err := trunkENI.PrepareForAllocation(func() ([]v1.Pod, error) {
		return b.apiWrapper.PodAPI.GetRunningPodsOnNode(nodeName)
	})
	if err != nil {
		var deferred *trunk.PreparationDeferred
		if !errors.As(err, &deferred) || deferred.Err != nil {
			b.log.Error(err, "branch inventory check failed", "node", nodeName)
		}
		return err
	}
	if instance != nil {
		current, present := b.getTrunkFromCache(nodeName)
		if present && current == trunkENI {
			b.persistCNINodeCheckpoint(nodeName, instance, trunkENI)
		}
	}
	return nil
}

// DeInitResources adds a an asynchronous delete job to the worker which will execute after a certain period.
// This is done because we receive the Node Delete Event First and the Pods are evicted after the node no longer exists
// leading to all the pod events to be ignored since the node has been de initialized and hence leaking branch ENs.
func (b *branchENIProvider) DeInitResource(instance ec2.EC2Instance) error {
	nodeName := instance.Name()
	b.log.Info("will clean up resources later to allow pods to be evicted first",
		"node name", nodeName, "cleanup after", NodeDeleteRequeueRequestDelay)
	b.workerPool.SubmitJobAfter(worker.NewOnDemandDeleteNodeJob(nodeName, instance.InstanceID()), NodeDeleteRequeueRequestDelay)
	return nil
}

// SubmitAsyncJob submits the job to the k8s worker queue and returns immediately without waiting for the job to
// complete. Using the k8s worker queue features we can ensure that the same job is not submitted more than once.
func (b *branchENIProvider) SubmitAsyncJob(job interface{}) {
	b.workerPool.SubmitJob(job)
}

// ProcessAsyncJob is the job being executed in the worker pool routine. The job must be submitted using the
// SubmitAsyncJob in order to be processed asynchronously by the caller.
func (b *branchENIProvider) ProcessAsyncJob(job interface{}) (ctrl.Result, error) {
	onDemandJob, isValid := job.(worker.OnDemandJob)
	if !isValid {
		return ctrl.Result{}, fmt.Errorf("invalid job type")
	}

	switch onDemandJob.Operation {
	case worker.OperationCreate:
		return b.CreateAndAnnotateResources(onDemandJob.PodNamespace, onDemandJob.PodName, onDemandJob.RequestCount)
	case worker.OperationDeleted:
		return b.DeleteBranchUsedByPods(onDemandJob.NodeName, onDemandJob.UID)
	case worker.OperationProcessDeleteQueue:
		if onDemandJob.InstanceID == "" {
			return ctrl.Result{}, ErrMissingInstanceID
		}
		return b.ProcessDeleteQueue(onDemandJob.NodeName, onDemandJob.InstanceID)
	case worker.OperationDeleteNode:
		return b.DeleteNode(onDemandJob.NodeName, onDemandJob.InstanceID)
	case worker.OperationClearCheckpoint:
		return b.clearCheckpoint(onDemandJob.NodeName)
	}

	return ctrl.Result{}, fmt.Errorf("unsupported operation type")
}

// DeleteNode deletes all the cached branch ENIs associated with the trunk and removes the trunk from the cache. A
// non-empty instanceID is the instance the delete was scheduled for; the trunk of another instance that reused the
// node name is kept.
func (b *branchENIProvider) DeleteNode(nodeName string, instanceID string) (ctrl.Result, error) {
	trunkENI, isPresent := b.getTrunkByInstanceID(instanceID)
	if instanceID == "" {
		trunkENI, isPresent = b.getTrunkFromCache(nodeName)
	}
	if !isPresent {
		return ctrl.Result{}, fmt.Errorf("failed to find node %s", nodeName)
	}
	if instanceID != "" && trunkENI.InstanceID() != instanceID {
		b.log.Info("skipping delete of a replaced instance, its node name now belongs to a new instance",
			"node", nodeName, "replaced instance", instanceID, "instance", trunkENI.InstanceID())
		return ctrl.Result{}, nil
	}
	if b.holdForPendingDeletions(nodeName, trunkENI) {
		return ctrl.Result{RequeueAfter: deletedNodeRetryPeriod, Requeue: true}, nil
	}

	// At this point, the finalizer routine should have deleted all available branch ENIs
	// Any leaked ENIs will be deleted by the periodic cleanup routine if cluster is active
	// remove trunk from cache and de-initializer the resource provider
	b.removeTrunkFromCache(nodeName, trunkENI)
	// Preparation persists only while its trunk is cached; a re-managed node must cold-init, as no sweep covers it.
	if result, _ := b.clearCheckpoint(nodeName); result.Requeue {
		b.workerPool.SubmitJobAfter(worker.NewOnDemandClearCheckpointJob(nodeName), result.RequeueAfter)
	}

	b.log.Info("de-initialized resource provider successfully", "nodeName", nodeName)

	return ctrl.Result{}, nil
}

// holdForPendingDeletions reports whether DeleteNode should keep the trunk cached for a while. An unprepared restored
// trunk deletes nothing, so dropping it with queued branch ENIs would leave them behind; while it stays cached, the
// delete-queue job prepares it and deletes them once EC2 answers. The hold is bounded, and ends as soon as the Node
// exists again, so a node that comes back is handled as before.
func (b *branchENIProvider) holdForPendingDeletions(nodeName string, trunkENI trunk.TrunkENI) bool {
	pending := trunkENI.NeedsPreparation() && trunkENI.HasPendingDeletions()
	if pending {
		_, err := b.apiWrapper.K8sAPI.GetNode(nodeName)
		pending = err != nil
	}

	b.heldDeletesLock.Lock()
	defer b.heldDeletesLock.Unlock()
	if !pending {
		delete(b.heldDeletes, nodeName)
		return false
	}
	if b.heldDeletes == nil {
		b.heldDeletes = make(map[string]time.Time)
	}
	heldSince, held := b.heldDeletes[nodeName]
	if !held {
		b.heldDeletes[nodeName] = time.Now()
		b.log.Info("keeping the restored trunk of a removed node until its queued branch ENIs are deleted",
			"node", nodeName, "for at most", deletedNodeHoldPeriod)
		return true
	}
	if time.Since(heldSince) < deletedNodeHoldPeriod {
		return true
	}
	delete(b.heldDeletes, nodeName)
	branchProviderOperationsErrCount.WithLabelValues("drop_unprepared_trunk").Inc()
	b.log.Error(fmt.Errorf("trunk still unprepared after %v", deletedNodeHoldPeriod),
		"dropping a removed node's trunk with queued branch ENIs", "node", nodeName)
	return false
}

// clearCheckpoint drops a removed node's CNINode network state so a node managed again cold-inits, and asks to be
// retried while the clear fails. It stops once the node is managed again, as that node wrote a fresh checkpoint.
func (b *branchENIProvider) clearCheckpoint(nodeName string) (ctrl.Result, error) {
	if _, managed := b.getTrunkFromCache(nodeName); managed {
		return ctrl.Result{}, nil
	}
	if err := b.apiWrapper.K8sAPI.ClearCNINodeCheckpoint(nodeName); err != nil && !apierrors.IsNotFound(err) {
		cniNodeCheckpointPersistErrCount.Inc()
		b.log.Error(err, "failed to clear the CNINode checkpoint, will retry", "node", nodeName)
		return ctrl.Result{RequeueAfter: checkpointClearRetryPeriod, Requeue: true}, nil
	}
	return ctrl.Result{}, nil
}

// GetResourceCapacity returns the resource capacity for the given instance.
func (b *branchENIProvider) UpdateResourceCapacity(instance ec2.EC2Instance) error {
	instanceName := instance.Name()
	instanceType := instance.Type()
	capacity := vpc.Limits[instanceType].BranchInterface

	if capacity != 0 {
		err := b.apiWrapper.K8sAPI.AdvertiseCapacityIfNotSet(instanceName, config.ResourceNamePodENI, capacity)
		if err != nil {
			branchProviderOperationsErrCount.WithLabelValues("advertise_capacity").Inc()
			return err
		}
		b.log.V(1).Info("advertised capacity", "instance", instanceName,
			"instance type", instanceType, "capacity", capacity)
	}
	return nil
}

// ReconcileNode reconciles a nodes by getting the list of pods from K8s and comparing the result
// with the internal cache.
func (b *branchENIProvider) ReconcileNode(nodeName string) bool {
	trunkENI, isPresent := b.getTrunkFromCache(nodeName)
	log := b.log.WithValues("node", nodeName)
	if !isPresent {
		// return true to set the node next clean up asap since we don't know why trunk is missing
		log.V(1).Info("trunk ENI not found, requeue node", "nodeName", nodeName)
		return true
	}
	podList, err := b.apiWrapper.PodAPI.ListPods(nodeName)
	if err != nil {
		// return true to set the node next cleanup asap since the LIST call may fail for other reasons
		// we should assume that there are leaked resources need to be cleaned up
		log.Error(err, "failed to list pods, requeue node", "nodeName", nodeName)
		return true
	}
	foundLeakedENI := trunkENI.Reconcile(podList.Items)
	return foundLeakedENI
}

// ProcessDeleteQueue removes cooled down ENIs associated with a trunk for a given node instance.
func (b *branchENIProvider) ProcessDeleteQueue(nodeName, instanceID string) (ctrl.Result, error) {
	if instanceID == "" {
		return ctrl.Result{}, ErrMissingInstanceID
	}
	trunkENI, isPresent := b.getTrunkByInstanceID(instanceID)
	log := b.log.WithValues("node", nodeName)
	if !isPresent {
		log.Info("stopping the process delete queue job")
		return ctrl.Result{}, nil
	}
	// Queued ENIs of a restored trunk wait for preparation, which must happen before the node is removed.
	if trunkENI.NeedsPreparation() && trunkENI.HasPendingDeletions() {
		if err := b.prepareTrunkForAllocation(nodeName, trunkENI); err != nil {
			result, failed := preparationRetry(err)
			if failed {
				branchProviderOperationsErrCount.WithLabelValues("prepare_trunk_for_allocation").Inc()
			}
			return result, nil
		}
	}
	trunkENI.DeleteCooledDownENIs()
	return deleteQueueRequeueRequest, nil
}

// preparationRetry returns when to rerun a job that trunk preparation deferred, and whether an attempt failed.
func preparationRetry(err error) (ctrl.Result, bool) {
	var deferred *trunk.PreparationDeferred
	if !errors.As(err, &deferred) {
		return ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}, true
	}
	return ctrl.Result{RequeueAfter: deferred.After, Requeue: true}, deferred.Err != nil
}

// CreateAndAnnotateResources creates resource for the pod, the function can run concurrently for different pods without
// any locking as long as caller guarantees this function is not called concurrently for same pods.
func (b *branchENIProvider) CreateAndAnnotateResources(podNamespace string, podName string, resourceCount int) (ctrl.Result, error) {
	// Get the pod from cache
	pod, err := b.apiWrapper.PodAPI.GetPod(podNamespace, podName)
	if err != nil {
		branchProviderOperationsErrCount.WithLabelValues("create_get_pod").Inc()
		return ctrl.Result{}, err
	}

	if _, ok := pod.Annotations[config.ResourceNamePodENI]; ok {
		// Pod from cache already has annotation, skip the job
		return ctrl.Result{}, nil
	}

	// Preparation can requeue this job every second, so run it before any API server read.
	nodeName := pod.Spec.NodeName
	trunkENI, isPresent := b.getTrunkFromCache(nodeName)
	if !isPresent {
		// This should never happen
		branchProviderOperationsErrCount.WithLabelValues("get_trunk_create").Inc()
		return ctrl.Result{}, fmt.Errorf("trunk not found for node %s", nodeName)
	}

	if err := b.prepareTrunkForAllocation(nodeName, trunkENI); err != nil {
		result, failed := preparationRetry(err)
		if failed {
			branchProviderOperationsErrCount.WithLabelValues("prepare_trunk_for_allocation").Inc()
			b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonBranchAllocationFailed,
				fmt.Sprintf("failed to prepare trunk before branch ENI allocation: %v", err), v1.EventTypeWarning)
		}
		return result, nil
	}

	// Get the pod object again directly from API Server as the cache can be stale
	pod, err = b.apiWrapper.PodAPI.GetPodFromAPIServer(b.ctx, podNamespace, podName)
	if err != nil {
		branchProviderOperationsErrCount.WithLabelValues("get_pod_api_server").Inc()
		return ctrl.Result{}, err
	}

	if _, ok := pod.Annotations[config.ResourceNamePodENI]; ok {
		// Pod doesn't have an annotation yet. Create Branch ENI and annotate the pod
		b.log.Info("skipping pod event as the pod already has pod-eni allocated",
			"namespace", pod.Namespace, "name", pod.Name)
		return ctrl.Result{}, nil
	}

	if pod.Spec.NodeName != nodeName {
		// A pod with the same name was re-created on another node, so the prepared trunk is the wrong one.
		b.log.Info("requeuing allocation as the cached pod was on another node",
			"namespace", pod.Namespace, "name", pod.Name,
			"preparedNode", nodeName, "currentNode", pod.Spec.NodeName)
		return ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}, nil
	}

	securityGroups, err := b.apiWrapper.SGPAPI.GetMatchingSecurityGroupForPods(pod)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(securityGroups) == 0 {
		b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonSecurityGroupRequested,
			"Pod will get the instance security group as the pod didn't match any Security Group from "+
				"SecurityGroupPolicy", v1.EventTypeWarning)
	} else {
		b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonSecurityGroupRequested, fmt.Sprintf("Pod will get the following "+
			"Security Groups %v", securityGroups), v1.EventTypeNormal)
	}

	log := b.log.WithValues("pod namespace", pod.Namespace, "pod name", pod.Name, "nodeName", pod.Spec.NodeName)

	start := time.Now()
	// Get the list of branch ENIs that will be allocated to the pod object
	branchENIs, err := trunkENI.CreateAndAssociateBranchENIs(pod, securityGroups, resourceCount)
	if err != nil {
		if err == trunk.ErrCurrentlyAtMaxCapacity {
			return ctrl.Result{RequeueAfter: cooldown.GetCoolDown().GetCoolDownPeriod(), Requeue: true}, nil
		}
		b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonBranchAllocationFailed,
			fmt.Sprintf("failed to allocate branch ENI to pod: %v", err), v1.EventTypeWarning)
		return ctrl.Result{}, err
	}

	branchProviderOperationLatency.WithLabelValues(operationCreateBranchENI, strconv.Itoa(resourceCount)).
		Observe(timeSinceSeconds(start))

	jsonBytes, err := json.Marshal(branchENIs)
	if err != nil {
		trunkENI.PushENIsToFrontOfDeleteQueue(pod, branchENIs)
		b.log.Info("pushed the ENIs to the delete queue as failed to unmarshal ENI details", "ENI/s", branchENIs)
		branchProviderOperationsErrCount.WithLabelValues("annotate_branch_eni").Inc()
		return ctrl.Result{}, err
	}

	start = time.Now()
	// Annotate the pod with the created resources
	err = b.apiWrapper.PodAPI.AnnotatePod(pod.Namespace, pod.Name, pod.UID,
		config.ResourceNamePodENI, string(jsonBytes))
	if err != nil {
		trunkENI.PushENIsToFrontOfDeleteQueue(pod, branchENIs)
		b.log.Info("pushed the ENIs to the delete queue as failed to annotate the pod", "ENI/s", branchENIs)
		b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonBranchENIAnnotationFailed,
			fmt.Sprintf("failed to annotate pod with branch ENI details: %v", err), v1.EventTypeWarning)
		branchProviderOperationsErrCount.WithLabelValues("annotate_branch_eni").Inc()
		return ctrl.Result{}, err
	}

	// Broadcast event to indicate the resource has been successfully created and annotated to the pod object
	b.apiWrapper.K8sAPI.BroadcastEvent(pod, ReasonResourceAllocated,
		fmt.Sprintf("Allocated %s to the pod", string(jsonBytes)), v1.EventTypeNormal)

	branchProviderOperationLatency.WithLabelValues(operationAnnotateBranchENI, strconv.Itoa(resourceCount)).
		Observe(timeSinceSeconds(start))

	log.Info("created and annotated branch interface/s successfully", "branches", branchENIs)

	return ctrl.Result{}, nil
}

func (b *branchENIProvider) DeleteBranchUsedByPods(nodeName string, UID string) (ctrl.Result, error) {
	trunkENI, isPresent := b.getTrunkFromCache(nodeName)
	if !isPresent {
		// trunk cache is local map with lock. it shouldn't return not found error if trunk exists
		// if the node's trunk is not found, we shouldn't retry
		// worst case we rely on node based clean up goroutines to clean branch ENIs up
		b.log.Info("failed to find trunk ENI for the node", "nodeName", nodeName)
		return ctrl.Result{}, nil
	}

	if trunkENI.PushBranchENIsToCoolDownQueue(UID) {
		// The trunk is being prepared, so retry rather than hold one of the shared workers.
		return ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}, nil
	}

	return ctrl.Result{}, nil
}

// addTrunkToCache adds the trunk ENI to the instance-keyed cache.
func (b *branchENIProvider) addTrunkToCache(nodeName string, trunkENI trunk.TrunkENI) error {
	b.lock.Lock()
	defer b.lock.Unlock()

	log := b.log.WithValues("node", nodeName)

	instanceID := trunkENI.InstanceID()
	if _, ok := b.trunkENICache[instanceID]; ok {
		branchProviderOperationsErrCount.WithLabelValues("add_to_cache").Inc()
		log.Error(ErrTrunkExistInCache, "trunk already exist in cache")
		return ErrTrunkExistInCache
	}
	b.trunkENICache[instanceID] = trunkENI
	if b.trunkNodeNames == nil {
		b.trunkNodeNames = make(map[string]string)
	}
	b.trunkNodeNames[instanceID] = nodeName
	log.Info("trunk added to cache successfully")
	return nil
}

// removeTrunkFromCache removes the given trunk eni from cache for the given node name. A different trunk cached for the
// name is kept, as it belongs to a new instance that reused the node name.
func (b *branchENIProvider) removeTrunkFromCache(nodeName string, trunkENI trunk.TrunkENI) {
	b.lock.Lock()
	defer b.lock.Unlock()

	log := b.log.WithValues("node", nodeName)
	if trunkENI == nil {
		return
	}

	// Kept for direct callers while upgrading: production entries are keyed by
	// instance ID, but a legacy node-name entry can be retired safely only when
	// it is the exact trunk being deleted.
	if cached, ok := b.trunkENICache[nodeName]; ok {
		if cached == trunkENI {
			delete(b.trunkENICache, nodeName)
			log.Info("trunk removed from cache successfully")
			return
		}
		log.Info("keeping the trunk of a new instance that reused the node name")
		return
	}

	instanceID := trunkENI.InstanceID()
	cached, ok := b.trunkENICache[instanceID]
	if !ok {
		branchProviderOperationsErrCount.WithLabelValues("remove_from_cache").Inc()
		// No need to propagate the error
		log.Error(ErrTrunkNotInCache, "trunk doesn't exist in cache")
		return
	}
	if cached != trunkENI {
		log.Info("keeping the trunk of a new instance that reused the node name")
		return
	}

	delete(b.trunkENICache, instanceID)
	delete(b.trunkNodeNames, instanceID)
	log.Info("trunk removed from cache successfully")
}

func (b *branchENIProvider) getTrunkByInstanceID(instanceID string) (trunkENI trunk.TrunkENI, present bool) {
	b.lock.RLock()
	defer b.lock.RUnlock()

	trunkENI, present = b.trunkENICache[instanceID]
	return
}

// getTrunkFromCache returns the trunk ENI for the current Node instance. If the
// Node is already gone, it returns its only remaining cached instance so pod
// deletion and delayed cleanup can still drain its branch ENIs.
func (b *branchENIProvider) getTrunkFromCache(nodeName string) (trunkENI trunk.TrunkENI, present bool) {
	b.lock.RLock()
	legacyTrunk, legacyPresent := b.trunkENICache[nodeName]
	hasTrackedTrunks := len(b.trunkNodeNames) != 0
	b.lock.RUnlock()

	if hasTrackedTrunks && b.apiWrapper.K8sAPI != nil {
		currentNode, err := b.apiWrapper.K8sAPI.GetNode(nodeName)
		if err == nil {
			return b.getTrunkByInstanceID(utils.GetNodeInstanceID(currentNode))
		}
		if !apierrors.IsNotFound(err) {
			return nil, false
		}
	}
	if legacyPresent {
		return legacyTrunk, true
	}

	b.lock.RLock()
	var matches []trunk.TrunkENI
	for instanceID, cached := range b.trunkENICache {
		if b.trunkNodeNames[instanceID] == nodeName {
			matches = append(matches, cached)
		}
	}
	b.lock.RUnlock()

	if len(matches) == 1 {
		return matches[0], true
	}
	return nil, false
}

// GetPool is not supported for Branch ENI
func (b *branchENIProvider) GetPool(_ string) (pool.Pool, bool) {
	return nil, false
}

// IsInstanceSupported returns true for linux node as pod eni is only supported for linux worker node
func (b *branchENIProvider) IsInstanceSupported(instance ec2.EC2Instance) bool {
	if instance.Os() != config.OSLinux {
		return false
	}

	limits, found := vpc.Limits[instance.Type()]
	supported := found && limits.IsTrunkingCompatible

	if !supported {
		// Send a node event for users' visibility
		msg := fmt.Sprintf("The instance type %s is not supported for trunk interface (Security Group for Pods)", instance.Type())
		utils.SendNodeEventWithNodeName(b.apiWrapper.K8sAPI, instance.Name(), utils.UnsupportedInstanceTypeReason, msg, v1.EventTypeWarning, b.log)
	}

	return supported
}

func (b *branchENIProvider) Introspect() interface{} {
	b.lock.RLock()
	defer b.lock.RUnlock()

	allResponse := make(map[string]trunk.IntrospectResponse)
	responseKeys := make(map[string]struct{})

	for instanceID, trunkENI := range b.trunkENICache {
		response := trunkENI.Introspect()
		nodeName := b.trunkNodeNames[instanceID]
		if nodeName == "" {
			nodeName = instanceID
		}
		allResponse[introspectionKey(nodeName, instanceID, responseKeys)] = response
	}
	return allResponse
}

func (b *branchENIProvider) IntrospectSummary() interface{} {
	b.lock.RLock()
	defer b.lock.RUnlock()

	allResponse := make(map[string]trunk.IntrospectSummaryResponse)
	responseKeys := make(map[string]struct{})

	for instanceID, trunkENI := range b.trunkENICache {
		response := trunkENI.Introspect()
		nodeName := b.trunkNodeNames[instanceID]
		if nodeName == "" {
			nodeName = instanceID
		}
		allResponse[introspectionKey(nodeName, instanceID, responseKeys)] = changeToIntrospectSummary(response)
	}
	return allResponse
}

func introspectionKey(nodeName, instanceID string, responseKeys map[string]struct{}) string {
	key := nodeName
	if _, exists := responseKeys[key]; exists {
		key = fmt.Sprintf("%s/%s", nodeName, instanceID)
	}
	responseKeys[key] = struct{}{}
	return key
}

func changeToIntrospectSummary(details trunk.IntrospectResponse) trunk.IntrospectSummaryResponse {
	return trunk.IntrospectSummaryResponse{
		TrunkENIID:     details.TrunkENIID,
		InstanceID:     details.InstanceID,
		BranchENICount: len(details.PodToBranchENI),
		DeleteQueueLen: len(details.DeleteQueue),
	}
}

func (b *branchENIProvider) IntrospectNode(nodeName string) interface{} {
	trunkENI, found := b.getTrunkFromCache(nodeName)
	if !found {
		return struct{}{}
	}
	return trunkENI.Introspect()
}

func (b *branchENIProvider) check() healthz.Checker {
	b.log.Info("Branch provider's healthz subpath was added")
	return func(req *http.Request) error {
		err := rcHealthz.PingWithTimeout(func(c chan<- error) {
			var ping interface{}
			// check on job queue
			b.SubmitAsyncJob(ping)
			// check on trunk cache map
			testNodeName := "test-node" + uuid.New().String()
			trunk, found := b.getTrunkFromCache(testNodeName)
			b.log.V(1).Info("healthz check vulnerable site on locks around trunk map", "TestTrunk", trunk, "FoundInCache", found)
			b.log.V(1).Info("***** health check on branch ENI provider tested SubmitAsyncJob *****")
			c <- nil
		}, b.log)

		return err
	}
}

func (b *branchENIProvider) GetHealthChecker() healthz.Checker {
	return b.checker
}
