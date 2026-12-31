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
	"errors"
	"testing"

	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_utils "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/utils"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s/pod"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/trunk"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	oldBranchENI     = "eni-branch-old"
	oldENIAnnotation = `[{"eniId":"` + oldBranchENI + `","ifAddress":"0a:00","privateIp":"10.0.0.9","vlanId":1,"subnetCidr":"10.0.0.0/24"}]`
)

// survivor is a pod that stays bound to a node name while the instance behind it is replaced. Its API server, informer,
// trunks and instances are real, except that EC2 and the API server are in memory.
type survivor struct {
	*testing.T
	provider *branchENIProvider
	live     client.Client
	informer cache.Indexer
	ec2API   *mock_api.MockEC2APIHelper
	current  *v1.Node
	patchErr error
	delayed  []interface{}
}

func newSurvivor(t *testing.T) *survivor {
	ctrl := gomock.NewController(t)
	s := &survivor{T: t, ec2API: mock_api.NewMockEC2APIHelper(ctrl), current: &v1.Node{}}
	bound := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", UID: "uid", Annotations: map[string]string{
			config.ResourceNamePodENI: oldENIAnnotation, "example.com/other": "kept",
		}},
		Spec: v1.PodSpec{NodeName: NodeName, Containers: []v1.Container{{Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{config.ResourceNamePodENI: resource.MustParse("1")},
		}}}},
		Status: v1.PodStatus{Phase: v1.PodRunning},
	}
	base := fake.NewClientBuilder().WithObjects(bound).Build()
	s.live = interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if s.patchErr != nil {
				return s.patchErr
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	clientset := k8sfake.NewSimpleClientset()
	clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, s.pod(), nil })
	converter := pod.PodConverter{}
	s.informer = cache.NewIndexer(converter.Indexer, pod.NodeNameIndexer())
	s.podEvent()

	k8sAPI := mock_k8s.NewMockK8sWrapper(ctrl)
	k8sAPI.EXPECT().GetNode(NodeName).DoAndReturn(func(string) (*v1.Node, error) {
		if s.current == nil {
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, NodeName)
		}
		return s.current, nil
	}).AnyTimes()
	k8sAPI.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	k8sAPI.EXPECT().PatchCNINodeCheckpoint(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	k8sAPI.EXPECT().ClearCNINodeCheckpoint(gomock.Any(), gomock.Any()).AnyTimes()
	queue := mock_worker.NewMockWorker(ctrl)
	queue.EXPECT().SubmitJob(gomock.Any()).AnyTimes()
	queue.EXPECT().SubmitJobAfter(gomock.Any(), NodeDeleteRequeueRequestDelay).
		Do(func(job, _ interface{}) { s.delayed = append(s.delayed, job) }).AnyTimes()
	sgp := mock_utils.NewMockSecurityGroupForPodsAPI(ctrl)
	sgp.EXPECT().GetMatchingSecurityGroupForPods(gomock.Any()).Return(SecurityGroups, nil).AnyTimes()
	s.ec2API.EXPECT().GetSubnet(gomock.Not(gomock.Eq(aws.String("subnet-b")))).
		Return(&ec2types.Subnet{CidrBlock: aws.String("10.0.0.0/24")}, nil).AnyTimes()
	s.ec2API.EXPECT().GetSubnet(aws.String("subnet-b")).
		Return(&ec2types.Subnet{CidrBlock: aws.String("10.0.1.0/24")}, nil).AnyTimes()
	s.ec2API.EXPECT().GetBranchNetworkInterface(aws.String("trunk-old")).
		Return([]*ec2types.NetworkInterface{{NetworkInterfaceId: aws.String(oldBranchENI)}}, nil).AnyTimes()
	s.provider = &branchENIProvider{
		log: logr.Discard(), workerPool: queue, ctx: context.Background(),
		trunksByInstance: map[string]trunkRegistration{}, trunksByNode: map[string][]trunk.TrunkENI{}, podWrites: make(map[string]int),
		apiWrapper: api.Wrapper{
			K8sAPI: k8sAPI, EC2API: s.ec2API, SGPAPI: sgp, PodAPI: pod.NewPodAPIWrapper(s.informer, s.live, clientset.CoreV1()),
		},
	}
	return s
}

