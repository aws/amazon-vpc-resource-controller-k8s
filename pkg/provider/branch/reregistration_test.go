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
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/ec2"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/k8s/pod"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/cooldown"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/provider/branch/trunk"

	mock_pod "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/k8s/pod"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const sameInstance = "i-same"

// reRegistration is a survivor with an EC2 in memory that knows branch ENIs, their VLAN on the trunk and their subnet.
// at pauses the first call that reaches the named step.
type reRegistration struct {
	*survivor
	mu            sync.Mutex
	enis          map[string]int // VLAN, 0 while not associated
	subnets       map[string]string
	disassociated map[string]int
	created       int
	step          string
	hit           chan struct{}
	resume        chan struct{}
	patch         func(commit func() error) error
	nics          []string
}

func newReRegistration(t *testing.T) *reRegistration {
	r := &reRegistration{
		survivor: newSurvivor(t), enis: map[string]int{}, subnets: map[string]string{}, disassociated: map[string]int{},
		hit: make(chan struct{}), resume: make(chan struct{}), nics: []string{"trunk"},
	}
	initCooldown(t)

	pods := []client.Object{}
	for _, name := range []string{"pod", "second"} {
		p := r.pod()
		p.Name, p.UID, p.ResourceVersion = name, "uid", ""
		if name == "second" {
			p.UID = "uid2"
		}
		delete(p.Annotations, config.ResourceNamePodENI)
		p.Status.Phase = v1.PodPending
		pods = append(pods, p)
	}
	base := fake.NewClientBuilder().WithObjects(pods...).Build()
	r.live = interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		commit := func() error { return c.Patch(ctx, o, p, opts...) }
		r.at("before-patch")
		if r.patch != nil {
			return r.patch(commit)
		}
		err := commit()
		r.at("after-patch")
		return err
	}})
	set := k8sfake.NewSimpleClientset()
	set.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		got, name := &v1.Pod{}, a.(k8stesting.GetAction).GetName()
		r.at("read " + name)
		err := r.live.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, got)
		return true, got, err
	})
	r.provider.apiWrapper.PodAPI = pod.NewPodAPIWrapper(r.informer, r.live, set.CoreV1())
	r.events()

	e := r.ec2API
	e.EXPECT().CreateNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_, subnet *string, _ []string, _ []ec2types.Tag, _, _, _ any) (*ec2types.NetworkInterface, error) {
			r.at("create")
			r.mu.Lock()
			defer r.mu.Unlock()
			r.created++
			id := fmt.Sprintf("eni-b%d", r.created)
			r.enis[id], r.subnets[id] = 0, aws.ToString(subnet)
			return &ec2types.NetworkInterface{NetworkInterfaceId: aws.String(id), MacAddress: aws.String("m"), PrivateIpAddress: aws.String("10.0.0.7")}, nil
		}).AnyTimes()
	e.EXPECT().AssociateBranchToTrunk(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_, id *string, vlan int) (*awsec2.AssociateTrunkInterfaceOutput, error) {
			r.at("before-associate")
			r.mu.Lock()
			for other, used := range r.enis {
				if used == vlan {
					r.mu.Unlock()
					return nil, fmt.Errorf("VLAN %d is used by %s", vlan, other)
				}
			}
			r.enis[*id] = vlan
			r.mu.Unlock()
			r.at("after-associate")
			return &awsec2.AssociateTrunkInterfaceOutput{InterfaceAssociation: &ec2types.TrunkInterfaceAssociation{AssociationId: aws.String("assoc-" + *id)}}, nil
		}).AnyTimes()
	e.EXPECT().GetBranchNetworkInterface(gomock.Any()).DoAndReturn(func(*string) (out []*ec2types.NetworkInterface, _ error) {
		r.mu.Lock()
		for id, vlan := range r.enis {
			if vlan != 0 {
				out = append(out, branchTaggedWithVLAN(id, vlan))
			}
		}
		r.mu.Unlock()
		r.at("inventory")
		return out, nil
	}).AnyTimes()
	e.EXPECT().DisassociateTrunkInterface(gomock.Any()).DoAndReturn(func(id *string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.disassociated[*id]++
		return nil
	}).AnyTimes()
	e.EXPECT().DeleteNetworkInterface(gomock.Any()).DoAndReturn(func(id *string) error {
		r.at("delete")
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.enis, *id)
		return nil
	}).AnyTimes()
	return r
}

