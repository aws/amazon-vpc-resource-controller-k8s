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

package trunk

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2/api"
	ec2Errors "github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/errors"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/vpc"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/samber/lo"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsEc2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// MaxAllocatableVlanIds is the maximum number of Vlan Ids that can be allocated per trunk.
	MaxAllocatableVlanIds = 121
	// MaxDeleteRetries is the maximum number of times the ENI will be retried before being removed from the delete queue
	MaxDeleteRetries    = 3
	SubnetLabel         = "subnet"
	SecurityGroupsLabel = "security_groups"
)

var (
	InterfaceTypeTrunk   = "trunk"
	TrunkEniDescription  = "trunk-eni"
	BranchEniDescription = "branch-eni"
)

var ErrCurrentlyAtMaxCapacity = fmt.Errorf("cannot create more branches at this point as used branches plus the " +
	"delete queue is at max capacity")

var errNeedsColdInit = errors.New("restored trunk needs cold initialization")

var (
	trunkENIOperationsErrCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "trunk_eni_operations_err_count",
			Help: "The number of errors encountered for operations on Trunk ENI",
		},
		[]string{"operation"},
	)
	unreconciledTrunkENICount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "unreconciled_trunk_network_interfaces",
			Help: "The number of unreconciled trunk network interfaces",
		},
		[]string{"attribute"},
	)
	branchENIOperationsSuccessCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "branch_eni_opeartions_success_count",
			Help: "The number of branch ENI succeeded operations",
		},
		[]string{"operation"},
	)
	branchENIOperationsFailureCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "branch_eni_opeartions_failure_count",
			Help: "The number of branch ENI failed operations",
		},
		[]string{"operation"},
	)

	prometheusRegistered = false
)

type TrunkENI interface {
	// InitTrunk initializes trunk interface. beforeCreate is called with the pods before a trunk is created, and no trunk
	// is created if it fails
	InitTrunk(pods []v1.Pod, beforeCreate func(pods []v1.Pod) error) error
	// CreateAndAssociateBranchENIs creates and associate branch interface/s to trunk interface
	CreateAndAssociateBranchENIs(pod *v1.Pod, securityGroups []string, eniCount int) ([]*ENIDetails, error)
	// PrepareForAllocation verifies restored branch state; it returns the instance only after cold init, and every error is a *PreparationDeferred.
	PrepareForAllocation(listRunningPods func() ([]v1.Pod, error)) (ec2.EC2Instance, error)
	NeedsPreparation() bool
	// Reassign continues the trunk for a new registration of its instance. It returns false if the trunk is not attached
	// to the instance.
	Reassign(instance ec2.EC2Instance) (bool, error)
	// KeepBranchENIsOf takes the branch interfaces that the pods use out of the delete queue, if they were queued before
	// the cutoff
	KeepBranchENIsOf(pods []v1.Pod, cutoff time.Time)
	// PushBranchENIsToCoolDownQueue pushes the pod's branch interfaces to the cool down queue, or defers while the trunk is prepared
	PushBranchENIsToCoolDownQueue(UID string) (deferred bool)
	// HasPendingDeletions reports whether any branch interface waits in the delete queue
	HasPendingDeletions() bool
	// HasCooledDownENIs reports whether any interface was queued before the cutoff
	HasCooledDownENIs(cutoff time.Time) bool
	// DeleteCooledDownENIs deletes the interfaces that were queued before the cutoff. Those of failed creates have no
	// queue time, so every cutoff includes them.
	DeleteCooledDownENIs(cutoff time.Time)
	// Reconcile compares the cache state with the list of pods to identify events that were missed and clean up the dangling interfaces
	Reconcile(pods []v1.Pod) bool
	// PushENIsToFrontOfDeleteQueue pushes the eni network interfaces to the front of the delete queue
	PushENIsToFrontOfDeleteQueue(*v1.Pod, []*ENIDetails)
	// TrunkENIID returns the trunk network interface ID.
	TrunkENIID() string
	InstanceID() string
	// Introspect returns the state of the Trunk ENI
	Introspect() IntrospectResponse
}

// trunkENI is the first trunk network interface of an instance
type trunkENI struct {
	// Log is the logger with the instance details
	log logr.Logger
	// lock is used to perform concurrent operation on the shared variables like the list of used vlan ids
	lock sync.RWMutex
	// Lock order is prepareMu then lock. Once prepared is true, no whole-state commit remains.
	prepareMu              sync.Mutex
	prepared               atomic.Bool
	nextPreparationAttempt time.Time
	preparationBackoff     time.Duration
	checkpointRejected     bool
	// instanceTerminated means EC2 reported this trunk's instance terminated or unknown, so validation
	// and cold initialization can never succeed; preparation stops calling EC2 until DeleteNode removes the trunk.
	instanceTerminated bool
	// ec2ApiHelper is the wrapper interface that provides EC2 API helper functions
	ec2ApiHelper api.EC2APIHelper
	// trunkENIId is the interface id of the trunk network interface
	trunkENIId string
	// instance is the instance as of its last registration. Reassign writes it with both prepareMu and lock held, so
	// either of them is enough to read it.
	instance ec2.EC2Instance
	// usedVlanIds is the list of boolean value representing the used vlan ids
	usedVlanIds []bool
	// branchENIs is the list of BranchENIs associated with the trunk
	uidToBranchENIMap map[string][]*ENIDetails
	// deleteQueue is the queue of ENIs that are being cooled down before being deleted
	deleteQueue []*ENIDetails
	// nodeName tag is the tag added to trunk and branch ENIs created on the node
	nodeIDTag []ec2types.Tag
}

