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

package prefix

import (
	"runtime"
	"testing"

	mock_ec2 "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2"
	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	mock_condition "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/condition"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_pod "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s/pod"
	mock_pool "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/pool"
	mock_eni "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/provider/ip/eni"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
)

// The same instance registers again while a job of its earlier pool unassigns a prefix. The new pool must not
// read the instance from EC2 before that job has finished, or it would offer a prefix that is gone.
func TestInitResourceWaitsForJobsOfTheEarlierPool(t *testing.T) {
	for name, deleteFirst := range map[string]bool{"Delete first": true, "Init first": false} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ec2API := mock_api.NewMockEC2APIHelper(ctrl)
			k8sAPI := mock_k8s.NewMockK8sWrapper(ctrl)
			pods := mock_pod.NewMockPodClientAPIWrapper(ctrl)
			conditions := mock_condition.NewMockConditions(ctrl)
			queue := mock_worker.NewMockWorker(ctrl)
			p := NewIPv4PrefixProvider(logr.Discard(), api.Wrapper{EC2API: ec2API, K8sAPI: k8sAPI, PodAPI: pods}, queue,
				config.ResourceConfig{}, conditions).(*ipv4PrefixProvider)
			conditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(true)
			k8sAPI.EXPECT().GetConfigMap(gomock.Any(), gomock.Any()).Return(&v1.ConfigMap{}, nil)
			pods.EXPECT().GetRunningPodsOnNode(nodeName).Return(nil, nil)
			queue.EXPECT().SubmitJob(gomock.Any()).AnyTimes()
			register := func() *mock_ec2.MockEC2Instance {
				instance := mock_ec2.NewMockEC2Instance(ctrl)
				instance.EXPECT().Name().Return(nodeName).AnyTimes()
				instance.EXPECT().InstanceID().Return("i-same").AnyTimes()
				instance.EXPECT().Type().Return("t3.medium").AnyTimes()
				instance.EXPECT().Os().Return(config.OSWindows).AnyTimes()
				instance.EXPECT().SubnetMask().Return("24").AnyTimes()
				return instance
			}
			earlier, current := register(), register()

			earlierPool, earlierENIs := mock_pool.NewMockPool(ctrl), mock_eni.NewMockENIManager(ctrl)
			p.putInstanceProviderAndPool(nodeName, earlier, earlierPool, earlierENIs, nodeCapacity, true)
			earlierEntry, _ := p.getInstanceProviderAndPool(nodeName)
			unassigning, finish, read := make(chan struct{}), make(chan struct{}), make(chan struct{})
			eni := ec2types.InstanceNetworkInterface{
				NetworkInterfaceId: aws.String("eni"), PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{},
				Ipv4Prefixes: []ec2types.InstanceIpv4Prefix{{Ipv4Prefix: aws.String("10.0.0.16/28")}},
			}
			earlierENIs.EXPECT().DeleteIPV4Resource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Do(func(_, _, _, _ interface{}) {
					close(unassigning)
					<-finish
					eni = ec2types.InstanceNetworkInterface{
						NetworkInterfaceId: aws.String("eni"), PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{},
					}
				}).Return(nil, nil)
			earlierPool.EXPECT().UpdatePool(gomock.Any(), true, true).Return(false)
			ec2API.EXPECT().GetInstanceNetworkInterface(aws.String("i-same")).
				DoAndReturn(func(*string) ([]ec2types.InstanceNetworkInterface, error) {
					defer close(read)
					return []ec2types.InstanceNetworkInterface{eni}, nil
				})

			go func() {
				_, _ = p.ProcessAsyncJob(&worker.WarmPoolJob{
					Pool: earlierPool, Operations: worker.OperationDeleted, NodeName: nodeName,
				})
			}()
			<-unassigning
			registered := make(chan error)
			go func() {
				if deleteFirst {
					_ = p.DeInitResource(earlier)
				}
				err := p.InitResource(current)
				if !deleteFirst {
					_ = p.DeInitResource(earlier)
				}
				registered <- err
			}()
			// TryRLock fails once the retirement waits for the running job.
			for waiting := false; !waiting && !isClosed(read); runtime.Gosched() {
				if waiting = !earlierEntry.jobs.TryRLock(); !waiting {
					earlierEntry.jobs.RUnlock()
				}
			}
			require.False(t, isClosed(read), "the new registration read EC2 while the earlier pool still changed it")
			close(finish)
			require.NoError(t, <-registered)

			entry, found := p.getInstanceProviderAndPool(nodeName)
			require.True(t, found)
			require.True(t, entry.instance == current, "the earlier registration's pool is still cached")
			require.Empty(t, entry.resourcePool.Introspect().WarmResources)
		})
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