func (r *reRegistration) at(step string) {
	r.mu.Lock()
	pause := r.step == step
	if pause {
		r.step = ""
	}
	r.mu.Unlock()
	if pause {
		close(r.hit)
		<-r.resume
	}
}

func (r *reRegistration) get(name string) *v1.Pod {
	p := &v1.Pod{}
	require.NoError(r, r.live.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, p))
	return p
}

func (r *reRegistration) events() {
	for _, name := range []string{"pod", "second"} {
		require.NoError(r, r.informer.Update((&pod.PodConverter{}).StripDownPod(r.get(name))))
	}
}

func (r *reRegistration) interfaces(trunkStatus ec2types.AttachmentStatus) []ec2types.InstanceNetworkInterface {
	nics := []ec2types.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("eni-primary"), InterfaceType: aws.String("interface"),
		PrivateIpAddress: aws.String("10.0.0.5"), Groups: []ec2types.GroupIdentifier{{GroupId: aws.String("sg-primary")}},
		Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int32(0), Status: "attached"},
	}}
	for _, nic := range r.nics {
		nics = append(nics, ec2types.InstanceNetworkInterface{
			NetworkInterfaceId: aws.String(nic), InterfaceType: aws.String("trunk"),
			Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int32(1), Status: trunkStatus},
		})
	}
	return nics
}

// expectDetails lets EC2 describe the instance once
func (r *reRegistration) expectDetails(id string) {
	r.expectDescription(id, r.interfaces("attached"))
}

func (r *reRegistration) expectDescription(id string, nics []ec2types.InstanceNetworkInterface) {
	r.ec2API.EXPECT().GetInstanceDetails(aws.String(id)).Return(&ec2types.Instance{
		SubnetId: aws.String("subnet"), InstanceType: "m5.large", PrivateIpAddress: aws.String("10.0.0.5"), NetworkInterfaces: nics,
	}, nil)
}

func (r *reRegistration) newInstance(id, subnet string) ec2.EC2Instance {
	r.expectDetails(id)
	i := ec2.NewEC2Instance(NodeName, id, config.OSLinux, logr.Discard())
	if subnet != "" {
		i.SetNewCustomNetworkingSpec(subnet, []string{"sg"})
	}
	require.NoError(r, i.LoadDetails(r.ec2API))
	return i
}

func (r *reRegistration) init(i ec2.EC2Instance) {
	r.current = branchEligibleNode(NodeName, i.InstanceID())
	require.NoError(r, r.provider.InitResource(i))
}

// create runs the create job like the worker: again after an error or a requeue, each time with a current informer.
func (r *reRegistration) create(name string) {
	for range 6 {
		result, err := r.provider.CreateAndAnnotateResources("default", name, 1)
		if err == nil && !result.Requeue {
			return
		}
		r.events()
	}
}

func (r *reRegistration) sweep() {
	r.events()
	time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
	_, err := r.provider.ProcessDeleteQueue(NodeName, sameInstance)
	require.NoError(r, err)
}

func (r *reRegistration) snapshot() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	for id, vlan := range r.enis {
		out[id] = vlan
	}
	return out
}

// check runs the rest of the pod's life and looks at EC2 after each step.
func (r *reRegistration) check(delayed bool) {
	r.sweep()
	if delayed {
		for _, job := range r.delayed {
			_, err := r.provider.ProcessAsyncJob(job)
			require.NoError(r, err)
		}
	}
	r.sweep()
	enis := r.snapshot()
	annotation := r.get("pod").Annotations[config.ResourceNamePodENI]
	require.NotEmpty(r, annotation, "the pod has no branch ENI")
	require.Len(r, enis, 1, "EC2 has the pod's branch ENI and no other")
	for id, vlan := range enis {
		require.Contains(r, annotation, id, "the pod's branch ENI was deleted")
		require.NotZero(r, vlan)
	}
	current, ok := r.provider.getTrunkFromCache(NodeName)
	require.True(r, ok, "the delayed cleanup removed the trunk")
	require.Contains(r, current.Introspect().PodToBranchENI, "uid", "nothing tracks the pod's branch ENI")

	r.create("second")
	r.sweep()
	require.Len(r, r.snapshot(), 2, "the next pod gets its own VLAN")
	require.NotEmpty(r, r.get("second").Annotations[config.ResourceNamePodENI])

	gone := r.get("pod")
	require.NoError(r, r.informer.Delete((&pod.PodConverter{}).StripDownPod(gone)))
	_, err := r.provider.DeleteBranchUsedByPods(NodeName, "uid")
	require.NoError(r, err)
	time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
	_, err = r.provider.ProcessDeleteQueue(NodeName, sameInstance)
	require.NoError(r, err)
	require.Len(r, r.snapshot(), 1, "the branch ENI of the deleted pod is released")
	for id := range enis {
		require.Equal(r, 1, r.disassociated["assoc-"+id])
	}
}

