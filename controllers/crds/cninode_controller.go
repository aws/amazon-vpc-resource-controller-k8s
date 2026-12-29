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
	"maps"
	"slices"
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
)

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
	// handoffs holds the *cniNodeHandoff of a finalized CNINode per node name
	handoffs sync.Map
}

// cniNodeHandoff carries the spec of a finalized CNINode over to the one recreated for the same instance, because older
// agents publish their features only once and keep running when the instance registers again.
type cniNodeHandoff struct {
	instanceID string
	spec       v1alpha1.CNINodeSpec
}

// handoffExpiry is how long a handoff waits for a Node. Most nodes that are gone never register again.
const handoffExpiry = 5 * time.Minute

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
	}
}

//+kubebuilder:rbac:groups=vpcresources.k8s.aws,resources=cninodes,verbs=get;list;watch;create;update;patch;
//+kubebuilder:rbac:groups=vpcresources.k8s.aws,resources=cninodes/status,verbs=get;update;patch

// Reconcile handles CNINode create/update/delete events
// Reconciler will add the finalizer and cluster name tag if it does not exist and finalize on CNINode on deletion to clean up leaked resource on node
func (r *CNINodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cniNode := &v1alpha1.CNINode{}
	err := r.Get(ctx, req.NamespacedName, cniNode)
	if err != nil && !errors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	missing := errors.IsNotFound(err)

	// Skip CNINodes owned by another controller (e.g. EKS Auto Mode). The owning
	// controller is responsible for the object's tags, finalizers, status, and
	// resource cleanup; adding our finalizer here would block deletion since our
	// finalizer routine never runs for these objects.
	if cniNode.Spec.ManagedBy != "" && cniNode.Spec.ManagedBy != v1alpha1.ManagedByVPCResourceController {
		r.log.V(1).Info("skipping CNINode managed by another controller", "cniNode", cniNode.Name, "managedBy", cniNode.Spec.ManagedBy)
		return ctrl.Result{}, nil
	}

	node := &v1.Node{}
	err = r.Get(ctx, req.NamespacedName, node)
	if err != nil && !errors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	nodeFound := err == nil
	if nodeFound && utils.IsAutoModeNode(node) {
		if !missing && cniNode.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		// The CNINode belongs to a standard node that had the name. Release it as if no Node existed, because our
		// finalizer keeps Auto Mode from creating its own.
		nodeFound = false
	}

	if missing {
		if !nodeFound || !node.DeletionTimestamp.IsZero() {
			if saved, ok := r.handoffs.Load(req.Name); ok {
				time.AfterFunc(handoffExpiry, func() { r.handoffs.CompareAndDelete(req.Name, saved) })
			}
			return ctrl.Result{}, nil
		}
		err := r.createCNINodeForNode(ctx, node)
		if errors.IsAlreadyExists(err) {
			// The cache said NotFound but another writer recreated the object in the gap. Re-evaluate against
			// the object that won.
			return ctrl.Result{Requeue: true}, nil
		}
		if err != nil {
			recreateCNINodeErrCount.Inc()
			if r.k8sAPI != nil {
				utils.SendNodeEventWithNodeObject(r.k8sAPI, node, utils.CNINodeCreateFailed,
					"CNINode failed to be created by the vpc-resource-controller and will be retried", v1.EventTypeWarning, r.log)
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if cniNode.DeletionTimestamp.IsZero() {
		r.handoffs.Delete(req.Name)
		if nodeFound && utils.OwnedByReplacedNode(cniNode.OwnerReferences, node) {
			// Older aws-node versions can publish features just once at startup.
			takenOver := cniNode.DeepCopy()
			for i := range takenOver.OwnerReferences {
				if takenOver.OwnerReferences[i].Kind == "Node" && takenOver.OwnerReferences[i].Name == node.Name {
					takenOver.OwnerReferences[i].UID = node.UID
				}
			}
			// It names the replaced instance. Only v1.7.4 to v1.7.7 wrote it.
			delete(takenOver.Spec.Tags, config.NetworkInterfaceNodeIDKey)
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
	}

	if !nodeFound && cniNode.Labels[config.NodeLabelOS] == config.OSLinux {
		if nodeID := cniNode.Spec.Tags[config.NetworkInterfaceNodeIDKey]; nodeID != "" {
			if err := r.newResourceCleaner(nodeID, r.eC2Wrapper, r.vpcId).DeleteLeakedResources(); err != nil {
				r.log.Error(err, "failed to cleanup resources during node termination")
				ec2API.NodeTerminationENICleanupFailure.Inc()
			}
		}
	}
	// Without a live Node, the checkpoint tells which instance the spec belongs to.
	instanceID := ""
	if nodeFound && node.DeletionTimestamp.IsZero() {
		instanceID = utils.GetNodeInstanceID(node)
	} else if state := cniNode.Status.NodeNetworkState; state != nil {
		instanceID = state.InstanceID
	}
	hadFinalizer := slices.Contains(cniNode.Finalizers, config.NodeTerminationFinalizer)
	if err := r.finalizerManager.RemoveFinalizers(ctx, cniNode, config.NodeTerminationFinalizer); err != nil {
		return ctrl.Result{}, err
	}
	if instanceID != "" {
		r.handoffs.Store(req.Name, &cniNodeHandoff{instanceID: instanceID, spec: cniNode.Spec})
	} else {
		r.handoffs.Delete(req.Name)
	}
	if nodeFound && hadFinalizer {
		recreateCNINodeCallCount.Inc()
	}
	// The CNINode watch reports when the object is gone, and it is recreated then.
	return ctrl.Result{}, nil
}

// standardNodeJoined admits the event of a standard Node that is new under its name
var standardNodeJoined = predicate.Funcs{
	CreateFunc: func(event event.CreateEvent) bool {
		node, ok := event.Object.(*v1.Node)
		return ok && !utils.IsAutoModeNode(node)
	},
	// An informer that missed a deletion while its watch was interrupted reports the replacement as an Update.
	UpdateFunc: func(event event.UpdateEvent) bool {
		node, ok := event.ObjectNew.(*v1.Node)
		return ok && event.ObjectOld.GetUID() != node.UID && !utils.IsAutoModeNode(node)
	},
	DeleteFunc:  func(event event.DeleteEvent) bool { return false },
	GenericFunc: func(event event.GenericEvent) bool { return false },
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
		}), builder.WithPredicates(standardNodeJoined)).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxNodeConcurrentReconciles}).
		Complete(r)
}