func (s *survivor) pod() *v1.Pod {
	current := &v1.Pod{}
	require.NoError(s, s.live.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pod"}, current))
	return current
}

// podEvent delivers the current pod to the informer.
func (s *survivor) podEvent() {
	require.NoError(s, s.informer.Add((&pod.PodConverter{}).StripDownPod(s.pod())))
}

// register initializes the instance under the node name.
func (s *survivor) register(instanceID, trunkID string) (ec2.EC2Instance, error) {
	s.current = branchEligibleNode(NodeName, instanceID)
	interfaces := []ec2types.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("eni-primary"), InterfaceType: aws.String("interface"), PrivateIpAddress: aws.String("10.0.0.5"),
		Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int32(0), Status: ec2types.AttachmentStatusAttached},
	}}
	if trunkID != "" {
		interfaces = append(interfaces, ec2types.InstanceNetworkInterface{
			NetworkInterfaceId: aws.String(trunkID), InterfaceType: aws.String("trunk"),
			Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int32(1), Status: ec2types.AttachmentStatusAttached},
		})
	}
	s.ec2API.EXPECT().GetInstanceDetails(aws.String(instanceID)).Return(&ec2types.Instance{
		SubnetId: aws.String("subnet"), InstanceType: "m5.large", PrivateIpAddress: aws.String("10.0.0.5"), NetworkInterfaces: interfaces,
	}, nil)
	instance := ec2.NewEC2Instance(NodeName, instanceID, config.OSLinux, logr.Discard())
	require.NoError(s, instance.LoadDetails(s.ec2API))
	return instance, s.provider.InitResource(instance)
}

// expectTrunkCreation fails if the pod can still show the old branch ENI to the agent once the trunk is attached.
func (s *survivor) expectTrunkCreation(err error) {
	s.ec2API.EXPECT().CreateAndAttachNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Do(func(_, _, _, _, _, _, _, _, _ interface{}) {
			require.NotContains(s, s.pod().Annotations, config.ResourceNamePodENI)
			require.Equal(s, "kept", s.pod().Annotations["example.com/other"])
		}).Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String("trunk-new")}, err)
}

func (s *survivor) allocate() {
	s.ec2API.EXPECT().CreateNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String("eni-branch-new"), MacAddress: aws.String("mac")}, nil)
	s.ec2API.EXPECT().AssociateBranchToTrunk(aws.String("trunk-new"), aws.String("eni-branch-new"), gomock.Any()).
		Return(&awsec2.AssociateTrunkInterfaceOutput{
			InterfaceAssociation: &ec2types.TrunkInterfaceAssociation{AssociationId: aws.String("association")},
		}, nil)
	s.podEvent()
	_, err := s.provider.CreateAndAnnotateResources("default", "pod", 1)
	require.NoError(s, err)
	require.Contains(s, s.pod().Annotations[config.ResourceNamePodENI], "eni-branch-new")
}

func queuedENIs(t trunk.TrunkENI) (ids []string) {
	for _, eni := range t.Introspect().DeleteQueue {
		ids = append(ids, eni.ID)
	}
	return ids
}