// The create job stops at a step, the same instance registers again completely, and the job goes on.
func TestReRegistration_CreateJobAcrossReRegistration(t *testing.T) {
	for _, step := range []string{"create", "before-associate", "after-associate", "before-patch", "after-patch"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newReRegistration(t)
				first := r.newInstance(sameInstance, "")
				r.init(first)
				r.step = step
				done := make(chan struct{})
				go func() { r.create("pod"); close(done) }()
				<-r.hit
				require.NoError(t, r.provider.DeInitResource(first))
				r.init(r.newInstance(sameInstance, "")) // the informer still shows the pod without annotation
				close(r.resume)
				<-done
				r.check(true)
			})
		})
	}
}

// The create job of the old instance has passed its last trunk check when another instance gets the node name.
func TestPodWriteOfTheOldInstanceEndsBeforeTheNewTrunk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		r.step = "before-patch"
		written := make(chan error, 1)
		go func() {
			_, err := r.provider.CreateAndAnnotateResources("default", "pod", 1)
			written <- err
		}()
		<-r.hit
		require.NoError(t, r.provider.DeInitResource(first))

		r.nics = nil
		second := r.newInstance("i-other", "")
		r.current = branchEligibleNode(NodeName, "i-other")
		require.ErrorIs(t, r.provider.InitResource(second), provider.ErrInitLater)
		close(r.resume)
		require.NoError(t, <-written)
		require.Empty(t, r.provider.podWrites)
		r.ec2API.EXPECT().CreateAndAttachNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String("trunk-new")}, nil)
		require.NoError(t, r.provider.InitResource(second))
		require.NotContains(t, r.get("pod").Annotations, config.ResourceNamePodENI, "the pod kept the branch ENI of the old instance")

		delete(r.enis, "eni-b1") // it is on the old trunk, so its VLAN is free on the new one
		r.events()
		r.create("pod")
		require.Contains(t, r.get("pod").Annotations[config.ResourceNamePodENI], "eni-b2")
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.Equal(t, "trunk-new", current.TrunkENIID())
		require.Equal(t, "eni-b2", current.Introspect().PodToBranchENI["uid"][0].ID)
	})
}

// Init has read the branch ENIs but not published the trunk while the whole job runs.
func TestReRegistration_CreateJobInsideInit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		require.NoError(t, r.provider.DeInitResource(first))
		second := r.newInstance(sameInstance, "")
		r.step = "inventory"
		done := make(chan struct{})
		go func() { r.init(second); close(done) }()
		select {
		case <-r.hit:
		case <-done:
		}
		r.create("pod")
		close(r.resume)
		<-done
		r.check(true)
	})
}

func TestReRegistration_AnnotationWriteFails(t *testing.T) {
	for name, committed := range map[string]bool{"not written": false, "written, result lost": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newReRegistration(t)
				first := r.newInstance(sameInstance, "")
				r.init(first)
				r.patch = func(commit func() error) error {
					r.patch = nil
					require.NoError(t, r.provider.DeInitResource(first))
					r.init(r.newInstance(sameInstance, ""))
					if committed {
						require.NoError(t, commit())
					}
					return errors.New("connection lost")
				}
				r.create("pod")
				r.check(true)
			})
		})
	}
}

// An API server that is interrupted can lose the answer to the write and keep the informer behind for longer than the
// cooldown.
func TestReRegistration_AnnotationWrittenWithAnErrorAndALaggingInformer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		r.init(r.newInstance(sameInstance, ""))
		r.patch = func(commit func() error) error {
			r.patch = nil
			require.NoError(t, commit())
			return errors.New("connection lost")
		}
		_, err := r.provider.CreateAndAnnotateResources("default", "pod", 1)
		require.Error(t, err)
		time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
		_, err = r.provider.ProcessDeleteQueue(NodeName, sameInstance)
		require.NoError(t, err)
		require.Len(t, r.snapshot(), 1, "the pod's branch ENI was deleted")
		r.check(false)
	})
}