func (r *CNINodeReconciler) createCNINodeForNode(ctx context.Context, node *v1.Node) error {
	var spec v1alpha1.CNINodeSpec
	if saved, ok := r.handoffs.Load(node.Name); ok && saved.(*cniNodeHandoff).instanceID == utils.GetNodeInstanceID(node) {
		spec = saved.(*cniNodeHandoff).spec
	}
	tags := map[string]string{}
	maps.Copy(tags, spec.Tags)
	tags[config.VPCCNIClusterNameKey] = r.clusterName
	delete(tags, config.NetworkInterfaceNodeIDKey)
	spec.Tags = tags
	owner := metav1.NewControllerRef(node, v1.SchemeGroupVersion.WithKind("Node"))
	owner.BlockOwnerDeletion = nil // setting it can require permission on nodes/finalizers, which this role lacks
	cniNode := &v1alpha1.CNINode{
		ObjectMeta: metav1.ObjectMeta{
			Name:            node.Name,
			Namespace:       "",
			OwnerReferences: []metav1.OwnerReference{*owner},
			Labels: map[string]string{
				config.NodeLabelOS: utils.GetNodeOS(node),
			},
			Finalizers: []string{config.NodeTerminationFinalizer},
		},
		Spec: spec,
	}
	return r.Client.Create(ctx, cniNode)
}
