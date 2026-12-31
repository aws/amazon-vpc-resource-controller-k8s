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
	"slices"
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
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s/pod"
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
	checkpointClearRetryPeriod     = 30 * time.Second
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

	// Visibility, not an error: it also fires when a controller restart overlaps node scale-in, and the dropped
	// trunk's queued branch ENIs are still cleaned, by the cluster ENI cleaner on its 30-minute schedule.
	unpreparedTrunkDroppedCount = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "unprepared_trunk_dropped_total",
			Help: "Unprepared restored trunks dropped at node deletion with branch ENIs still queued; " +
				"the cluster ENI cleaner deletes those ENIs",
		},
	)

	deleteQueueRequeueRequest = ctrl.Result{RequeueAfter: time.Second * 30, Requeue: true}

	// NodeDeleteRequeueRequestDelay represents the time after which the resources belonging to a node will be cleaned
	// up after receiving the actual node delete event.
	NodeDeleteRequeueRequestDelay = time.Minute * 1

	prometheusRegistered = false

	ErrMissingInstanceID = errors.New("instance ID is required")
)

type trunkRegistration struct {
	nodeName string
	// instance identifies the node registration that initialized the trunk; the same EC2 instance can register again
	instance ec2.EC2Instance
	trunk    trunk.TrunkENI
}

// branchENIProvider provides branch ENI to all nodes that support Trunk network interface
type branchENIProvider struct {
	// log is the logger initialized with branch eni provider value
	log logr.Logger
	// lock to prevent concurrent writes to the trunk eni map
	lock             sync.RWMutex
	trunksByInstance map[string]trunkRegistration
	trunksByNode     map[string][]trunk.TrunkENI
	// podWrites counts, per node name, the create jobs between their last trunk check and the end of their pod write
	podWrites map[string]int
	// workerPool is the worker pool and queue for submitting async job
	workerPool worker.Worker
	// apiWrapper
	apiWrapper api.Wrapper
	conditions condition.Conditions
	ctx        context.Context
	checker    healthz.Checker
}

