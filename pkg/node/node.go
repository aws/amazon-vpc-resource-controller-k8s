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

package node

import (
	"errors"
	"fmt"
	"sync"
	"time"

	rcv1alpha1 "github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/resource"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	v1 "k8s.io/api/core/v1"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

type node struct {
	// lock to perform serial operations on a node
	lock sync.RWMutex
	// log is the logger setup with the key value pair set to node's name
	log logr.Logger
	// ready status indicates if the node is ready to process request or not
	ready bool
	// managed status indicates if the node is managed by the controller or not
	// This field should stay immutable in the lifecycle of node object
	managed bool
	// instance stores the ec2 instance details that is shared by all the providers
	instance ec2.EC2Instance
	// node has reference to k8s APIs
	k8sAPI k8s.K8sWrapper
	// node has reference to EC2 APIs
	ec2API api.EC2APIHelper
	// lastReconciledTime time.Time
	nextReconciliationTime time.Time
	// reconciliation interval between cleanups
	reconciliationInterval time.Duration
}

const (
	MaxNodeReconciliationInterval = 15 * time.Minute
	NodeInitialCleanupInterval    = 1 * time.Minute
)

const (
	checkpointRestoreResultHit                = "hit"
	checkpointRestoreResultFallback           = "fallback"
	checkpointRestoreResultError              = "error"
	checkpointRestoreReasonNone               = "none"
	checkpointRestoreReasonReadError          = "read_error"
	checkpointRestoreReasonForeignManager     = "foreign_manager"
	checkpointRestoreReasonMissingState       = "missing_state"
	checkpointRestoreReasonMissingField       = "missing_field"
	checkpointRestoreReasonInstanceIDMismatch = "instance_id_mismatch"
	checkpointRestoreReasonInvalidState       = "invalid_state"
	checkpointRestoreReasonNetworkUpdate      = "network_update_failed"
)

var (
	cniNodeCheckpointRestoreCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "cninode_checkpoint_restore_total",
			Help: "Number of CNINode checkpoint restore attempts by result and reason",
		},
		[]string{"result", "reason"},
	)
	nodeInitDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "node_init_duration_seconds",
			Help: "Duration of node resource initialization by result",
		},
		[]string{"result"},
	)
	registerMetricsOnce sync.Once
)

// RegisterMetrics registers the node metrics and exposes every restore series at 0. NewNodeManager calls it at
// startup on every replica, before leader election. A restart restores every node within one scrape, so a
// delta-based scraper counts the restores only if it read this process at 0 first, as it does for a standby that
// takes over. If the process restores before its first scrape, the restores are lost: a scraper with no baseline
// takes the burst as its baseline, and one that kept the previous process's value N publishes the burst minus N, or
// nothing if the burst is below N (read as a reset).
func RegisterMetrics() {
	registerMetricsOnce.Do(func() {
		metrics.Registry.MustRegister(cniNodeCheckpointRestoreCount, nodeInitDuration)
		// Every result and reason pair that tryRestoreFromNodeNetworkState counts.
		for _, series := range [][2]string{
			{checkpointRestoreResultHit, checkpointRestoreReasonNone},
			{checkpointRestoreResultError, checkpointRestoreReasonNetworkUpdate},
			{checkpointRestoreResultFallback, checkpointRestoreReasonReadError},
			{checkpointRestoreResultFallback, checkpointRestoreReasonForeignManager},
			{checkpointRestoreResultFallback, checkpointRestoreReasonMissingState},
			{checkpointRestoreResultFallback, checkpointRestoreReasonMissingField},
			{checkpointRestoreResultFallback, checkpointRestoreReasonInstanceIDMismatch},
			{checkpointRestoreResultFallback, checkpointRestoreReasonInvalidState},
		} {
			cniNodeCheckpointRestoreCount.WithLabelValues(series[0], series[1])
		}
	})
}

// ErrInitResources to wrap error messages for all errors encountered
// during node initialization so the node can be de-registered on failure
type ErrInitResources struct {
	Message string
	Err     error
}

func (e *ErrInitResources) Error() string {
	return fmt.Sprintf("%s: %v", e.Message, e.Err)
}

func (e *ErrInitResources) Unwrap() error {
	return e.Err
}

type Node interface {
	InitResources(resourceManager resource.ResourceManager) error
	DeleteResources(resourceManager resource.ResourceManager) error
	UpdateResources(resourceManager resource.ResourceManager) error

	UpdateCustomNetworkingSpecs(subnetID string, securityGroup []string)
	IsReady() bool
	IsManaged() bool
	IsNitroInstance() bool

	GetNodeInstanceID() string
	HasInstance() bool

	GetNextReconciliationTime() time.Time
	SetNextReconciliationTime(time time.Time)
	GetReconciliationInterval() time.Duration
	SetReconciliationInterval(time time.Duration)
}