// The pod reconciler takes the absent Node for a deleted one and queues the ENI of a running pod.
func TestReRegistration_PodEventWhileTheNodeIsAbsent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		r.create("pod")
		r.events()
		require.NoError(t, r.provider.DeInitResource(first))
		_, err := r.provider.DeleteBranchUsedByPods(NodeName, "uid")
		require.NoError(t, err)
		r.init(r.newInstance(sameInstance, ""))
		r.check(true)
	})
}

// The new leader has the branch ENI in its delete queue when the annotation of the old leader arrives.
func TestReRegistration_LeaderChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		r.init(r.newInstance(sameInstance, ""))
		r.step = "before-patch"
		done := make(chan struct{})
		go func() { _, _ = r.provider.CreateAndAnnotateResources("default", "pod", 1); close(done) }()
		<-r.hit
		old := r.provider
		r.provider = &branchENIProvider{log: old.log, workerPool: old.workerPool, ctx: old.ctx, apiWrapper: old.apiWrapper,
			trunksByInstance: map[string]trunkRegistration{}, trunksByNode: map[string][]trunk.TrunkENI{}, podWrites: make(map[string]int)}
		r.init(r.newInstance(sameInstance, ""))
		close(r.resume)
		<-done
		r.check(false)
	})
}

func TestReRegistration_NewENIConfigIsUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "subnet-a")
		r.init(first)
		r.create("pod")
		r.events()
		require.NoError(t, r.provider.DeInitResource(first))
		r.init(r.newInstance(sameInstance, "subnet-b"))
		r.create("second")
		require.Equal(t, map[string]string{"eni-b1": "subnet-a", "eni-b2": "subnet-b"}, r.subnets)
	})
}

// A job that started before the new ENIConfig must not write the new subnet's CIDR for an ENI in the old subnet.
func TestReRegistration_CreateJobUsesOneENIConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "subnet-a")
		r.init(first)
		r.step = "create"
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.create("pod")
		}()
		<-r.hit
		require.NoError(t, r.provider.DeInitResource(first))
		r.init(r.newInstance(sameInstance, "subnet-b"))
		close(r.resume)
		<-done
		require.Equal(t, map[string]string{"eni-b1": "subnet-a"}, r.subnets)
		require.Contains(t, r.get("pod").Annotations[config.ResourceNamePodENI], `"subnetCidr":"10.0.0.0/24"`)
	})
}

func TestReRegistration_OtherInstanceInheritsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		r.create("pod")
		require.NoError(t, r.provider.DeInitResource(first))
		r.events()
		old, _ := r.provider.getTrunkFromCache(NodeName)
		r.nics = []string{"trunk-b"}
		for id := range r.snapshot() {
			delete(r.enis, id)
		}
		r.init(r.newInstance("i-other", ""))
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.NotSame(t, old, current)
		require.Equal(t, "trunk-b", current.Introspect().TrunkENIID)
		require.Empty(t, current.Introspect().PodToBranchENI)
	})
}

func TestReRegistration_DetachedTrunkIsNotContinued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		require.NoError(t, r.provider.DeInitResource(first))
		r.nics = []string{"trunk-2"}
		r.ec2API.EXPECT().GetInstanceNetworkInterface(gomock.Any()).Return([]ec2types.InstanceNetworkInterface{{NetworkInterfaceId: aws.String("trunk-2"),
			InterfaceType: aws.String("trunk"), Attachment: &ec2types.InstanceNetworkInterfaceAttachment{Status: "attached"}}}, nil).AnyTimes()
		r.init(r.newInstance(sameInstance, ""))
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.Equal(t, "trunk-2", current.Introspect().TrunkENIID)
	})
}

func (r *reRegistration) restoredInstance() ec2.EC2Instance {
	i := r.newInstance(sameInstance, "")
	state := i.BuildNodeNetworkState()
	restored := ec2.NewEC2Instance(NodeName, sameInstance, config.OSLinux, logr.Discard())
	require.NoError(r, restored.LoadFromNodeNetworkState(state, "trunk"))
	return restored
}