// getConnectionTrackingSpec builds a ConnectionTrackingSpecificationRequest from the
// primary ENI's cached settings. Returns nil if no settings are configured.
func (t *trunkENI) getConnectionTrackingSpec(instance ec2.EC2Instance) *ec2types.ConnectionTrackingSpecificationRequest {
	instanceId := instance.InstanceID()
	tcpEstablishedTimeout, udpStreamTimeout, udpTimeout := instance.GetConnectionTrackingSpec()

	if tcpEstablishedTimeout != nil || udpStreamTimeout != nil || udpTimeout != nil {
		t.log.Info("using connection tracking settings from primary ENI",
			"instanceID", instanceId,
			"tcpEstablishedTimeout", tcpEstablishedTimeout,
			"udpStreamTimeout", udpStreamTimeout,
			"udpTimeout", udpTimeout)
		return &ec2types.ConnectionTrackingSpecificationRequest{
			TcpEstablishedTimeout: tcpEstablishedTimeout,
			UdpStreamTimeout:      udpStreamTimeout,
			UdpTimeout:            udpTimeout,
		}
	}
	return nil
}

// PodENI is a json convertible structure that stores the Branch ENI details that can be
// used by the CNI plugin or the component consuming the resource
type ENIDetails struct {
	// BranchENId is the network interface id of the branch interface
	ID string `json:"eniId"`
	// MacAdd is the MAC address of the network interface
	MACAdd string `json:"ifAddress"`
	// IPv4 and/or IPv6 address assigned to the branch Network interface
	IPV4Addr string `json:"privateIp"`
	IPV6Addr string `json:"ipv6Addr"`
	// VlanId is the VlanId of the branch network interface
	VlanID int `json:"vlanId"`
	// SubnetCIDR is the CIDR block of the subnet
	SubnetCIDR   string `json:"subnetCidr"`
	SubnetV6CIDR string `json:"subnetV6Cidr"`
	// deletionTimeStamp is the time when the pod was marked deleted.
	deletionTimeStamp time.Time
	// deleteRetryCount is the
	deleteRetryCount int
	// ID of association between branch and trunk ENI
	AssociationID string `json:"associationID"`
}

type IntrospectResponse struct {
	TrunkENIID     string
	InstanceID     string
	PodToBranchENI map[string][]ENIDetails
	DeleteQueue    []ENIDetails
}

type IntrospectSummaryResponse struct {
	TrunkENIID     string
	InstanceID     string
	BranchENICount int
	DeleteQueueLen int
}

// NewTrunkENI returns a new Trunk ENI interface.
func NewTrunkENI(logger logr.Logger, instance ec2.EC2Instance, helper api.EC2APIHelper) TrunkENI {
	state := newRecoveredBranchState()
	return &trunkENI{
		log:               logger,
		usedVlanIds:       state.usedVlanIDs,
		ec2ApiHelper:      helper,
		instance:          instance,
		uidToBranchENIMap: state.uidToBranchENIMap,
		nodeIDTag: []ec2types.Tag{
			{
				Key:   aws.String(config.NetworkInterfaceNodeIDKey),
				Value: aws.String(instance.InstanceID()),
			},
		},
	}
}

func PrometheusRegister() {
	if !prometheusRegistered {
		metrics.Registry.MustRegister(trunkENIOperationsErrCount)
		metrics.Registry.MustRegister(unreconciledTrunkENICount)
		metrics.Registry.MustRegister(branchENIOperationsSuccessCount)
		metrics.Registry.MustRegister(branchENIOperationsFailureCount)
		// Expose the series the metrics agent reads at 0, so a scraper that baselines a new family keeps the first event.
		for _, operation := range []string{
			"restored_checkpoint_mismatch", "recover_branch_state", "get_vlan_from_tag", "deleted_pod_branch_eni_without_vlan",
			"orphan_branch_eni_vlan_in_use", "unusable_pod_eni_annotation", "branch_eni_unusable_vlan",
		} {
			trunkENIOperationsErrCount.WithLabelValues(operation)
		}
		branchENIOperationsSuccessCount.WithLabelValues("recover_branch_state")

		prometheusRegistered = true
	}
}

func (t *trunkENI) InitTrunk(podList []v1.Pod, beforeCreate func(pods []v1.Pod) error) error {
	restoredTrunkENIID := t.instance.RestoredTrunkENIID()
	if restoredTrunkENIID != "" {
		state := t.buildAnnotationBranchState(podList)
		t.commitBranchState(restoredTrunkENIID, state)
		t.log.V(1).Info("restored trunk identity from CNINode checkpoint", "trunk", restoredTrunkENIID)
		return nil
	}
	if err := t.coldInit(podList, beforeCreate); err != nil {
		return err
	}
	t.prepared.Store(true)
	return nil
}