// NewManagedNode returns node managed by the controller
func NewManagedNode(log logr.Logger, nodeName string, instanceID string, os string, k8sAPI k8s.K8sWrapper, ec2API api.EC2APIHelper) Node {
	return &node{
		managed: true,
		log: log.WithName("node resource handler").
			WithValues("node name", nodeName),
		instance:               ec2.NewEC2Instance(nodeName, instanceID, os, log.WithName("ec2instance")),
		k8sAPI:                 k8sAPI,
		ec2API:                 ec2API,
		reconciliationInterval: NodeInitialCleanupInterval,
	}
}

// NewUnManagedNode returns a node that's not managed by the controller
func NewUnManagedNode(log logr.Logger, nodeName, instanceID, os string) Node {
	// We should initialize instance for unmanaged node as well
	// only operate on managed node because unmanaged node has no instance initialized
	// operating on them could lead to nil pointer dereference
	return &node{
		managed: false,
		log: log.WithName("node resource handler").
			WithValues("node name", nodeName),
		instance: ec2.NewEC2Instance(nodeName, instanceID, os, log.WithName("ec2instance")),
	}
}

// UpdateNode refreshes the capacity if it's reset to 0
func (n *node) UpdateResources(resourceManager resource.ResourceManager) error {
	n.lock.Lock()
	defer n.lock.Unlock()

	// It's possible to receive an update event on the node when the resource is still being
	// initialized, in that scenario we should not advertise the capacity. Capacity should only
	// be advertised when all the resources are initialized
	if !n.ready {
		n.log.Info("node is not initialized yet, will not advertise the capacity")
		return nil
	}

	var errUpdates []error
	for _, resourceProvider := range resourceManager.GetResourceProviders() {
		if resourceProvider.IsInstanceSupported(n.instance) {
			err := resourceProvider.UpdateResourceCapacity(n.instance)
			if err != nil {
				n.log.Error(err, "failed to initialize resource capacity")
				errUpdates = append(errUpdates, err)
			}
		}
	}
	if len(errUpdates) > 0 {
		return fmt.Errorf("failed to update one or more resources %v", errUpdates)
	}

	err := n.instance.UpdateCurrentSubnetAndCidrBlock(n.ec2API)
	if err != nil {
		n.log.Error(err, "failed to update cidr block", "instance", n.instance.Name())
	}

	return nil
}

// InitResources initializes the resource pool and provider of all supported resources
func (n *node) InitResources(resourceManager resource.ResourceManager) error {
	n.lock.Lock()
	defer n.lock.Unlock()

	start := time.Now()
	initResult := "error"
	defer func() {
		nodeInitDuration.WithLabelValues(initResult).Observe(time.Since(start).Seconds())
	}()

	restored := false
	var err error
	if n.instance.Os() == config.OSLinux {
		restored, err = n.tryRestoreFromNodeNetworkState()
		if err != nil {
			return &ErrInitResources{
				Message: "failed to apply restored instance details",
				Err:     err,
			}
		}
	}
	if !restored {
		err = n.instance.LoadDetails(n.ec2API)
		if err != nil {
			if errors.Is(err, utils.ErrNotFound) {
				// Send a node event for users' visibility
				msg := fmt.Sprintf("The instance type %s is not supported yet by the vpc resource controller", n.instance.Type())
				utils.SendNodeEventWithNodeName(n.k8sAPI, n.instance.Name(), utils.UnsupportedInstanceTypeReason, msg, v1.EventTypeWarning, n.log)
			}
			return &ErrInitResources{
				Message: "failed to load instance details",
				Err:     err,
			}
		}
		// The trunk cold init takes the loaded interfaces; drop them when no provider did, e.g. on Windows nodes.
		defer n.instance.TakeNetworkInterfaces()
	}

	var initializedProviders []provider.ResourceProvider
	var errInit error
	for _, resourceProvider := range resourceManager.GetResourceProviders() {
		// Check if the instance is supported and then initialize the provider
		if resourceProvider.IsInstanceSupported(n.instance) {
			errInit = resourceProvider.InitResource(n.instance)
			if errInit != nil {
				break
			}
			initializedProviders = append(initializedProviders, resourceProvider)
		}
	}

	if errInit != nil {
		// de-init all the providers that were already initialized, we will retry initialization
		// in next resync period
		for _, resourceProvider := range initializedProviders {
			errDeInit := resourceProvider.DeInitResource(n.instance)
			n.log.Error(errDeInit, "failed to de initialize resource")
		}
		// Return ErrInitResources so that the manager removes the node from the
		// cache allowing it to be retried in next sync period.
		return &ErrInitResources{
			Message: "failed to init resources",
			Err:     errInit,
		}
	}

	n.ready = true
	initResult = "success"
	return errInit
}

