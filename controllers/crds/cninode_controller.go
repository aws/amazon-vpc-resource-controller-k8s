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

package crds

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	ec2API "github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api/cleanup"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	prometheusRegistered     = false
	recreateCNINodeCallCount = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "recreate_cniNode_call_count",
			Help: "The number of requests made by controller to recreate CNINode when node exists",
		},
	)
	recreateCNINodeErrCount = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "recreate_cniNode_err_count",
			Help: "The number of requests that failed when controller tried to recreate the CNINode",
		},
	)
	errNodeInstanceIDMissing = fmt.Errorf("current Node instance ID is empty")
)

// nodeInstanceIDWaitPeriod bounds the wait for a Node that registered before its providerID was set: the Node watch
// is Create-only, so the update that adds the ID never wakes the reconciler, and the workqueue error backoff would
// otherwise stretch the retry toward its 1000 s cap.
const nodeInstanceIDWaitPeriod = 10 * time.Second

func prometheusRegister() {
	prometheusRegistered = true

	metrics.Registry.MustRegister(
		recreateCNINodeCallCount,
		recreateCNINodeErrCount)

	prometheusRegistered = true
}

// CNINodeReconciler reconciles a CNINode object
type CNINodeReconciler struct {
	client.Client
	scheme             *runtime.Scheme
	context            context.Context
	log                logr.Logger
	eC2Wrapper         ec2API.EC2Wrapper
	k8sAPI             k8s.K8sWrapper
	clusterName        string
	vpcId              string
	finalizerManager   k8s.FinalizerManager
	newResourceCleaner func(nodeID string, eC2Wrapper ec2API.EC2Wrapper, vpcID string) cleanup.ResourceCleaner
	waitForDeletion    func(types.NamespacedName) error
	pendingFeatures    map[string]cachedCNINodeState
	pendingFeaturesMu  sync.Mutex
}

const pendingFeaturesTTL = 5 * time.Minute

type cachedCNINodeState struct {
	features  []v1alpha1.Feature
	tags      map[string]string
	managedBy v1alpha1.CNINodeManager
	createdAt time.Time
}

func NewCNINodeReconciler(
	client client.Client,
	scheme *runtime.Scheme,
	ctx context.Context,
	logger logr.Logger,
	ec2Wrapper ec2API.EC2Wrapper,
	k8sWrapper k8s.K8sWrapper,
	clusterName string,
	vpcId string,
	finalizerManager k8s.FinalizerManager,
	newResourceCleaner func(nodeID string, eC2Wrapper ec2API.EC2Wrapper, vpcID string) cleanup.ResourceCleaner,
) *CNINodeReconciler {
	return &CNINodeReconciler{
		Client:             client,
		scheme:             scheme,
		context:            ctx,
		log:                logger,
		eC2Wrapper:         ec2Wrapper,
		k8sAPI:             k8sWrapper,
		clusterName:        clusterName,
		vpcId:              vpcId,
		finalizerManager:   finalizerManager,
		newResourceCleaner: newResourceCleaner,
		pendingFeatures:    make(map[string]cachedCNINodeState),
	}
}

//+kubebuilder:rbac:groups=vpcresources.k8s.aws,resources=cninodes,verbs=get;list;watch;create;update;patch;
//+kubebuilder:rbac:groups=vpcresources.k8s.aws,resources=cninodes/status,verbs=get;update;patch

