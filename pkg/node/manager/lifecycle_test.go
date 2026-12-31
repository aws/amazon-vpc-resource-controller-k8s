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

package manager

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	rcV1alpha1 "github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	mock_pod "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s/pod"
	mock_node "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/node"
	mock_provider "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/provider"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/node"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/ip"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/utils/keymutex"
)

// announcedLocks reports every operation that is about to take its lifecycle lock.
type announcedLocks struct {
	keymutex.KeyMutex
	arrived chan struct{}
}

func (l announcedLocks) LockKey(id string) {
	l.arrived <- struct{}{}
	l.KeyMutex.LockKey(id)
}

// A new registration initializes while the Init of the earlier one still reads EC2, and the earlier one's Delete runs
// last. The pool that remains must be the new registration's.
func TestReplacementDuringInitKeepsItsOwnPool(t *testing.T) {
	for name, second := range map[string]string{"node name reused": "i-b", "same instance registers again": "i-a"} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mock := NewMock(ctrl, map[string]node.Node{})
			m, ec2, k8sAPI := &mock.Manager, mock.MockEC2API, mock.MockK8sAPI
			locks := announcedLocks{keymutex.NewHashed(1), make(chan struct{}, 3)}
			m.lifecycleLocks = locks
			pods := mock_pod.NewMockPodClientAPIWrapper(ctrl)
			m.wrapper.PodAPI = pods
			poolJobs := mock_worker.NewMockWorker(ctrl)
			poolJobs.EXPECT().SubmitJob(gomock.Any()).AnyTimes()
			windows := ip.NewIPv4Provider(logr.Discard(), m.wrapper, poolJobs, config.ResourceConfig{}, mock.MockConditions)
			mock.MockResourceManager.EXPECT().GetResourceProviders().
				Return(map[string]provider.ResourceProvider{config.ResourceNameIPAddress: windows}).AnyTimes()
			mock.MockConditions.EXPECT().IsWindowsIPAMEnabled().Return(true).AnyTimes()
			mock.MockConditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(false).AnyTimes()
			pods.EXPECT().GetRunningPodsOnNode(nodeName).Return(nil, nil).AnyTimes()
			k8sAPI.EXPECT().GetConfigMap(gomock.Any(), gomock.Any()).Return(&v1.ConfigMap{}, nil).AnyTimes()
			k8sAPI.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			k8sAPI.EXPECT().GetCNINode(gomock.Any()).Return(&rcV1alpha1.CNINode{}, nil).AnyTimes()
			var current *v1.Node
			k8sAPI.EXPECT().GetNode(nodeName).DoAndReturn(func(string) (*v1.Node, error) { return current, nil }).AnyTimes()
			var advertised atomic.Int32
			k8sAPI.EXPECT().AdvertiseCapacityIfNotSet(nodeName, gomock.Any(), config.ResourceNameIPAddress, gomock.Any()).
				DoAndReturn(func(string, string, string, int) error { advertised.Add(1); return nil }).AnyTimes()

			ec2.EXPECT().GetInstanceDetails(gomock.Any()).Return(&ec2types.Instance{
				SubnetId: aws.String("subnet"), InstanceType: "t3.medium", PrivateIpAddress: aws.String("10.0.0.1"),
				NetworkInterfaces: []ec2types.InstanceNetworkInterface{{
					NetworkInterfaceId: aws.String("eni"), PrivateIpAddress: aws.String("10.0.0.1"),
					Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int32(0)},
				}},
			}, nil).AnyTimes()
			ec2.EXPECT().GetSubnet(gomock.Any()).Return(&ec2types.Subnet{CidrBlock: aws.String("10.0.0.0/24")}, nil).AnyTimes()
			reading, release := make(chan struct{}), make(chan struct{})
			var reads atomic.Int32
			ec2.EXPECT().GetInstanceNetworkInterface(gomock.Any()).DoAndReturn(
				func(*string) ([]ec2types.InstanceNetworkInterface, error) {
					address := "10.0.0.3"
					if reads.Add(1) == 1 {
						address = "10.0.0.2"
						close(reading)
						<-release
					}
					return []ec2types.InstanceNetworkInterface{{
						NetworkInterfaceId: aws.String("eni"),
						PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{
							{Primary: aws.Bool(false), PrivateIpAddress: aws.String(address)},
						},
					}}, nil
				}).Times(2)

			var jobs []AsyncOperationJob
			mock.MockWorker.EXPECT().SubmitJob(gomock.Any()).Do(func(job interface{}) {
				jobs = append(jobs, job.(AsyncOperationJob))
			}).Times(3)
			run := func(job AsyncOperationJob) <-chan struct{} {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = m.performAsyncOperation(job)
				}()
				return done
			}
			register := func(id string) {
				current = replacementNode(id, "")
				current.Labels[config.NodeLabelOS] = config.OSWindows
				require.NoError(t, m.AddNode(nodeName))
			}

			register("i-a")
			firstInit := run(jobs[0])
			<-reading
			for len(locks.arrived) > 0 {
				<-locks.arrived
			}
			require.NoError(t, m.DeleteNode(nodeName))
			register(second)
			secondInit := run(jobs[2])
			select { // either it waits for the running Init, or nothing orders the two and it finishes first
			case <-locks.arrived:
			case <-secondInit:
			}
			close(release)
			<-firstInit
			<-secondInit
			<-run(jobs[1])

			cached, _ := m.GetNode(nodeName)
			require.True(t, cached.IsReady())
			require.Equal(t, second, cached.GetNodeInstanceID())
			pool, found := windows.GetPool(nodeName)
			require.True(t, found, "the current node is ready but has no Windows pool")
			require.Contains(t, pool.Introspect().WarmResources, "10.0.0.3/24", "the pool belongs to the earlier registration")
			require.EqualValues(t, 1, advertised.Load(), "the earlier registration advertised its capacity")
		})
	}
}