func (t *trunkENI) coldInit(podList []v1.Pod, beforeCreate func(pods []v1.Pod) error) error {
	instanceID := t.instance.InstanceID()
	log := t.log.WithValues("request", "initialize", "instance ID", instanceID)
	var trunk ec2types.InstanceNetworkInterface
	var err error
	// Every caller loads the instance right before, so reuse the interfaces it read instead of describing it again.
	nwInterfaces := t.instance.TakeNetworkInterfaces()
	if len(nwInterfaces) == 0 {
		nwInterfaces, err = t.ec2ApiHelper.GetInstanceNetworkInterface(&instanceID)
		if err != nil {
			trunkENIOperationsErrCount.WithLabelValues("describe_instance_nw_interface").Inc()
			return err
		}
		// A running instance has a primary interface, so an empty answer does not show that there is no trunk.
		if len(nwInterfaces) == 0 {
			return fmt.Errorf("received no network interfaces of instance %s from EC2", instanceID)
		}
	}
	trunkENIID := ""
	for _, nwInterface := range nwInterfaces {
		// It's possible to get an empty network interface response if the instance is being deleted.
		if nwInterface.InterfaceType == nil {
			return fmt.Errorf("received an empty network interface response from EC2 %+v", nwInterface)
		}
		if *nwInterface.InterfaceType != string(ec2types.NetworkInterfaceTypeTrunk) {
			continue
		}
		// The instance description already reports the attachment state, so only poll a trunk that is still attaching.
		if nwInterface.Attachment == nil || nwInterface.Attachment.Status != ec2types.AttachmentStatusAttached {
			if err = t.ec2ApiHelper.WaitForNetworkInterfaceStatusChange(
				nwInterface.NetworkInterfaceId,
				string(ec2types.AttachmentStatusAttached),
			); err != nil {
				return fmt.Errorf("failed to verify network interface status attached for %v", *nwInterface.NetworkInterfaceId)
			}
		}
		trunkENIID = *nwInterface.NetworkInterfaceId
		trunk = nwInterface
	}
	if trunkENIID == "" {
		freeIndex, err := t.instance.GetHighestUnusedDeviceIndex()
		if err != nil {
			trunkENIOperationsErrCount.WithLabelValues("find_free_index").Inc()
			log.Error(err, "failed to find free device index")
			return err
		}
		if beforeCreate != nil {
			if err := beforeCreate(podList); err != nil {
				return err
			}
		}
		// Trunk ENI doesn't need to have security group timeout as applied on primary ENI or branch ENIs as it is not a endpoint used in connection
		trunk, err := t.ec2ApiHelper.CreateAndAttachNetworkInterface(&instanceID, aws.String(t.instance.SubnetID()),
			t.instance.CurrentInstanceSecurityGroups(), t.nodeIDTag, &freeIndex, &TrunkEniDescription, &InterfaceTypeTrunk, nil, nil)
		if err != nil {
			trunkENIOperationsErrCount.WithLabelValues("create_trunk_eni").Inc()
			return err
		}
		trunkENIID = *trunk.NetworkInterfaceId
		t.commitBranchState(trunkENIID, newRecoveredBranchState())
		log.Info("created a new trunk interface", "trunk id", trunkENIID)
		return nil
	}
	// the node already have trunk, let's check if its SGs and Subnets match with expected
	t.observeTrunkConfig(trunk.NetworkInterfaceId, trunk.SubnetId, trunk.Groups)

	// Get the list of branch ENIs
	branchInterfaces, err := t.ec2ApiHelper.GetBranchNetworkInterface(&trunkENIID)
	if err != nil {
		return err
	}
	state := t.buildRecoveredBranchState(podList, branchInterfaces)
	t.commitBranchState(trunkENIID, state)
	log.V(1).Info("successfully initialized trunk with all associated branch interfaces",
		"trunk", trunkENIID, "branch interfaces", state.uidToBranchENIMap)
	return nil
}

// observeTrunkConfig reports how the trunk ENI's security groups and subnet differ from the ENIConfig.
func (t *trunkENI) observeTrunkConfig(trunkENIID *string, subnetID *string, groups []ec2types.GroupIdentifier) {
	expectedSubnetID, expectedSecurityGroups := t.instance.GetCustomNetworkingSpec()
	if len(expectedSecurityGroups) == 0 && expectedSubnetID == "" {
		return
	}
	slices.Sort(expectedSecurityGroups)
	trunkSGs := lo.Map(groups, func(g ec2types.GroupIdentifier, _ int) string {
		return lo.FromPtr(g.GroupId)
	})
	slices.Sort(trunkSGs)

	mismatchedSubnets := expectedSubnetID != lo.FromPtr(subnetID)
	mismatchedSGs := !slices.Equal(expectedSecurityGroups, trunkSGs)

	extraSGsInTrunk, missingSGsInTrunk := lo.Difference(trunkSGs, expectedSecurityGroups)
	t.log.Info("Observed trunk ENI config",
		"instanceID", t.instance.InstanceID(),
		"trunkENIID", lo.FromPtr(trunkENIID),
		"configuredTrunkSGs", trunkSGs,
		"configuredTrunkSubnet", lo.FromPtr(subnetID),
		"desiredTrunkSGs", expectedSecurityGroups,
		"desiredTrunkSubnet", expectedSubnetID,
		"mismatchedSGs", mismatchedSGs,
		"mismatchedSubnets", mismatchedSubnets,
		"missingSGs", missingSGsInTrunk,
		"extraSGs", extraSGsInTrunk,
	)

	if mismatchedSGs {
		unreconciledTrunkENICount.WithLabelValues(SecurityGroupsLabel).Inc()
	}

	if mismatchedSubnets {
		unreconciledTrunkENICount.WithLabelValues(SubnetLabel).Inc()
	}
}

type recoveredBranchState struct {
	uidToBranchENIMap map[string][]*ENIDetails
	deleteQueue       []*ENIDetails
	usedVlanIDs       []bool
}

func newRecoveredBranchState() *recoveredBranchState {
	state := &recoveredBranchState{
		uidToBranchENIMap: make(map[string][]*ENIDetails),
		usedVlanIDs:       make([]bool, MaxAllocatableVlanIds),
	}
	// VlanID 0 cannot be assigned.
	state.usedVlanIDs[0] = true
	return state
}

func (t *trunkENI) buildAnnotationBranchState(pods []v1.Pod) *recoveredBranchState {
	state := newRecoveredBranchState()
	for index := range pods {
		branchENIs := t.decodeBranchInterfacesUsedByPod(&pods[index])
		if len(branchENIs) == 0 {
			continue
		}
		state.uidToBranchENIMap[string(pods[index].UID)] = branchENIs
		for _, branchENI := range branchENIs {
			if branchENI.VlanID != 0 {
				state.usedVlanIDs[branchENI.VlanID] = true
			}
		}
	}
	return state
}