// The trunk of the old instance stays cached for its delayed cleanup, with the UID of the same pod.
func TestSurvivingPodGetsABranchENIOfTheNewInstance(t *testing.T) {
	for _, deleteInWindow := range []bool{true, false} {
		t.Run(map[bool]string{true: "pod deleted before the cleanup", false: "pod deleted after the cleanup"}[deleteInWindow], func(t *testing.T) {
			s := newSurvivor(t)
			oldInstance, err := s.register("i-old", "trunk-old")
			require.NoError(t, err)
			require.NoError(t, s.provider.DeInitResource(oldInstance))
			oldTrunk, _ := s.provider.getRegisteredTrunk(NodeName, "i-old")
			s.expectTrunkCreation(nil)
			_, err = s.register("i-new", "")
			require.NoError(t, err)
			s.allocate()
			newTrunk, _ := s.provider.getRegisteredTrunk(NodeName, "i-new")

			cleanUpOldTrunk := func() {
				require.Len(t, s.delayed, 1)
				_, err := s.provider.ProcessAsyncJob(s.delayed[0])
				require.NoError(t, err)
				_, cached := s.provider.getRegisteredTrunk(NodeName, "i-old")
				require.False(t, cached)
			}
			if !deleteInWindow {
				cleanUpOldTrunk()
				require.Empty(t, queuedENIs(newTrunk))
				require.Contains(t, newTrunk.Introspect().PodToBranchENI, "uid")
			}
			_, err = s.provider.DeleteBranchUsedByPods(NodeName, "uid")
			require.NoError(t, err)
			require.Equal(t, []string{"eni-branch-new"}, queuedENIs(newTrunk))
			if deleteInWindow {
				require.Equal(t, []string{oldBranchENI}, queuedENIs(oldTrunk))
				cleanUpOldTrunk()
				require.Equal(t, []string{"eni-branch-new"}, queuedENIs(newTrunk))
			}
		})
	}
}

func TestSameInstanceKeepsTheBranchENIOfItsPod(t *testing.T) {
	s := newSurvivor(t)
	for range 2 {
		_, err := s.register("i-old", "trunk-old")
		require.NoError(t, err)
		require.Equal(t, oldENIAnnotation, s.pod().Annotations[config.ResourceNamePodENI])
	}
	registered, _ := s.provider.getRegisteredTrunk(NodeName, "i-old")
	require.Contains(t, registered.Introspect().PodToBranchENI, "uid")
}

// The first description of a running instance can miss its interfaces, and the trunk initialization describes it again.
func TestSameInstanceKeepsTheBranchENIAfterAnIncompleteDescription(t *testing.T) {
	s := newSurvivor(t)
	s.current = branchEligibleNode(NodeName, "i-old")
	s.ec2API.EXPECT().GetInstanceDetails(aws.String("i-old")).Return(&ec2types.Instance{
		SubnetId: aws.String("subnet"), InstanceType: "m5.large", PrivateIpAddress: aws.String("10.0.0.5"),
	}, nil)
	s.ec2API.EXPECT().GetInstanceNetworkInterface(aws.String("i-old")).Return([]ec2types.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("trunk-old"), InterfaceType: aws.String("trunk"),
		Attachment: &ec2types.InstanceNetworkInterfaceAttachment{Status: ec2types.AttachmentStatusAttached},
	}}, nil)
	instance := ec2.NewEC2Instance(NodeName, "i-old", config.OSLinux, logr.Discard())
	require.NoError(t, instance.LoadDetails(s.ec2API))
	require.NoError(t, s.provider.InitResource(instance))
	require.Equal(t, oldENIAnnotation, s.pod().Annotations[config.ResourceNamePodENI])
}

// The informer can still show the pod as it was before the controller wrote the old branch ENI to it.
func TestSurvivingPodIsFoundWithALaggingInformer(t *testing.T) {
	s := newSurvivor(t)
	lagging := (&pod.PodConverter{}).StripDownPod(s.pod())
	delete(lagging.Annotations, config.ResourceNamePodENI)
	lagging.ResourceVersion = "1"
	require.NoError(t, s.informer.Update(lagging))
	s.expectTrunkCreation(nil)
	_, err := s.register("i-new", "")
	require.NoError(t, err)
	s.allocate()
}

// No trunk is created while a pod still shows the old branch ENI, and Init can be repeated after each step.
func TestInitAfterAFailedAnnotationRemovalOrTrunkCreation(t *testing.T) {
	s := newSurvivor(t)
	s.patchErr = errors.New("API server is down")
	_, err := s.register("i-new", "") // creating the trunk would be an unexpected call
	require.ErrorIs(t, err, s.patchErr)

	s.patchErr = nil
	s.expectTrunkCreation(errors.New("stopped before the trunk existed"))
	_, err = s.register("i-new", "")
	require.Error(t, err)

	s.expectTrunkCreation(nil) // the informer still shows the old annotation
	_, err = s.register("i-new", "")
	require.NoError(t, err)
	s.allocate()
}