// The new registration comes from a checkpoint, which has no security groups, and the trunk needs no preparation.
func TestReRegistration_PreparedTrunkGetsAFullInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		r.create("pod")
		require.NoError(t, r.provider.DeInitResource(first))
		second := r.restoredInstance()
		r.expectDetails(sameInstance)
		r.init(second)
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.False(t, current.NeedsPreparation())
		require.Equal(t, []string{"sg-primary"}, second.CurrentInstanceSecurityGroups())
		r.check(true)
	})
}

func TestReRegistration_UnpreparedTrunkIsPreparedWithTheNewInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.restoredInstance()
		r.init(first)
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.True(t, current.NeedsPreparation())
		require.NoError(t, r.provider.DeInitResource(first))
		second := r.newInstance(sameInstance, "")
		r.expectDetails(sameInstance)
		r.init(second)
		r.create("pod")
		r.check(true)
	})
}

// Reusing the trunk without a confirmed attachment would send branch ENIs to a trunk that is gone, or without the node's
// security groups.
func TestReRegistration_InstanceDescribedWithoutInterfaces(t *testing.T) {
	for name, fromCheckpoint := range map[string]bool{"loaded": false, "checkpoint": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newReRegistration(t)
				first := r.newInstance(sameInstance, "")
				r.init(first)
				r.create("pod")
				require.NoError(t, r.provider.DeInitResource(first))
				second := ec2.NewEC2Instance(NodeName, sameInstance, config.OSLinux, logr.Discard())
				if fromCheckpoint {
					second = r.restoredInstance()
				}
				r.expectDescription(sameInstance, nil)
				if !fromCheckpoint {
					require.NoError(t, second.LoadDetails(r.ec2API))
				}
				require.Error(t, r.provider.InitResource(second))
				r.init(r.newInstance(sameInstance, ""))
				r.check(true)
			})
		})
	}
}

func TestReRegistration_DetachingTrunkIsNotContinued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		require.NoError(t, r.provider.DeInitResource(first))
		detaching := r.interfaces("detaching")
		r.expectDescription(sameInstance, detaching)
		r.ec2API.EXPECT().GetInstanceNetworkInterface(gomock.Any()).Return(detaching, nil).AnyTimes()
		r.ec2API.EXPECT().WaitForNetworkInterfaceStatusChange(aws.String("trunk"), "attached").
			Return(errors.New("detached")).AnyTimes()
		second := ec2.NewEC2Instance(NodeName, sameInstance, config.OSLinux, logr.Discard())
		require.NoError(t, second.LoadDetails(r.ec2API))
		require.Error(t, r.provider.InitResource(second))
	})
}

// EC2 can still report a new trunk as attaching. Another trunk object would not know the ENIs of running create jobs.
func TestReRegistration_AttachingTrunkIsContinued(t *testing.T) {
	r := newReRegistration(t)
	first := r.newInstance(sameInstance, "")
	r.init(first)
	before, _ := r.provider.getRegisteredTrunk(NodeName, sameInstance)
	require.NoError(t, r.provider.DeInitResource(first))
	r.expectDescription(sameInstance, r.interfaces("attaching"))
	r.ec2API.EXPECT().GetInstanceNetworkInterface(gomock.Any()).Return(r.interfaces("attached"), nil).AnyTimes()
	second := ec2.NewEC2Instance(NodeName, sameInstance, config.OSLinux, logr.Discard())
	require.NoError(t, second.LoadDetails(r.ec2API))
	require.NoError(t, r.provider.InitResource(second))
	after, _ := r.provider.getRegisteredTrunk(NodeName, sameInstance)
	require.Same(t, before, after)
}

// A trunk that is not prepared yet is gone, so its pods need new branch ENIs before another trunk is created.
func TestReRegistration_UnpreparedTrunkIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		p := r.get("pod")
		p.Annotations[config.ResourceNamePodENI] = oldENIAnnotation
		require.NoError(t, r.live.Update(t.Context(), p))
		r.events()
		first := r.restoredInstance()
		r.init(first)
		require.NoError(t, r.provider.DeInitResource(first))
		r.nics = nil
		second := r.newInstance(sameInstance, "")
		r.ec2API.EXPECT().GetInstanceNetworkInterface(gomock.Any()).Return(r.interfaces(""), nil).AnyTimes()
		r.ec2API.EXPECT().CreateAndAttachNetworkInterface(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&ec2types.NetworkInterface{NetworkInterfaceId: aws.String("trunk-new")}, nil).AnyTimes()
		r.init(second)
		require.NotContains(t, r.get("pod").Annotations, config.ResourceNamePodENI)
		current, _ := r.provider.getTrunkFromCache(NodeName)
		require.Equal(t, "trunk-new", current.TrunkENIID())
	})
}