func (t *trunkENI) buildRecoveredBranchState(
	pods []v1.Pod,
	branchInterfaces []*ec2types.NetworkInterface,
) *recoveredBranchState {
	state := newRecoveredBranchState()
	branchByID := make(map[string]*ec2types.NetworkInterface, len(branchInterfaces))
	for _, branchInterface := range branchInterfaces {
		branchByID[aws.ToString(branchInterface.NetworkInterfaceId)] = branchInterface
	}
	for index := range pods {
		uid := string(pods[index].UID)
		for _, branchENI := range t.decodeBranchInterfacesUsedByPod(&pods[index]) {
			branchInterface, found := branchByID[branchENI.ID]
			if !found {
				trunkENIOperationsErrCount.WithLabelValues("get_branch_eni_from_ec2").Inc()
				t.log.Error(fmt.Errorf("eni allocated to pod not found in ec2"),
					"eni not found", "eni", branchENI, "podUID", uid)
				continue
			}
			if branchENI.VlanID == 0 {
				if vlanID, err := t.getVlanIdFromTag(branchInterface.TagSet); err == nil {
					branchENI.VlanID = vlanID
				}
			}
			state.uidToBranchENIMap[uid] = append(state.uidToBranchENIMap[uid], branchENI)
			if branchENI.VlanID != 0 {
				state.usedVlanIDs[branchENI.VlanID] = true
			}
			delete(branchByID, branchENI.ID)
		}
	}
	t.lock.RLock()
	queued := make(map[string]ENIDetails, len(t.deleteQueue))
	for _, eni := range t.deleteQueue {
		queued[eni.ID] = *eni
	}
	t.lock.RUnlock()
	for id, branchInterface := range branchByID {
		details := &ENIDetails{
			ID:                id,
			deletionTimeStamp: time.Now(),
		}
		eni, isQueued := queued[id]
		if isQueued {
			// A pod deleted before preparation keeps its cooldown start and trunk association.
			details.deletionTimeStamp, details.AssociationID = eni.deletionTimeStamp, eni.AssociationID
		}
		vlanID, err := t.getVlanIdFromTag(branchInterface.TagSet)
		switch {
		case err != nil && !isQueued:
			// Only tags vouch for an orphan no pod claims, so one without a usable VLAN tag is left alone.
			trunkENIOperationsErrCount.WithLabelValues("get_vlan_from_tag").Inc()
			t.log.Error(err, "skipping orphan branch ENI without a usable VLAN tag", "interface", id)
			continue
		case err != nil:
			// A deleted pod's annotation named this ENI, so delete it by ID even without a VLAN to free.
			trunkENIOperationsErrCount.WithLabelValues("deleted_pod_branch_eni_without_vlan").Inc()
			t.log.Error(err, "queuing branch ENI of a deleted pod by ID", "interface", id)
		case state.usedVlanIDs[vlanID]:
			// A pod already owns this VLAN, so deleting the orphan must not free it.
			trunkENIOperationsErrCount.WithLabelValues("orphan_branch_eni_vlan_in_use").Inc()
			t.log.Error(fmt.Errorf("orphan branch ENI carries a VLAN a pod owns"),
				"queuing orphan branch ENI by ID", "interface", id, "vlanID", vlanID)
		default:
			details.VlanID = vlanID
			state.usedVlanIDs[vlanID] = true
		}
		state.deleteQueue = append(state.deleteQueue, details)
	}
	// Carried entries and new orphans mix here, and the cleanup stops at the first ENI that has not cooled.
	slices.SortFunc(state.deleteQueue, func(first, second *ENIDetails) int {
		return first.deletionTimeStamp.Compare(second.deletionTimeStamp)
	})
	return state
}

func (t *trunkENI) decodeBranchInterfacesUsedByPod(pod *v1.Pod) []*ENIDetails {
	branchAnnotation, isPresent := pod.Annotations[config.ResourceNamePodENI]
	if !isPresent {
		return nil
	}
	var eniDetails []*ENIDetails
	if err := json.Unmarshal([]byte(branchAnnotation), &eniDetails); err != nil {
		trunkENIOperationsErrCount.WithLabelValues("unusable_pod_eni_annotation").Inc()
		t.log.Error(err, "failed to unmarshal resource annotation",
			"annotationBytes", len(branchAnnotation),
			"podUID", pod.UID)
		return nil
	}
	usable := make([]*ENIDetails, 0, len(eniDetails))
	for _, eni := range eniDetails {
		if eni == nil {
			trunkENIOperationsErrCount.WithLabelValues("unusable_pod_eni_annotation").Inc()
			continue
		}
		if err := validateVlanID(eni.VlanID); err != nil {
			trunkENIOperationsErrCount.WithLabelValues("branch_eni_unusable_vlan").Inc()
			t.log.Error(err,
				"preserving branch ENI ownership while deferring VLAN recovery to EC2 inventory",
				"eni", eni.ID,
				"vlanID", eni.VlanID,
				"podUID", pod.UID)
			eni.VlanID = 0
		}
		usable = append(usable, eni)
	}
	return usable
}

func validateVlanID(vlanID int) error {
	if vlanID <= 0 || vlanID >= MaxAllocatableVlanIds {
		return fmt.Errorf("VLAN ID %d is outside the allocatable range", vlanID)
	}
	return nil
}

func (t *trunkENI) commitBranchState(trunkENIID string, state *recoveredBranchState) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.trunkENIId = trunkENIID
	t.uidToBranchENIMap = state.uidToBranchENIMap
	t.deleteQueue = state.deleteQueue
	t.usedVlanIds = state.usedVlanIDs
}