// Reconcile handles CNINode create/update/delete events
// Reconciler will add the finalizer and cluster name tag if it does not exist and finalize on CNINode on deletion to clean up leaked resource on node
func (r *CNINodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cniNode := &v1alpha1.CNINode{}
	if err := r.Client.Get(ctx, req.NamespacedName, cniNode); err != nil {
		if errors.IsNotFound(err) {
			node := &v1.Node{}
			if nodeErr := r.Client.Get(ctx, req.NamespacedName, node); nodeErr == nil {
				if utils.IsAutoModeNode(node) {
					return ctrl.Result{}, nil
				}
				state := r.pendingFeaturesFor(req.Name)
				if err := r.createCNINodeForNode(ctx, node, state); err != nil {
					if err == errNodeInstanceIDMissing {
						r.log.V(1).Info("waiting for the Node's instance ID before creating its CNINode",
							"node", node.Name, "retryAfter", nodeInstanceIDWaitPeriod)
						return ctrl.Result{RequeueAfter: nodeInstanceIDWaitPeriod}, nil
					}
					recreateCNINodeErrCount.Inc()
					if r.k8sAPI != nil {
						utils.SendNodeEventWithNodeObject(r.k8sAPI, node, utils.CNINodeCreateFailed,
							"CNINode failed to be created by the vpc-resource-controller and will be retried", v1.EventTypeWarning, r.log)
					}
					return ctrl.Result{}, err
				}
				r.clearPendingFeatures(req.Name)
				return ctrl.Result{}, nil
			} else if !errors.IsNotFound(nodeErr) {
				return ctrl.Result{}, nodeErr
			}
		}
		// Ignore a CNINode that is gone and has no current Node to own it.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Skip CNINodes owned by another controller (e.g. EKS Auto Mode). The owning
	// controller is responsible for the object's tags, finalizers, status, and
	// resource cleanup; adding our finalizer here would block deletion since our
	// finalizer routine never runs for these objects.
	if cniNode.Spec.ManagedBy != "" && cniNode.Spec.ManagedBy != v1alpha1.ManagedByVPCResourceController {
		r.log.V(1).Info("skipping CNINode managed by another controller", "cniNode", cniNode.Name, "managedBy", cniNode.Spec.ManagedBy)
		return ctrl.Result{}, nil
	}

	nodeFound := true
	node := &v1.Node{}
	if err := r.Client.Get(ctx, req.NamespacedName, node); err != nil {
		if errors.IsNotFound(err) {
			nodeFound = false
		} else {
			r.log.Error(err, "failed to get the node object in CNINode reconciliation, will retry")
			// Requeue request so it can be retried
			return ctrl.Result{}, err
		}
	}
	if nodeFound && utils.IsAutoModeNode(node) {
		return ctrl.Result{}, nil
	}

	if !cniNode.GetDeletionTimestamp().IsZero() {
		r.rememberPendingFeatures(cniNode)
	}

	if cniNode.GetDeletionTimestamp().IsZero() {
		// CNINode is a name-keyed object, but its owner is an individual Node
		// instance. A different current Node UID means the name was reused.
		// Take ownership here rather than having the Node reconciler race this
		// controller over the same object.
		if nodeFound && utils.OwnedByReplacedNode(cniNode.OwnerReferences, node) {
			takenOver := cniNode.DeepCopy()
			for i := range takenOver.OwnerReferences {
				if takenOver.OwnerReferences[i].Kind == "Node" && takenOver.OwnerReferences[i].Name == node.Name {
					takenOver.OwnerReferences[i].UID = node.UID
				}
			}
			if _, ok := takenOver.Spec.Tags[config.NetworkInterfaceNodeIDKey]; ok {
				instanceID := utils.GetNodeInstanceID(node)
				if instanceID == "" {
					r.log.V(1).Info("waiting for the Node's instance ID before taking over its CNINode",
						"node", node.Name, "retryAfter", nodeInstanceIDWaitPeriod)
					return ctrl.Result{RequeueAfter: nodeInstanceIDWaitPeriod}, nil
				}
				takenOver.Spec.Tags[config.NetworkInterfaceNodeIDKey] = instanceID
			}
			r.log.Info("taking over CNINode of a replaced Node", "cniNode", cniNode.Name,
				"nodeUID", node.UID)
			return ctrl.Result{}, r.Client.Patch(ctx, takenOver,
				client.MergeFromWithOptions(cniNode, client.MergeFromWithOptimisticLock{}))
		}
		shouldPatch := false
		cniNodeCopy := cniNode.DeepCopy()
		// Add cluster name tag if it does not exist
		val, ok := cniNode.Spec.Tags[config.VPCCNIClusterNameKey]
		if !ok || val != r.clusterName {
			if len(cniNodeCopy.Spec.Tags) != 0 {
				cniNodeCopy.Spec.Tags[config.VPCCNIClusterNameKey] = r.clusterName
			} else {
				cniNodeCopy.Spec.Tags = map[string]string{
					config.VPCCNIClusterNameKey: r.clusterName,
				}
			}
			shouldPatch = true
		}
		// if node exists, get & add OS label if it does not exist on CNINode
		if nodeFound {
			nodeLabelOS := node.ObjectMeta.Labels[config.NodeLabelOS]
			val, ok = cniNode.ObjectMeta.Labels[config.NodeLabelOS]
			if !ok || val != nodeLabelOS {
				if len(cniNodeCopy.ObjectMeta.Labels) != 0 {
					cniNodeCopy.ObjectMeta.Labels[config.NodeLabelOS] = nodeLabelOS
				} else {
					cniNodeCopy.ObjectMeta.Labels = map[string]string{
						config.NodeLabelOS: nodeLabelOS,
					}
				}
				shouldPatch = true
			}
		}

		if shouldPatch {
			r.log.Info("patching CNINode to add required fields Tags and Labels", "cninode", cniNode.Name)
			return ctrl.Result{}, r.Client.Patch(ctx, cniNodeCopy, client.MergeFromWithOptions(cniNode, client.MergeFromWithOptimisticLock{}))
		}

		// Add finalizer if it does not exist
		if err := r.finalizerManager.AddFinalizers(ctx, cniNode, config.NodeTerminationFinalizer); err != nil {
			r.log.Error(err, "failed to add finalizer on CNINode, will retry", "cniNode", cniNode.Name, "finalizer", config.NodeTerminationFinalizer)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil

	} else { // CNINode is marked for deletion
		if !nodeFound {
			//  node is also deleted, proceed with running the cleanup routine and remove the finalizer

			// run cleanup for Linux nodes only
			if val, ok := cniNode.ObjectMeta.Labels[config.NodeLabelOS]; ok && val == config.OSLinux {
				r.log.Info("running the finalizer routine on cniNode", "cniNode", cniNode.Name)
				// run cleanup when node id is present
				if nodeID, ok := cniNode.Spec.Tags[config.NetworkInterfaceNodeIDKey]; ok && nodeID != "" {
					if err := r.newResourceCleaner(nodeID, r.eC2Wrapper, r.vpcId).DeleteLeakedResources(); err != nil {
						r.log.Error(err, "failed to cleanup resources during node termination")
						ec2API.NodeTerminationENICleanupFailure.Inc()
					}
				}
			}

			if err := r.finalizerManager.RemoveFinalizers(ctx, cniNode, config.NodeTerminationFinalizer); err != nil {
				r.log.Error(err, "failed to remove finalizer on CNINode, will retry", "cniNode", cniNode.Name, "finalizer", config.NodeTerminationFinalizer)
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		} else {
			// Keep our finalizer until every other finalizer has released the
			// object. Otherwise the object could disappear between retries and
			// a later NotFound reconcile would have no features to transfer.
			if hasFinalizerOtherThan(cniNode.Finalizers, config.NodeTerminationFinalizer) {
				r.log.Info("waiting for other finalizers before replacing CNINode",
					"cniNode", cniNode.Name)
				return ctrl.Result{}, nil
			}

			// The deletion is irreversible. Keep the features in this reconcile,
			// delete the old object, then make a fresh object for the current
			// Node. This makes CNINodeReconciler the sole owner of replacement.
			if err := r.finalizerManager.RemoveFinalizers(ctx, cniNode, config.NodeTerminationFinalizer); err != nil {
				r.log.Error(err, "failed to remove finalizer on CNINode, will retry")
				return ctrl.Result{}, err
			}
			// RemoveFinalizers refreshes cniNode before patching it. Capture the
			// refreshed object so a feature added by VPC CNI immediately before
			// finalization is handed off to the replacement too.
			r.rememberPendingFeatures(cniNode)
			state := r.pendingFeaturesFor(cniNode.Name)
			// wait till CNINode is deleted before recreation as the new object will be created with same name to avoid "object already exists" error
			if err := r.waitForCNINodeDeletion(client.ObjectKeyFromObject(cniNode)); err != nil {
				// raise event if CNINode was not deleted after removing the finalizer
				r.k8sAPI.BroadcastEvent(cniNode, utils.CNINodeDeleteFailed, "CNINode delete failed, will be retried",
					v1.EventTypeWarning)
				// requeue to retry CNINode deletion if node exists
				return ctrl.Result{}, err
			}

			r.log.Info("creating CNINode after it has been deleted as node still exists", "cniNode", cniNode.Name)
			recreateCNINodeCallCount.Inc()
			if err := r.createCNINodeForNode(ctx, node, state); err != nil {
				if err == errNodeInstanceIDMissing {
					// Not a create failure: retry once the Node carries its instance ID.
					r.log.V(1).Info("waiting for the Node's instance ID before recreating its CNINode",
						"node", node.Name, "retryAfter", nodeInstanceIDWaitPeriod)
					return ctrl.Result{RequeueAfter: nodeInstanceIDWaitPeriod}, nil
				}
				recreateCNINodeErrCount.Inc()
				// raise event on if CNINode is deleted and could not be recreated by controller
				utils.SendNodeEventWithNodeName(r.k8sAPI, node.Name, utils.CNINodeCreateFailed,
					"CNINode was deleted and failed to be recreated by the vpc-resource-controller", v1.EventTypeWarning, r.log)
				// return nil as object is deleted and we cannot recreate the object now
				return ctrl.Result{}, nil
			}
			r.log.Info("successfully recreated CNINode", "cniNode", cniNode.Name)
		}
	}
	return ctrl.Result{}, nil
}

func hasFinalizerOtherThan(finalizers []string, expected string) bool {
	for _, finalizer := range finalizers {
		if finalizer != expected {
			return true
		}
	}
	return false
}

func (r *CNINodeReconciler) rememberPendingFeatures(cniNode *v1alpha1.CNINode) {
	r.pendingFeaturesMu.Lock()
	defer r.pendingFeaturesMu.Unlock()
	if r.pendingFeatures == nil {
		r.pendingFeatures = make(map[string]cachedCNINodeState)
	}
	now := time.Now()
	for name, cached := range r.pendingFeatures {
		if now.Sub(cached.createdAt) > pendingFeaturesTTL {
			delete(r.pendingFeatures, name)
		}
	}
	r.pendingFeatures[cniNode.Name] = cachedCNINodeState{
		features:  append([]v1alpha1.Feature(nil), cniNode.Spec.Features...),
		tags:      maps.Clone(cniNode.Spec.Tags),
		managedBy: cniNode.Spec.ManagedBy,
		createdAt: now,
	}
}

func (r *CNINodeReconciler) pendingFeaturesFor(name string) cachedCNINodeState {
	r.pendingFeaturesMu.Lock()
	defer r.pendingFeaturesMu.Unlock()
	cached, ok := r.pendingFeatures[name]
	if !ok {
		return cachedCNINodeState{}
	}
	if time.Since(cached.createdAt) > pendingFeaturesTTL {
		delete(r.pendingFeatures, name)
		return cachedCNINodeState{}
	}
	cached.features = append([]v1alpha1.Feature(nil), cached.features...)
	cached.tags = maps.Clone(cached.tags)
	return cached
}

func (r *CNINodeReconciler) clearPendingFeatures(name string) {
	r.pendingFeaturesMu.Lock()
	defer r.pendingFeaturesMu.Unlock()
	delete(r.pendingFeatures, name)
}

// SetupWithManager sets up the controller with the Manager.
func (r *CNINodeReconciler) SetupWithManager(mgr ctrl.Manager, maxNodeConcurrentReconciles int) error {
	if !prometheusRegistered {
		prometheusRegister()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.CNINode{}).
		Watches(&v1.Node{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event event.CreateEvent) bool {
				node, ok := event.Object.(*v1.Node)
				return ok && !utils.IsAutoModeNode(node)
			},
			UpdateFunc:  func(event event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event event.DeleteEvent) bool { return false },
			GenericFunc: func(event event.GenericEvent) bool { return false },
		})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxNodeConcurrentReconciles}).
		Complete(r)
}

