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

package ip_test

import (
	"errors"
	"fmt"
	"strconv"
	"testing"

	mock_ec2 "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2"
	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	mock_condition "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/condition"
	mock_k8s "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s"
	mock_pod "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s/pod"
	mock_worker "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/worker"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/pool"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/ip"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/prefix"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/worker"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestWindowsPoolReplacement(t *testing.T) {
	for _, tc := range []struct {
		resourceType config.ResourceType
		resource     string
		replacement  string
	}{
		{config.ResourceTypeIPv4Address, "10.0.0.2", "b"},
		{config.ResourceTypeIPv4Prefix, "10.0.0.16/28", "b"},
		// The same instance registers again.
		{config.ResourceTypeIPv4Address, "10.0.0.2", "a"},
		{config.ResourceTypeIPv4Prefix, "10.0.0.16/28", "a"},
	} {
		t.Run(string(tc.resourceType)+" replaced by "+tc.replacement, func(t *testing.T) {
			m := gomock.NewController(t)
			ec2 := mock_api.NewMockEC2APIHelper(m)
			k8s := mock_k8s.NewMockK8sWrapper(m)
			pods := mock_pod.NewMockPodClientAPIWrapper(m)
			conditions := mock_condition.NewMockConditions(m)
			queue := mock_worker.NewMockWorker(m)
			pd := tc.resourceType == config.ResourceTypeIPv4Prefix
			newProvider := ip.NewIPv4Provider
			if pd {
				newProvider = prefix.NewIPv4PrefixProvider
			}
			p := newProvider(logr.Discard(), api.Wrapper{EC2API: ec2, K8sAPI: k8s, PodAPI: pods}, queue, config.ResourceConfig{}, conditions)
			conditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(pd).Times(2)
			pods.EXPECT().GetRunningPodsOnNode("node").Return(nil, nil).Times(2)
			k8s.EXPECT().GetConfigMap(gomock.Any(), gomock.Any()).Return(&v1.ConfigMap{Data: map[string]string{
				config.EnableWindowsPrefixDelegationKey: strconv.FormatBool(pd),
				config.WarmIPTarget:                     "1",
			}}, nil).Times(2)

			jobs := map[worker.Operations]*worker.WarmPoolJob{}
			queue.EXPECT().SubmitJob(gomock.Any()).Do(func(item interface{}) {
				job := item.(*worker.WarmPoolJob)
				jobs[job.Operations] = job
			}).Times(5)
			initNode := func(id string) *mock_ec2.MockEC2Instance {
				instance := mock_ec2.NewMockEC2Instance(m)
				instance.EXPECT().Name().Return("node").AnyTimes()
				instance.EXPECT().InstanceID().Return(id).AnyTimes()
				instance.EXPECT().Type().Return("t3.medium").AnyTimes()
				instance.EXPECT().Os().Return(config.OSWindows).AnyTimes()
				instance.EXPECT().SubnetMask().Return("24").AnyTimes()
				instance.EXPECT().PrimaryNetworkInterfaceID().Return("eni-" + id).AnyTimes()
				ec2.EXPECT().GetInstanceNetworkInterface(&id).Return([]ec2types.InstanceNetworkInterface{{
					NetworkInterfaceId: aws.String("eni-" + id), PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{},
				}}, nil)
				require.NoError(t, p.InitResource(instance))
				return instance
			}
			run := func(job *worker.WarmPoolJob) ctrl.Result {
				t.Helper()
				require.NotNil(t, job)
				result, err := p.ProcessAsyncJob(job)
				require.NoError(t, err)
				return result
			}

			old := initNode("a")
			a, _ := p.GetPool("node")
			refill, sweep := jobs[worker.OperationCreate], jobs[worker.OperationProcessDeleteQueue]
			require.True(t, run(sweep).Requeue)
			stale := jobsAfterFailedRefillAndDrain(t, a, refill, tc.resource)

			current := initNode(tc.replacement)
			b, _ := p.GetPool("node")
			ec2.EXPECT().AssignIPv4ResourcesAndWaitTillReady("eni-"+tc.replacement, tc.resourceType, 1).Return([]string{tc.resource}, nil)
			run(jobs[worker.OperationCreate])
			require.Len(t, b.Introspect().WarmResources, 1)
			require.Equal(t, config.CoolDownPeriod, run(jobs[worker.OperationProcessDeleteQueue]).RequeueAfter)

			for _, job := range append(stale, sweep) {
				require.Equal(t, ctrl.Result{}, run(job))
			}
			require.NoError(t, p.UpdateResourceCapacity(old))
			require.NoError(t, p.DeInitResource(old))
			active, found := p.GetPool("node")
			require.True(t, found, "old teardown removed the replacement pool")
			require.Same(t, b, active)

			ec2.EXPECT().UnassignIPv4Resources("eni-"+tc.replacement, tc.resourceType, []string{tc.resource}).Return(errors.New("retry"))
			run(b.SetToDraining())
			ec2.EXPECT().GetInstanceNetworkInterface(&tc.replacement).Return(nil, nil)
			run(jobs[worker.OperationReSyncPool])
			require.Empty(t, b.Introspect().WarmResources)
			require.NoError(t, p.DeInitResource(current))
			_, found = p.GetPool("node")
			require.False(t, found)
		})
	}
}

func jobsAfterFailedRefillAndDrain(t *testing.T, p pool.Pool, refill *worker.WarmPoolJob, resource string) []*worker.WarmPoolJob {
	t.Helper()
	p.UpdatePool(refill, false, true)
	resync := p.ReconcilePool()
	p.ReSync([]string{resource})
	remove := p.SetToDraining()
	require.Equal(t, worker.OperationReSyncPool, resync.Operations)
	require.Equal(t, worker.OperationDeleted, remove.Operations)
	return []*worker.WarmPoolJob{refill, remove, resync}
}

// The informer can still miss the address that the earlier registration of the instance just wrote to a pod.
func TestInitResourceReadsMissingAddressAnnotations(t *testing.T) {
	requesting := func(name string) v1.Pod {
		return v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("uid-" + name)},
			Spec: v1.PodSpec{Containers: []v1.Container{{Resources: v1.ResourceRequirements{
				Requests: v1.ResourceList{config.ResourceNameIPAddress: resource.MustParse("1")},
			}}}},
		}
	}
	annotated := func(pod v1.Pod, address string) *v1.Pod {
		pod.Annotations = map[string]string{config.ResourceNameIPAddress: address}
		return &pod
	}
	notFound := apierrors.NewNotFound(v1.Resource("pods"), "")
	for _, pd := range []bool{false, true} {
		newProvider, eni, address := ip.NewIPv4Provider, ec2types.InstanceNetworkInterface{
			NetworkInterfaceId: aws.String("eni"),
			PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{{Primary: aws.Bool(false), PrivateIpAddress: aws.String("10.0.0.17")}},
		}, "10.0.0.17/24"
		if pd {
			newProvider, eni, address = prefix.NewIPv4PrefixProvider, ec2types.InstanceNetworkInterface{
				NetworkInterfaceId: aws.String("eni"),
				PrivateIpAddresses: []ec2types.InstancePrivateIpAddress{},
				Ipv4Prefixes:       []ec2types.InstanceIpv4Prefix{{Ipv4Prefix: aws.String("10.0.0.16/28")}},
			}, "10.0.0.17/32"
		}
		recreated := annotated(requesting("lagging"), address)
		recreated.UID = "uid-recreated"
		for name, tc := range map[string]struct {
			cached  v1.Pod
			live    *v1.Pod // nil if the pod must not be read
			liveErr error
			used    bool
		}{
			"cache lags":         {cached: requesting("lagging"), live: annotated(requesting("lagging"), address), used: true},
			"cache is current":   {cached: *annotated(requesting("current"), address), used: true},
			"no address needed":  {cached: v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "host-network"}}},
			"pod is recreated":   {cached: requesting("lagging"), live: recreated},
			"pod is gone":        {cached: requesting("lagging"), live: &v1.Pod{}, liveErr: notFound},
			"API server is down": {cached: requesting("lagging"), live: &v1.Pod{}, liveErr: errors.New("timeout")},
		} {
			t.Run(fmt.Sprintf("%s, prefix delegation %t", name, pd), func(t *testing.T) {
				m := gomock.NewController(t)
				ec2, k8s := mock_api.NewMockEC2APIHelper(m), mock_k8s.NewMockK8sWrapper(m)
				pods, conditions := mock_pod.NewMockPodClientAPIWrapper(m), mock_condition.NewMockConditions(m)
				queue, instance := mock_worker.NewMockWorker(m), mock_ec2.NewMockEC2Instance(m)
				p := newProvider(logr.Discard(), api.Wrapper{EC2API: ec2, K8sAPI: k8s, PodAPI: pods}, queue, config.ResourceConfig{}, conditions)
				conditions.EXPECT().IsWindowsPrefixDelegationEnabled().Return(pd).AnyTimes()
				k8s.EXPECT().GetConfigMap(gomock.Any(), gomock.Any()).Return(&v1.ConfigMap{}, nil).AnyTimes()
				queue.EXPECT().SubmitJob(gomock.Any()).AnyTimes()
				instance.EXPECT().Name().Return("node").AnyTimes()
				instance.EXPECT().InstanceID().Return("i-same").AnyTimes()
				instance.EXPECT().Type().Return("t3.medium").AnyTimes()
				instance.EXPECT().Os().Return(config.OSWindows).AnyTimes()
				instance.EXPECT().SubnetMask().Return("24").AnyTimes()
				ec2.EXPECT().GetInstanceNetworkInterface(gomock.Any()).Return([]ec2types.InstanceNetworkInterface{eni}, nil)
				pods.EXPECT().GetRunningPodsOnNode("node").Return([]v1.Pod{tc.cached}, nil)
				if tc.live != nil {
					pods.EXPECT().GetPodFromAPIServer(gomock.Any(), tc.cached.Namespace, tc.cached.Name).Return(tc.live, tc.liveErr)
				}

				err := p.InitResource(instance)
				if tc.liveErr != nil && !apierrors.IsNotFound(tc.liveErr) {
					require.ErrorIs(t, err, tc.liveErr, "the address could be given out twice")
					return
				}
				require.NoError(t, err)
				pool, _ := p.GetPool("node")
				_, used := pool.GetAssignedResource(string(tc.cached.UID))
				require.Equal(t, tc.used, used)
			})
		}
	}
}