// Reassign keeps the branch interfaces, VLANs and delete queue. Create jobs of the earlier registration can still run, and
// only this object knows their interfaces.
func (t *trunkENI) Reassign(instance ec2.EC2Instance) (bool, error) {
	t.prepareMu.Lock()
	defer t.prepareMu.Unlock()

	// A checkpoint has no security groups, and a prepared trunk does not load them later.
	if t.prepared.Load() && instance.RestoredTrunkENIID() != "" {
		if err := instance.LoadDetails(t.ec2ApiHelper); err != nil {
			return false, err
		}
	}
	// The preparation validates a trunk that comes from a checkpoint.
	if instance.RestoredTrunkENIID() == "" {
		interfaces := instance.TakeNetworkInterfaces()
		// A running instance has a primary interface, so an empty answer does not show that the trunk is gone.
		if len(interfaces) == 0 {
			return false, fmt.Errorf("received no network interfaces of instance %s from EC2", instance.InstanceID())
		}
		if !lo.ContainsBy(interfaces, func(nwInterface ec2types.InstanceNetworkInterface) bool {
			// EC2 can report a new trunk as attaching for a while after it was attached.
			return aws.ToString(nwInterface.NetworkInterfaceId) == t.TrunkENIID() && nwInterface.Attachment != nil &&
				(nwInterface.Attachment.Status == ec2types.AttachmentStatusAttached ||
					nwInterface.Attachment.Status == ec2types.AttachmentStatusAttaching)
		}) {
			return false, nil
		}
	}
	// A trunk that is not prepared yet reads everything through the new instance when it is.
	t.instanceTerminated = false
	t.nextPreparationAttempt = time.Time{}

	t.lock.Lock()
	defer t.lock.Unlock()
	t.instance = instance
	return true, nil
}

func (t *trunkENI) KeepBranchENIsOf(pods []v1.Pod, cutoff time.Time) {
	type use struct {
		uid string
		eni *ENIDetails
	}
	uses := make(map[string]use)
	for i := range pods {
		for _, eni := range t.decodeBranchInterfacesUsedByPod(&pods[i]) {
			uses[eni.ID] = use{string(pods[i].UID), eni}
		}
	}

	t.lock.Lock()
	defer t.lock.Unlock()
	t.deleteQueue = slices.DeleteFunc(t.deleteQueue, func(queued *ENIDetails) bool {
		used, found := uses[queued.ID]
		if !found || queued.deletionTimeStamp.After(cutoff) {
			return false
		}
		t.log.Info("keeping a queued branch interface that a pod uses", "eni", queued.ID, "uid", used.uid)
		held := t.uidToBranchENIMap[used.uid]
		if lo.ContainsBy(held, func(eni *ENIDetails) bool { return eni.ID == queued.ID }) {
			return true
		}
		// The annotation has the association ID, which an orphan found in EC2 lacks. Only its VLAN can be unusable.
		if used.eni.VlanID == 0 {
			used.eni.VlanID = queued.VlanID
		}
		t.usedVlanIds[used.eni.VlanID] = true
		t.uidToBranchENIMap[used.uid] = append(held, used.eni)
		return true
	})
}

func (t *trunkENI) NeedsPreparation() bool {
	return !t.prepared.Load()
}

func (t *trunkENI) InstanceID() string {
	t.lock.RLock()
	defer t.lock.RUnlock()
	return t.instance.InstanceID()
}

func (t *trunkENI) validateRestoredNetworkInterfaces(trunkENIID string) error {
	primaryENIID := t.instance.PrimaryNetworkInterfaceID()
	if primaryENIID == "" || trunkENIID == "" || primaryENIID == trunkENIID {
		return fmt.Errorf("%w: checkpoint has invalid primary or trunk ENI IDs", errNeedsColdInit)
	}
	interfaces, err := t.ec2ApiHelper.DescribeNetworkInterfaces([]string{primaryENIID, trunkENIID})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) &&
			(apiErr.ErrorCode() == "InvalidNetworkInterfaceID.NotFound" ||
				apiErr.ErrorCode() == "InvalidNetworkInterfaceID.Malformed") {
			return fmt.Errorf("%w: %v", errNeedsColdInit, err)
		}
		return err
	}
	var primaryInterface, trunkInterface *ec2types.NetworkInterface
	for index := range interfaces {
		switch aws.ToString(interfaces[index].NetworkInterfaceId) {
		case primaryENIID:
			primaryInterface = &interfaces[index]
		case trunkENIID:
			trunkInterface = &interfaces[index]
		}
	}
	if primaryInterface == nil {
		return fmt.Errorf("%w: primary ENI %s was not returned", errNeedsColdInit, primaryENIID)
	}
	if primaryInterface.Attachment == nil ||
		primaryInterface.Attachment.InstanceId == nil ||
		*primaryInterface.Attachment.InstanceId != t.instance.InstanceID() ||
		primaryInterface.Attachment.Status != ec2types.AttachmentStatusAttached ||
		primaryInterface.Attachment.DeviceIndex == nil ||
		*primaryInterface.Attachment.DeviceIndex != 0 {
		return fmt.Errorf("%w: primary ENI %s is not attached to instance %s at device index 0",
			errNeedsColdInit, primaryENIID, t.instance.InstanceID())
	}
	if trunkInterface == nil {
		return fmt.Errorf("%w: trunk ENI %s was not returned", errNeedsColdInit, trunkENIID)
	}
	if trunkInterface.InterfaceType != ec2types.NetworkInterfaceTypeTrunk {
		return fmt.Errorf("%w: ENI %s has interface type %q",
			errNeedsColdInit, trunkENIID, trunkInterface.InterfaceType)
	}
	if trunkInterface.Attachment == nil ||
		trunkInterface.Attachment.InstanceId == nil ||
		*trunkInterface.Attachment.InstanceId != t.instance.InstanceID() ||
		trunkInterface.Attachment.Status != ec2types.AttachmentStatusAttached {
		return fmt.Errorf("%w: trunk ENI %s is not attached to instance %s",
			errNeedsColdInit, trunkENIID, t.instance.InstanceID())
	}
	// New branch ENIs and the pod annotation use the checkpoint subnet, so trust it only if the primary ENI agrees.
	checkpoint := t.instance.BuildNodeNetworkState()
	primarySubnetID := aws.ToString(primaryInterface.SubnetId)
	if primarySubnetID != checkpoint.SubnetID {
		return fmt.Errorf("%w: primary ENI %s is in subnet %s, checkpoint says %s",
			errNeedsColdInit, primaryENIID, primarySubnetID, checkpoint.SubnetID)
	}
	primaryIP, errIP := netip.ParseAddr(aws.ToString(primaryInterface.PrivateIpAddress))
	subnetCIDR, errCIDR := netip.ParsePrefix(checkpoint.SubnetCIDRBlock)
	if errIP != nil || errCIDR != nil || !subnetCIDR.Contains(primaryIP) {
		return fmt.Errorf("%w: primary ENI %s address %q is outside checkpoint subnet CIDR %s",
			errNeedsColdInit, primaryENIID, aws.ToString(primaryInterface.PrivateIpAddress), checkpoint.SubnetCIDRBlock)
	}
	if err := t.instance.RefreshPrimaryNetworkInterface(*primaryInterface); err != nil {
		return fmt.Errorf("%w: refreshing primary ENI %s: %v",
			errNeedsColdInit, primaryENIID, err)
	}
	// Restored trunks skip coldInit, so report drift from the interface already described here.
	t.observeTrunkConfig(trunkInterface.NetworkInterfaceId, trunkInterface.SubnetId, trunkInterface.Groups)
	return nil
}