// Two delete windows overlap, and only the cleanup of the last registration removes the trunk.
func TestReRegistration_SeveralInsideOneDeleteWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		for range 3 {
			instance := r.newInstance(sameInstance, "")
			r.init(instance)
			require.NoError(t, r.provider.DeInitResource(instance))
		}
		require.Len(t, r.delayed, 3)
		for i, job := range r.delayed {
			_, err := r.provider.ProcessAsyncJob(job)
			require.NoError(t, err)
			_, registered := r.provider.getRegisteredTrunk(NodeName, sameInstance)
			require.Equal(t, i < 2, registered)
		}
	})
}

// startSweep runs a sweep until it reaches the step. The returned function lets it finish.
func (r *reRegistration) startSweep(step string) func() {
	r.step = step
	done := make(chan error)
	go func() {
		_, err := r.provider.ProcessDeleteQueue(NodeName, sameInstance)
		done <- err
	}()
	<-r.hit
	return func() {
		close(r.resume)
		require.NoError(r, <-done)
	}
}

// release delivers the pod event that queues the branch ENIs of the pod.
func (r *reRegistration) release(uid string) {
	_, err := r.provider.DeleteBranchUsedByPods(NodeName, uid)
	require.NoError(r, err)
}

// The deletions of a sweep can take longer than the cooldown, and the sweep did not check the pods for a later entry.
func TestReRegistration_SweepLeavesLaterEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		r.init(r.newInstance(sameInstance, ""))
		r.create("pod")
		r.create("second")
		p := r.get("second")
		p.Status.Phase = v1.PodSucceeded
		require.NoError(t, r.live.Status().Update(t.Context(), p))
		r.events()
		r.release("uid2")
		time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
		finish := r.startSweep("delete")
		r.release("uid")
		time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
		finish()
		require.Contains(t, r.snapshot(), "eni-b1", "the pod's branch ENI was deleted")
		require.Len(t, r.snapshot(), 1)
	})
}

// The sweep has listed the pod as running when the pod completes, which must not give the ENI back to the pod.
func TestReRegistration_PodCompletesDuringSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		r.init(r.newInstance(sameInstance, ""))
		r.create("pod")
		r.events()
		r.patch = func(func() error) error { return errors.New("rejected") }
		_, err := r.provider.CreateAndAnnotateResources("default", "second", 1)
		require.Error(t, err)
		time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
		finish := r.startSweep("read second")
		p := r.get("pod")
		p.Status.Phase = v1.PodSucceeded
		require.NoError(t, r.live.Status().Update(t.Context(), p))
		r.events()
		r.release("uid")
		finish()
		r.sweep()
		require.Empty(t, r.snapshot(), "the ENI of the completed pod was not released")
	})
}

func TestReRegistration_SweepReadsNoPodBeforeTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		r.init(r.newInstance(sameInstance, ""))
		r.create("pod")
		r.release("uid")
		r.provider.apiWrapper.PodAPI = mock_pod.NewMockPodClientAPIWrapper(gomock.NewController(t))
		_, err := r.provider.ProcessDeleteQueue(NodeName, sameInstance)
		require.NoError(t, err)
	})
}

// The node is removed while a create job runs. The job deletes its own ENI, not the queued one of a running pod.
func TestReRegistration_RollbackDeletesOnlyItsOwnENI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReRegistration(t)
		first := r.newInstance(sameInstance, "")
		r.init(first)
		r.create("pod")
		r.events()
		require.NoError(t, r.provider.DeInitResource(first))
		r.current = nil
		r.release("uid")
		r.step = "before-associate"
		done := make(chan error)
		go func() {
			_, err := r.provider.CreateAndAnnotateResources("default", "second", 1)
			done <- err
		}()
		<-r.hit
		time.Sleep(cooldown.GetCoolDown().GetCoolDownPeriod() + time.Second)
		_, err := r.provider.ProcessAsyncJob(r.delayed[0])
		require.NoError(t, err)
		close(r.resume)
		require.NoError(t, <-done)
		require.Contains(t, r.snapshot(), "eni-b1", "the pod's branch ENI was deleted")
		require.Len(t, r.snapshot(), 1, "the ENI of the create job was not deleted")
	})
}