func (n *node) tryRestoreFromNodeNetworkState() (bool, error) {
	nodeName := n.instance.Name()
	cniNode, err := n.k8sAPI.GetCNINode(types.NamespacedName{Name: nodeName})
	if err != nil {
		reason := checkpointRestoreReasonReadError
		if apierrors.IsNotFound(err) {
			// The node has no CNINode yet, so there is no checkpoint to restore from.
			reason = checkpointRestoreReasonMissingState
		} else {
			n.log.Error(err, "failed to read the CNINode checkpoint, falling back to EC2")
		}
		cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultFallback, reason).Inc()
		return false, nil
	}
	if cniNode.Spec.ManagedBy != "" &&
		cniNode.Spec.ManagedBy != rcv1alpha1.ManagedByVPCResourceController {
		cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultFallback, checkpointRestoreReasonForeignManager).Inc()
		return false, nil
	}
	instanceID := n.instance.InstanceID()
	state := cniNode.Status.NodeNetworkState
	reason := checkpointRestoreReasonNone
	switch {
	case state == nil:
		reason = checkpointRestoreReasonMissingState
	case state.InstanceID != "" && state.InstanceID != instanceID:
		reason = checkpointRestoreReasonInstanceIDMismatch
	case cniNode.Status.TrunkInterface == nil || cniNode.Status.TrunkInterface.ID == "" ||
		state.InstanceID == "" || state.InstanceType == "" || state.SubnetID == "" ||
		state.SubnetCIDRBlock == "" || state.PrimaryNetworkInterfaceID == "":
		reason = checkpointRestoreReasonMissingField
	}
	if reason != checkpointRestoreReasonNone {
		cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultFallback, reason).Inc()
		checkpointInstanceID := ""
		if state != nil {
			checkpointInstanceID = state.InstanceID
		}
		n.log.Info("CNINode checkpoint is unusable, falling back to EC2",
			"reason", reason,
			"checkpointInstanceID", checkpointInstanceID,
			"nodeInstanceID", instanceID)
		return false, nil
	}
	trunkENIID := cniNode.Status.TrunkInterface.ID
	if err := n.instance.LoadFromNodeNetworkState(*state, trunkENIID); err != nil {
		cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultFallback, checkpointRestoreReasonInvalidState).Inc()
		n.log.Error(err, "CNINode checkpoint restore failed, falling back to EC2")
		return false, nil
	}
	if err := n.instance.UpdateCurrentSubnetAndCidrBlock(n.ec2API); err != nil {
		cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultError, checkpointRestoreReasonNetworkUpdate).Inc()
		return false, err
	}
	cniNodeCheckpointRestoreCount.WithLabelValues(checkpointRestoreResultHit, checkpointRestoreReasonNone).Inc()
	n.log.Info("restored stable instance and trunk state from CNINode checkpoint",
		"trunkENIID", trunkENIID)
	return true, nil
}

// DeleteResources performs clean up of all the resource pools and provider of the nodes
func (n *node) DeleteResources(resourceManager resource.ResourceManager) error {
	n.lock.Lock()
	defer n.lock.Unlock()

	// A failed Init releases what it created, so a node that is not ready holds nothing. Its instance type can be
	// unknown, and the providers would report that as unsupported on the Node that has the name now.
	if !n.ready {
		return nil
	}

	// Mark the node as not ready to prevent processing for any further pod events
	n.ready = false

	var errDelete []error
	for _, resourceProvider := range resourceManager.GetResourceProviders() {
		if resourceProvider.IsInstanceSupported(n.instance) {
			err := resourceProvider.DeInitResource(n.instance)
			if err != nil {
				errDelete = append(errDelete, err)
				n.log.Error(err, "failed to de initialize provider")
			}
		}
	}

	if len(errDelete) > 0 {
		return fmt.Errorf("failed to intalize the resources %v", errDelete)
	}

	return nil
}

// UpdateInstanceCustomSubnet updates current required custom subnet
func (n *node) UpdateCustomNetworkingSpecs(subnetID string, securityGroup []string) {
	n.instance.SetNewCustomNetworkingSpec(subnetID, securityGroup)
}

// IsReady returns true if all the providers have been initialized
func (n *node) IsReady() bool {
	n.lock.RLock()
	defer n.lock.RUnlock()

	return n.ready
}

// IsManaged returns true if the node is managed by the controller
func (n *node) IsManaged() bool {
	return n.managed
}

// GetNodeInstanceID returns the instance ID without the node lock, as the instance and its ID never change after the
// node is created. The node manager reads it under its own lock, which must not wait for a node Init or Update.
func (n *node) GetNodeInstanceID() string {
	return n.instance.InstanceID()
}

func (n *node) HasInstance() bool {
	n.lock.RLock()
	defer n.lock.RUnlock()

	return n.instance != nil
}

func (n *node) IsNitroInstance() bool {
	n.lock.RLock()
	defer n.lock.RUnlock()

	isNitroInstance, err := utils.IsNitroInstance(n.instance.Type())
	return err == nil && isNitroInstance
}

func (n *node) GetNextReconciliationTime() time.Time {
	n.lock.RLock()
	defer n.lock.RUnlock()

	return n.nextReconciliationTime
}

func (n *node) SetNextReconciliationTime(time time.Time) {
	n.lock.Lock()
	defer n.lock.Unlock()

	n.nextReconciliationTime = time
}

func (n *node) GetReconciliationInterval() time.Duration {
	n.lock.RLock()
	defer n.lock.RUnlock()

	return n.reconciliationInterval
}

func (n *node) SetReconciliationInterval(time time.Duration) {
	n.lock.Lock()
	defer n.lock.Unlock()

	n.reconciliationInterval = time
}