// Reconcile reconciles the state from the API Server to the internal cache of EC2 Branch Interfaces, if the controller
// missed some delete events the reconcile method will perform cleanup for the dangling interfaces
func (t *trunkENI) Reconcile(pods []v1.Pod) bool {
	if !t.prepared.Load() {
		if !t.prepareMu.TryLock() {
			// Preparation is rebuilding this state, so ask to reconcile again soon.
			return true
		}
		defer t.prepareMu.Unlock()
	}
	// Perform under lock to block new pods being added/removed concurrently
	t.lock.Lock()
	defer t.lock.Unlock()

	currentPodSet := make(map[string]struct{})
	var isPresent struct{}
	for _, pod := range pods {
		currentPodSet[string(pod.UID)] = isPresent
	}

	leakedENIs := 0
	for uid, branchENIs := range t.uidToBranchENIMap {
		_, exists := currentPodSet[uid]
		if !exists {
			leakedENIs += 1
			branchENIOperationsSuccessCount.WithLabelValues("leaked_branch_enis").Inc()
			for _, eni := range branchENIs {
				// Pod could have been deleted recently, set the timestamp to current time as controller is not aware of the actual time.
				eni.deletionTimeStamp = time.Now()
				t.deleteQueue = append(t.deleteQueue, eni)
			}
			delete(t.uidToBranchENIMap, uid)
			t.log.Info("leaked eni pushed to delete queue, deleted non-existing pod", "pod uid", uid, "eni", branchENIs)
		}
	}

	return leakedENIs > 0
}

// CreateAndAssociateBranchToTrunk creates a new branch network interface and associates the branch to the trunk
// network interface. It returns a Json convertible structure which has all the required details of the branch ENI
func (t *trunkENI) CreateAndAssociateBranchENIs(pod *v1.Pod, securityGroups []string, eniCount int) ([]*ENIDetails, error) {
	log := t.log.WithValues("request", "create", "pod namespace", pod.Namespace, "pod name", pod.Name)
	// All details come from one registration, even if the instance registers again meanwhile.
	t.lock.RLock()
	instance := t.instance
	t.lock.RUnlock()

	branchENI, isPresent := t.getBranchFromCache(string(pod.UID))
	if isPresent {
		// Possible when older pod with same namespace and name is still being deleted
		return nil, fmt.Errorf("cannot create new eni entry already exist, older entry : %v", branchENI)
	}

	if !t.canCreateMore() {
		return nil, ErrCurrentlyAtMaxCapacity
	}

	// If the security group is empty use the instance security group
	if securityGroups == nil || len(securityGroups) == 0 {
		securityGroups = instance.CurrentInstanceSecurityGroups()
	}

	connectionTrackingSpec := t.getConnectionTrackingSpec(instance)

	var newENIs []*ENIDetails
	var err error
	var nwInterface *ec2types.NetworkInterface
	var vlanID int

	for i := 0; i < eniCount; i++ {
		// Assign VLAN
		vlanID, err = t.assignVlanId()
		if err != nil {
			err = fmt.Errorf("assigning vlad id, %w", err)
			trunkENIOperationsErrCount.WithLabelValues("assign_vlan_id").Inc()
			break
		}

		// Vlan ID tag workaround, as describe trunk association is not supported with assumed role
		tags := []ec2types.Tag{
			{
				Key:   aws.String(config.VLandIDTag),
				Value: aws.String(strconv.Itoa(vlanID)),
			},
			{
				Key:   aws.String(config.TrunkENIIDTag),
				Value: &t.trunkENIId,
			},
		}
		// append the nodeName tag to add to branch ENIs
		tags = append(tags, t.nodeIDTag...)
		// Create Branch ENI
		nwInterface, err = t.ec2ApiHelper.CreateNetworkInterface(&BranchEniDescription,
			aws.String(instance.SubnetID()), securityGroups, tags, nil, nil, connectionTrackingSpec)
		if err != nil {
			err = fmt.Errorf("creating network interface, %w", err)
			t.freeVlanId(vlanID)
			branchENIOperationsFailureCount.WithLabelValues("creating_branch_eni_failed").Inc()
			break
		} else {
			branchENIOperationsSuccessCount.WithLabelValues("created_branch_eni_succeeded").Inc()
		}

		// Branch ENI can have an IPv4 address, IPv6 address, or both
		var v4Addr, v6Addr string
		if nwInterface.PrivateIpAddress != nil {
			v4Addr = *nwInterface.PrivateIpAddress
		}
		if nwInterface.Ipv6Address != nil {
			v6Addr = *nwInterface.Ipv6Address
		}
		newENI := &ENIDetails{
			ID: *nwInterface.NetworkInterfaceId, MACAdd: *nwInterface.MacAddress,
			IPV4Addr: v4Addr, IPV6Addr: v6Addr, SubnetCIDR: instance.SubnetCidrBlock(),
			SubnetV6CIDR: instance.SubnetV6CidrBlock(), VlanID: vlanID,
		}
		newENIs = append(newENIs, newENI)

		// Associate Branch to trunk
		var associationOutput *awsEc2.AssociateTrunkInterfaceOutput
		associationOutput, err = t.ec2ApiHelper.AssociateBranchToTrunk(&t.trunkENIId, nwInterface.NetworkInterfaceId, vlanID)
		if err != nil {
			err = fmt.Errorf("associating branch to trunk, %w", err)
			trunkENIOperationsErrCount.WithLabelValues("associate_branch").Inc()
			break
		}
		newENI.AssociationID = *associationOutput.InterfaceAssociation.AssociationId
	}

	if err != nil {
		log.Error(err, "failed to create ENI, moving the ENI to delete list")
		// Moving to delete list, because it has all the retrying logic in case of failure
		t.PushENIsToFrontOfDeleteQueue(nil, newENIs)
		return nil, err
	}

	t.addBranchToCache(string(pod.UID), newENIs)

	log.Info("successfully created branch interfaces", "interfaces", newENIs,
		"security group used", securityGroups)

	return newENIs, nil
}