// NewBranchENIProvider returns the Branch ENI Provider for all nodes across the cluster
func NewBranchENIProvider(logger logr.Logger, wrapper api.Wrapper,
	worker worker.Worker, _ config.ResourceConfig, conditions condition.Conditions, ctx context.Context,
) provider.ResourceProvider {
	prometheusRegister()
	trunk.PrometheusRegister()

	provider := &branchENIProvider{
		apiWrapper:       wrapper,
		log:              logger,
		workerPool:       worker,
		trunksByInstance: make(map[string]trunkRegistration),
		trunksByNode:     make(map[string][]trunk.TrunkENI),
		podWrites:        make(map[string]int),
		conditions:       conditions,
		ctx:              ctx,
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
			cniNodeCheckpointPersistErrCount,
			unpreparedTrunkDroppedCount)
		// Expose the series the metrics agent reads at 0, so a scraper that baselines a new family keeps the first error.
		for _, operation := range []string{"prepare_trunk_for_allocation"} {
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
	// An attached trunk keeps its object when the instance registers again, because create jobs can still use it.
	b.lock.RLock()
	earlier, registered := b.trunksByInstance[instanceID]
	b.lock.RUnlock()
	if registered {
		reassigned, err := earlier.trunk.Reassign(instance)
		if err != nil {
			return fmt.Errorf("continuing the trunk of %s: %w", nodeName, err)
		}
		if reassigned {
			b.publishTrunk(nodeName, instance, earlier.trunk)
			return nil
		}
	}
	// A create job of an earlier instance can be past its last trunk check and still write its branch ENI to a pod. One
	// that checks later fails, because the Node names this instance.
	b.lock.RLock()
	writing := b.podWrites[nodeName] > 0
	b.lock.RUnlock()
	if writing {
		return fmt.Errorf("a branch ENI of an earlier instance is being written to a pod: %w", provider.ErrInitLater)
	}
	trunkENI := trunk.NewTrunkENI(log, instance, b.apiWrapper.EC2API)

	// Initialize the Trunk ENI
	start := time.Now()

	podList, err := b.apiWrapper.PodAPI.GetRunningPodsOnNode(nodeName)
	if err != nil {
		log.Error(err, "failed to get list of pod on node")
		return err
	}

	// A branch ENI belongs to an instance with a trunk, so without one the annotations name branch ENIs of an earlier
	// instance. Remove them before the trunk exists, because the agent waits for it before it starts such a pod.
	if err := trunkENI.InitTrunk(podList, b.removeBranchENIAnnotations); err != nil {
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
	b.publishTrunk(nodeName, instance, trunkENI)
	return nil
}

func (b *branchENIProvider) publishTrunk(nodeName string, instance ec2.EC2Instance, trunkENI trunk.TrunkENI) {
	b.addTrunkToCache(nodeName, instance, trunkENI)
	// A failed write only disables fast restore on the next controller restart.
	b.persistCNINodeCheckpoint(nodeName, instance, trunkENI)
	b.SubmitAsyncJob(worker.NewOnDemandProcessDeleteQueueJob(nodeName, instance.InstanceID()))
	b.log.Info("initialized the resource provider successfully")
	utils.SendNodeEventWithNodeName(b.apiWrapper.K8sAPI, nodeName, utils.NodeTrunkInitiatedReason, "The node has trunk interface initialized successfully", v1.EventTypeNormal, b.log)
}

// removeBranchENIAnnotations makes the pods get a new branch ENI with their next pod event
func (b *branchENIProvider) removeBranchENIAnnotations(pods []v1.Pod) error {
	for _, pod := range pods {
		// The informer can lag, so a pod that requests a branch ENI is checked even if it shows no annotation.
		if !utils.PodHasENIRequest(&pod) {
			continue
		}
		b.log.Info("removing any branch ENI of an earlier instance from the pod", "namespace", pod.Namespace, "name", pod.Name)
		if err := b.apiWrapper.PodAPI.RemoveAnnotation(pod.Namespace, pod.Name, pod.UID, config.ResourceNamePodENI); err != nil {
			return fmt.Errorf("removing the branch ENI of an earlier instance from pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	}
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
		// A terminated instance is the node's death, not an inventory failure: the trunk already logged it
		// once, and this line feeds the prepare-trunk error log metrics.
		if (!errors.As(err, &deferred) || deferred.Err != nil) && !errors.Is(err, ec2.ErrInstanceTerminated) {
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
	b.lock.RLock()
	entry, registered := b.trunksByInstance[instance.InstanceID()]
	b.lock.RUnlock()
	if !registered || entry.instance != instance {
		// Nothing is cached for this registration, so the delayed delete would have nothing to do.
		return nil
	}
	b.log.Info("will clean up resources later to allow pods to be evicted first",
		"node name", nodeName, "cleanup after", NodeDeleteRequeueRequestDelay)
	b.workerPool.SubmitJobAfter(worker.NewOnDemandDeleteNodeJob(nodeName, instance.InstanceID(), instance),
		NodeDeleteRequeueRequestDelay)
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
		expected, _ := onDemandJob.Registration.(ec2.EC2Instance)
		return b.DeleteNode(onDemandJob.NodeName, onDemandJob.InstanceID, expected)
	case worker.OperationClearCheckpoint:
		return b.clearCheckpoint(onDemandJob.NodeName, onDemandJob.InstanceID)
	}

	return ctrl.Result{}, fmt.Errorf("unsupported operation type")
}

func (b *branchENIProvider) DeleteNode(nodeName string, instanceID string, expected ec2.EC2Instance) (ctrl.Result, error) {
	if instanceID == "" {
		return ctrl.Result{}, ErrMissingInstanceID
	}
	trunkENI := b.removeTrunkIfCurrent(nodeName, instanceID, expected)
	if trunkENI == nil {
		return ctrl.Result{}, nil
	}

	if trunkENI.NeedsPreparation() && trunkENI.HasPendingDeletions() {
		// The queued ENIs are cleaned, only on the cluster ENI cleaner's hour-scale schedule instead of by this
		// controller.
		unpreparedTrunkDroppedCount.Inc()
		b.log.Info("dropping an unprepared trunk with queued branch ENIs, the cluster ENI cleaner will delete them",
			"node", nodeName, "instance", instanceID)
	}
	// Preparation persists only while its trunk is cached; a re-managed node must cold-init, as no sweep covers it.
	if result, _ := b.clearCheckpoint(nodeName, instanceID); result.Requeue {
		b.workerPool.SubmitJobAfter(worker.NewOnDemandClearCheckpointJob(nodeName, instanceID), result.RequeueAfter)
	}

	b.log.Info("de-initialized resource provider successfully", "nodeName", nodeName)

	return ctrl.Result{}, nil
}

// clearCheckpoint drops a removed node's CNINode network state so a node managed again cold-inits, and asks to be
// retried while the clear fails. It stops once the node is managed again, as that node wrote a fresh checkpoint.
func (b *branchENIProvider) clearCheckpoint(nodeName, instanceID string) (ctrl.Result, error) {
	if instanceID == "" {
		return ctrl.Result{}, ErrMissingInstanceID
	}
	if _, managed := b.getRegisteredTrunk(nodeName, instanceID); managed {
		return ctrl.Result{}, nil
	}
	if err := b.apiWrapper.K8sAPI.ClearCNINodeCheckpoint(nodeName, instanceID); err != nil && !apierrors.IsNotFound(err) {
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
		err := b.apiWrapper.K8sAPI.AdvertiseCapacityIfNotSet(instanceName, instance.InstanceID(), config.ResourceNamePodENI, capacity)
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
	trunkENI, isPresent := b.getRegisteredTrunk(nodeName, instanceID)
	log := b.log.WithValues("node", nodeName)
	if !isPresent {
		log.Info("stopping the process delete queue job")
		return ctrl.Result{}, nil
	}
	// Queued ENIs of a restored trunk wait for preparation, which must happen before the node is removed.
	var err error
	if trunkENI.NeedsPreparation() && trunkENI.HasPendingDeletions() {
		err = b.prepareTrunkForAllocation(nodeName, trunkENI)
	}
	if current, _ := b.getRegisteredTrunk(nodeName, instanceID); current != trunkENI {
		return ctrl.Result{}, nil
	}
	if err != nil {
		result, failed := preparationRetry(err)
		if failed {
			branchProviderOperationsErrCount.WithLabelValues("prepare_trunk_for_allocation").Inc()
		}
		return result, nil
	}
	// Entries queued later are not part of this sweep, because the pods read below do not cover them.
	cutoff := time.Now().Add(-cooldown.GetCoolDown().GetCoolDownPeriod())
	if trunkENI.HasCooledDownENIs(cutoff) {
		// The queue can name the ENI of a running pod: a pod event while the Node is absent counts as a deletion, and an
		// annotation can be written although the controller got an error.
		pods, err := pod.RunningPodsOnNode(b.apiWrapper.PodAPI, nodeName, config.ResourceNamePodENI)
		if err != nil {
			log.Error(err, "failed to read the pods, not deleting any branch ENI")
			return deleteQueueRequeueRequest, nil
		}
		trunkENI.KeepBranchENIsOf(pods, cutoff)
		trunkENI.DeleteCooledDownENIs(cutoff)
	}
	return deleteQueueRequeueRequest, nil
}

// preparationRetry returns when to rerun a job that trunk preparation deferred, and whether an attempt failed.
// A terminated instance is not a failure: preparation can never succeed, and the retries until the node
// deletion drops the trunk would inflate the error count without any pod waiting on them.
func preparationRetry(err error) (ctrl.Result, bool) {
	var deferred *trunk.PreparationDeferred
	if !errors.As(err, &deferred) {
		return ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}, true
	}
	failed := deferred.Err != nil && !errors.Is(deferred.Err, ec2.ErrInstanceTerminated)
	return ctrl.Result{RequeueAfter: deferred.After, Requeue: true}, failed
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
	nodeName, podUID := pod.Spec.NodeName, pod.UID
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

	// Both the pod and the node can be replaced under the same names during preparation.
	current, _ := b.getTrunkFromCache(nodeName)
	if pod.UID != podUID || pod.Spec.NodeName != nodeName || current != trunkENI {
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
	// The node can be replaced under the same name during the EC2 calls above; annotating the pod with
	// branch ENIs on the replaced instance's trunk would blackhole its networking.
	stillCurrent, err := b.annotateIfCurrent(pod, trunkENI, string(jsonBytes))
	if !stillCurrent {
		trunkENI.PushENIsToFrontOfDeleteQueue(pod, branchENIs)
		b.log.Info("pushed the ENIs to the delete queue as the node was replaced during branch ENI creation",
			"ENI/s", branchENIs)
		// The periodic sweep only reaches registered trunks. Without a cutoff only ENIs of failed creates are deleted,
		// because a running pod can still use the others.
		trunkENI.DeleteCooledDownENIs(time.Time{})
		return ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}, nil
	}
	if err != nil {
		// The annotation can have been written nevertheless, so the ENIs are not deleted before their cooldown.
		trunkENI.PushBranchENIsToCoolDownQueue(string(pod.UID))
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

// annotateIfCurrent annotates the pod with the branch ENIs unless its node has another trunk now. Another instance is not
// initialized between the check and the end of the write.
func (b *branchENIProvider) annotateIfCurrent(pod *v1.Pod, trunkENI trunk.TrunkENI, branchENIs string) (bool, error) {
	b.countPodWrite(pod.Spec.NodeName, 1)
	defer b.countPodWrite(pod.Spec.NodeName, -1)
	if current, _ := b.getTrunkFromCache(pod.Spec.NodeName); current != trunkENI {
		return false, nil
	}
	return true, b.apiWrapper.PodAPI.AnnotatePod(pod.Namespace, pod.Name, pod.UID, config.ResourceNamePodENI, branchENIs)
}

func (b *branchENIProvider) countPodWrite(nodeName string, change int) {
	b.lock.Lock()
	defer b.lock.Unlock()
	b.podWrites[nodeName] += change
	if b.podWrites[nodeName] == 0 {
		delete(b.podWrites, nodeName)
	}
}

func (b *branchENIProvider) DeleteBranchUsedByPods(nodeName string, UID string) (ctrl.Result, error) {
	// The Node informer may already point at a replacement or have no Node at all.
	b.lock.RLock()
	trunks := slices.Clone(b.trunksByNode[nodeName])
	b.lock.RUnlock()

	var retry ctrl.Result
	for _, candidate := range trunks {
		if candidate.PushBranchENIsToCoolDownQueue(UID) {
			retry = ctrl.Result{RequeueAfter: preparationRetryPeriod, Requeue: true}
		}
	}
	return retry, nil
}

func (b *branchENIProvider) addTrunkToCache(nodeName string, instance ec2.EC2Instance, trunkENI trunk.TrunkENI) {
	instanceID := trunkENI.InstanceID()
	b.lock.Lock()
	defer b.lock.Unlock()

	// Replace any previous registration for this instance: a node re-initialized inside the delete window must
	// supersede it, so the delayed delete, keyed to that registration, no-ops.
	if previous, ok := b.trunksByInstance[instanceID]; ok {
		b.unindexTrunkLocked(previous)
	}
	b.trunksByInstance[instanceID] = trunkRegistration{nodeName, instance, trunkENI}
	b.trunksByNode[nodeName] = append(b.trunksByNode[nodeName], trunkENI)
}

func (b *branchENIProvider) unindexTrunkLocked(old trunkRegistration) {
	nodeName := old.nodeName
	trunks := slices.DeleteFunc(b.trunksByNode[nodeName], func(t trunk.TrunkENI) bool { return t == old.trunk })
	if len(trunks) == 0 {
		delete(b.trunksByNode, nodeName)
	} else {
		b.trunksByNode[nodeName] = trunks
	}
}

// removeTrunkIfCurrent removes the trunk only while it still belongs to the registration the delete was scheduled for; a
// node re-initialized inside the delete window keeps it.
func (b *branchENIProvider) removeTrunkIfCurrent(nodeName, instanceID string, expected ec2.EC2Instance) trunk.TrunkENI {
	if expected == nil {
		return nil
	}
	b.lock.Lock()
	defer b.lock.Unlock()

	entry, ok := b.trunksByInstance[instanceID]
	if !ok || entry.nodeName != nodeName || entry.instance != expected {
		return nil
	}
	b.unindexTrunkLocked(entry)
	delete(b.trunksByInstance, instanceID)
	return entry.trunk
}

func (b *branchENIProvider) getRegisteredTrunk(nodeName, instanceID string) (trunk.TrunkENI, bool) {
	b.lock.RLock()
	defer b.lock.RUnlock()

	entry, ok := b.trunksByInstance[instanceID]
	if !ok || entry.nodeName != nodeName {
		return nil, false
	}
	return entry.trunk, true
}

// getTrunkFromCache returns the trunk of the instance that has the node name. While the Node is absent, for example because
// it registers again, that is the last instance registered.
func (b *branchENIProvider) getTrunkFromCache(nodeName string) (trunk.TrunkENI, bool) {
	current, err := b.apiWrapper.K8sAPI.GetNode(nodeName)
	if err == nil {
		return b.getRegisteredTrunk(nodeName, utils.GetNodeInstanceID(current))
	}
	b.lock.RLock()
	defer b.lock.RUnlock()

	trunks := b.trunksByNode[nodeName]
	if len(trunks) == 0 {
		return nil, false
	}
	return trunks[len(trunks)-1], true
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

	for instanceID, entry := range b.trunksByInstance {
		response := entry.trunk.Introspect()
		allResponse[introspectionKey(entry.nodeName, instanceID, responseKeys)] = response
	}
	return allResponse
}

func (b *branchENIProvider) IntrospectSummary() interface{} {
	b.lock.RLock()
	defer b.lock.RUnlock()

	allResponse := make(map[string]trunk.IntrospectSummaryResponse)
	responseKeys := make(map[string]struct{})

	for instanceID, entry := range b.trunksByInstance {
		response := entry.trunk.Introspect()
		allResponse[introspectionKey(entry.nodeName, instanceID, responseKeys)] = changeToIntrospectSummary(response)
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