// Init and Update of a superseded registration do nothing, and a registration superseded while it initializes does not
// go on to advertise its capacity. gomock fails the test on any unexpected call.
func TestSupersededRegistrationStops(t *testing.T) {
	ctrl := gomock.NewController(t)
	mock := NewMock(ctrl, map[string]node.Node{nodeName: unManagedNode})
	for _, op := range []AsyncOperation{Init, Update} {
		_, err := mock.Manager.performAsyncOperation(AsyncOperationJob{op: op, node: mock.MockNode, nodeName: nodeName})
		require.NoError(t, err)
	}

	mock.Manager.dataStore[nodeName] = mock.MockNode
	mock.MockNode.EXPECT().GetNodeInstanceID().Return(instanceID).AnyTimes()
	mock.MockK8sAPI.EXPECT().GetNode(nodeName).Return(v1Node, nil)
	mock.MockK8sAPI.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	mock.MockNode.EXPECT().InitResources(mock.MockResourceManager).Do(func(interface{}) {
		mock.Manager.dataStore[nodeName] = unManagedNode
	}).Return(nil)
	_, err := mock.Manager.performAsyncOperation(AsyncOperationJob{op: Init, node: mock.MockNode, nodeName: nodeName})
	require.NoError(t, err)
}

// A registration superseded before its Init ran holds nothing, and its instance type is unknown. Its Delete must not ask
// a provider about it, which would send an "unsupported instance type" event to the Node that has the name now.
func TestDeleteOfARegistrationThatNeverInitialized(t *testing.T) {
	ctrl := gomock.NewController(t)
	mock := NewMock(ctrl, map[string]node.Node{nodeName: unManagedNode})
	mock.MockResourceManager.EXPECT().GetResourceProviders().Return(map[string]provider.ResourceProvider{
		config.ResourceNamePodENI: mock_provider.NewMockResourceProvider(ctrl),
	}).AnyTimes()
	superseded := node.NewManagedNode(logr.Discard(), nodeName, instanceID, config.OSLinux, mock.MockK8sAPI, mock.MockEC2API)
	mock.Manager.retired[nodeName] = []node.Node{superseded}
	for _, op := range []AsyncOperation{Init, Delete} {
		_, err := mock.Manager.performAsyncOperation(AsyncOperationJob{op: op, node: superseded, nodeName: nodeName})
		require.NoError(t, err)
	}
}

// Both Windows pools of every earlier registration must be drained before the first provider of the new one reads EC2,
// whichever job comes first. An error of the cleanup is logged although the Init succeeds.
func TestInitCleansUpEarlierRegistrationsFirst(t *testing.T) {
	ctrl := gomock.NewController(t)
	first, second, current := mock_node.NewMockNode(ctrl), mock_node.NewMockNode(ctrl), mock_node.NewMockNode(ctrl)
	for id, n := range map[string]*mock_node.MockNode{"i-first": first, "i-second": second} {
		n.EXPECT().GetNodeInstanceID().Return(id).AnyTimes()
		n.EXPECT().IsManaged().Return(true).AnyTimes()
	}
	mock := NewMock(ctrl, map[string]node.Node{nodeName: first})
	var logged []string
	mock.Manager.Log = funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	mock.MockWorker.EXPECT().SubmitJob(gomock.Any()).Times(2)
	require.NoError(t, mock.Manager.DeleteNode(nodeName))
	mock.Manager.dataStore[nodeName] = second
	require.NoError(t, mock.Manager.DeleteNode(nodeName))
	mock.Manager.dataStore[nodeName] = current

	mock.MockK8sAPI.EXPECT().GetNode(nodeName).Return(v1Node, nil)
	mock.MockK8sAPI.EXPECT().BroadcastEvent(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	gomock.InOrder(
		first.EXPECT().DeleteResources(mock.MockResourceManager).Return(errors.New("cleanup failed")),
		second.EXPECT().DeleteResources(mock.MockResourceManager).Return(nil),
		current.EXPECT().InitResources(mock.MockResourceManager).Return(nil),
		current.EXPECT().UpdateResources(mock.MockResourceManager).Return(nil),
	)
	for _, job := range []AsyncOperationJob{
		{op: Init, node: current, nodeName: nodeName},
		{op: Delete, node: first, nodeName: nodeName},
		{op: Delete, node: second, nodeName: nodeName},
	} {
		_, err := mock.Manager.performAsyncOperation(job)
		require.NoError(t, err)
	}
	require.Contains(t, strings.Join(logged, "\n"), "cleanup failed")
}