// DeleteBranchNetworkInterface deletes the branch network interface and returns an error in case of failure to delete
func (t *trunkENI) PushBranchENIsToCoolDownQueue(UID string) (deferred bool) {
	if !t.prepared.Load() {
		if !t.prepareMu.TryLock() {
			return true
		}
		defer t.prepareMu.Unlock()
	}
	// Lock is required as Reconciler is also performing operation concurrently
	t.lock.Lock()
	defer t.lock.Unlock()

	branchENIs, isPresent := t.uidToBranchENIMap[UID]
	if !isPresent {
		t.log.Info("couldn't find Branch ENI in cache, it could have been released if pod"+
			"succeeded/failed before being deleted", "UID", UID)
		trunkENIOperationsErrCount.WithLabelValues("get_branch_from_cache").Inc()
		return false
	}

	for _, eni := range branchENIs {
		eni.deletionTimeStamp = time.Now()
		t.deleteQueue = append(t.deleteQueue, eni)
	}

	delete(t.uidToBranchENIMap, UID)

	t.log.Info("moved branch network interfaces to delete queue", "Interfaces",
		branchENIs, "UID", UID)
	return false
}

func (t *trunkENI) HasPendingDeletions() bool {
	t.lock.RLock()
	defer t.lock.RUnlock()
	return len(t.deleteQueue) > 0
}

func (t *trunkENI) HasCooledDownENIs(cutoff time.Time) bool {
	t.lock.RLock()
	defer t.lock.RUnlock()
	return lo.ContainsBy(t.deleteQueue, func(eni *ENIDetails) bool { return !eni.deletionTimeStamp.After(cutoff) })
}

func (t *trunkENI) DeleteCooledDownENIs(cutoff time.Time) {
	if !t.prepared.Load() {
		// Preparation replaces provisional ownership with EC2-verified branches before deletion.
		return
	}
	for eni, hasENI := t.popCooledDownENI(cutoff); hasENI; eni, hasENI = t.popCooledDownENI(cutoff) {
		err := t.deleteENI(eni)
		if err != nil {
			eni.deleteRetryCount++
			if eni.deleteRetryCount >= MaxDeleteRetries {
				t.log.Error(err, "forgetting eni as max retries exceeded", "eni", eni)
				// TODO: free vlan id?
				continue
			}
			t.log.Error(err, "failed to delete eni, will retry", "eni", eni)
			t.PushENIsToFrontOfDeleteQueue(nil, []*ENIDetails{eni})
			continue
		}
		t.log.V(1).Info("deleted eni successfully", "eni", eni, "deletion time", time.Now(),
			"pushed to queue time", eni.deletionTimeStamp)
	}
}

// deleteENIs deletes the provided ENIs and frees up the Vlan assigned to then
func (t *trunkENI) deleteENI(eniDetail *ENIDetails) (err error) {
	// Disassociate branch ENI from trunk if association ID exists and delete branch network interface
	if eniDetail.AssociationID != "" {
		err = t.ec2ApiHelper.DisassociateTrunkInterface(&eniDetail.AssociationID)
		if err != nil {
			trunkENIOperationsErrCount.WithLabelValues("disassociate_trunk_error").Inc()
			if !strings.Contains(err.Error(), ec2Errors.NotFoundAssociationID) {
				t.log.Error(err, "failed to disassociate branch ENI from trunk, will try to delete the branch ENI")
				// Not returning error here, fallback to force branch ENI deletion
			} else {
				t.log.Info("AssociationID not found when disassociating branch from trunk ENI, it is already disassociated so delete the branch ENI")
			}
		}
	}
	err = t.ec2ApiHelper.DeleteNetworkInterface(&eniDetail.ID)
	if err != nil {
		branchENIOperationsFailureCount.WithLabelValues("delete_branch_error").Inc()

		if !strings.Contains(err.Error(), ec2Errors.NotFoundInterfaceID) {
			t.log.Error(err, "calling EC2 delete API to delete the branch ENI failed", "BranchENI", eniDetail)
			return err
		} else {
			t.log.Info("The branch ENI was not found by EC2. Will not call EC2 for deletion again", "BranchENI", eniDetail, "Error", err.Error())
		}
	}

	branchENIOperationsSuccessCount.WithLabelValues("deleted_branch_succesfully").Inc()

	t.log.Info("deleted eni", "eni details", eniDetail)

	// Free vlan id used by the branch ENI
	if eniDetail.VlanID != 0 {
		t.freeVlanId(eniDetail.VlanID)
	}

	return nil
}