// waitTillCNINodeDeleted waits for CNINode to be deleted with timeout and returns error
func (r *CNINodeReconciler) waitTillCNINodeDeleted(nameSpacedCNINode types.NamespacedName) error {
	oldCNINode := &v1alpha1.CNINode{}

	return wait.PollUntilContextTimeout(context.TODO(), 500*time.Millisecond, time.Second*3, true, func(ctx context.Context) (bool, error) {
		if err := r.Client.Get(ctx, nameSpacedCNINode, oldCNINode); err != nil && errors.IsNotFound(err) {
			return true, nil
		}
		return false, nil
	})
}

func (r *CNINodeReconciler) waitForCNINodeDeletion(nameSpacedCNINode types.NamespacedName) error {
	if r.waitForDeletion != nil {
		return r.waitForDeletion(nameSpacedCNINode)
	}
	return r.waitTillCNINodeDeleted(nameSpacedCNINode)
}

func (r *CNINodeReconciler) createCNINodeForNode(ctx context.Context, node *v1.Node, state cachedCNINodeState) error {
	tags := maps.Clone(state.tags)
	if tags == nil {
		tags = make(map[string]string)
	}
	tags[config.VPCCNIClusterNameKey] = r.clusterName
	if _, ok := tags[config.NetworkInterfaceNodeIDKey]; ok {
		instanceID := utils.GetNodeInstanceID(node)
		if instanceID == "" {
			return errNodeInstanceIDMissing
		}
		tags[config.NetworkInterfaceNodeIDKey] = instanceID
	}
	cniNode := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      node.Name,
			Namespace: "",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(node, schema.GroupVersionKind{
				Version: "v1",
				Kind:    "Node",
			})},
			Labels: map[string]string{
				config.NodeLabelOS: utils.GetNodeOS(node),
			},
			Finalizers: []string{config.NodeTerminationFinalizer},
		},
		Spec: v1alpha1.CNINodeSpec{
			Tags:      tags,
			Features:  state.features,
			ManagedBy: state.managedBy,
		},
	}
	return client.IgnoreAlreadyExists(r.Client.Create(ctx, cniNode))
}