// pushENIsToFrontOfDeleteQueue pushes the ENI list to the front of the delete queue
func (t *trunkENI) PushENIsToFrontOfDeleteQueue(pod *v1.Pod, eniList []*ENIDetails) {
	t.lock.Lock()
	defer t.lock.Unlock()

	if pod != nil {
		t.log.Info("pushing ENIs to delete queue and removing pod from cache",
			"uid", pod.UID, "ENIs", eniList)
		delete(t.uidToBranchENIMap, string(pod.UID))
	} else {
		t.log.Info("pushing ENIs to delete queue", "ENIs", eniList)
	}

	t.deleteQueue = append(eniList, t.deleteQueue...)
}

// popCooledDownENI pops an ENI from the delete queue. It returns false if the first one was queued after the cutoff,
// because the ones behind it were queued even later.
func (t *trunkENI) popCooledDownENI(cutoff time.Time) (eni *ENIDetails, hasENI bool) {
	t.lock.Lock()
	defer t.lock.Unlock()

	if len(t.deleteQueue) > 0 && !t.deleteQueue[0].deletionTimeStamp.After(cutoff) {
		eni = t.deleteQueue[0]
		hasENI = true
		t.deleteQueue = t.deleteQueue[1:]
	}

	return eni, hasENI
}

// addBranchToCache adds the given branch to the cache if not already present
func (t *trunkENI) addBranchToCache(UID string, branchENIs []*ENIDetails) {
	t.lock.Lock()
	defer t.lock.Unlock()

	if _, ok := t.uidToBranchENIMap[UID]; ok {
		t.log.Info("branch eni already exist not adding again", "request", branchENIs)
		return
	}

	t.uidToBranchENIMap[UID] = branchENIs
}

// getBranchFromCache returns the branch from the cache
func (t *trunkENI) getBranchFromCache(UID string) (branchENIs []*ENIDetails, isPresent bool) {
	t.lock.RLock()
	defer t.lock.RUnlock()

	branchENIs, isPresent = t.uidToBranchENIMap[UID]
	return
}

// assignVlanId assigns a free vlan id from the list of available vlan ids. In the future this can be changed to LL
func (t *trunkENI) assignVlanId() (int, error) {
	t.lock.Lock()
	defer t.lock.Unlock()

	for index, used := range t.usedVlanIds {
		if !used {
			t.usedVlanIds[index] = true
			return index, nil
		}
	}
	return 0, fmt.Errorf("failed to find free vlan id in the available %d ids", len(t.usedVlanIds))
}

// freeVlanId frees a vlan ID currently used by a network interface
func (t *trunkENI) freeVlanId(vlanId int) {
	t.lock.Lock()
	defer t.lock.Unlock()

	isUsed := t.usedVlanIds[vlanId]
	if !isUsed {
		trunkENIOperationsErrCount.WithLabelValues("free_unused_vlan_id").Inc()
		t.log.Error(fmt.Errorf("failed to free a unused vlan id"), "", "vlan id", vlanId)
		return
	}
	t.usedVlanIds[vlanId] = false
}

func (t *trunkENI) getVlanIdFromTag(tags []ec2types.Tag) (int, error) {
	for _, tag := range tags {
		if tag.Key != nil && *tag.Key == config.VLandIDTag {
			vlanID, err := strconv.Atoi(aws.ToString(tag.Value))
			if err != nil {
				return 0, err
			}
			if err := validateVlanID(vlanID); err != nil {
				return 0, err
			}
			return vlanID, nil
		}
	}

	return 0, fmt.Errorf("failed to find vlan tag from the list of tags")
}

func (t *trunkENI) canCreateMore() bool {
	t.lock.RLock()
	defer t.lock.RUnlock()

	branchLimit := vpc.Limits[t.instance.Type()].BranchInterface

	var usedBranches int
	for _, branches := range t.uidToBranchENIMap {
		usedBranches += len(branches)
	}

	if usedBranches+len(t.deleteQueue) < branchLimit {
		return true
	}
	return false
}

func (t *trunkENI) TrunkENIID() string {
	t.lock.RLock()
	defer t.lock.RUnlock()

	return t.trunkENIId
}

func (t *trunkENI) Introspect() IntrospectResponse {
	t.lock.RLock()
	defer t.lock.RUnlock()

	instanceID := t.instance.InstanceID()

	response := IntrospectResponse{
		TrunkENIID:     t.trunkENIId,
		InstanceID:     instanceID,
		PodToBranchENI: make(map[string][]ENIDetails),
	}
	for uid, allENI := range t.uidToBranchENIMap {
		var eniDetails []ENIDetails
		for _, eni := range allENI {
			eniDetails = append(eniDetails, *eni)
		}
		response.PodToBranchENI[uid] = eniDetails
	}
	for _, eni := range t.deleteQueue {
		response.DeleteQueue = append(response.DeleteQueue, *eni)
	}
	return response
}
