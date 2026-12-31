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

package cninode_test

import (
	"context"
	"flag"
	"fmt"
	"testing"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/config"
	testUtils "github.com/aws/amazon-vpc-resource-controller-k8s/test/framework/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admission "k8s.io/api/admissionregistration/v1"
	coordination "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLeaderGap(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(coordination.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	before := &coordination.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: config.LeaderElectionNamespace, Name: config.LeaderElectionKey, UID: "lease"},
		Spec:       coordination.LeaseSpec{HolderIdentity: ptr.To("old"), LeaseTransitions: ptr.To[int32](2)},
	}
	current := before.DeepCopy()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current).Build()
	g.Expect(leaderChangedDuringGap(ctx, live, "node", before)).To(BeFalse())
	current.Spec.HolderIdentity = ptr.To("new")
	g.Expect(live.Update(ctx, current)).To(Succeed())
	g.Expect(leaderChangedDuringGap(ctx, live, "node", before)).To(BeFalse())
	current.Spec.LeaseTransitions = ptr.To[int32](3)
	g.Expect(live.Update(ctx, current)).To(Succeed())
	g.Expect(leaderChangedDuringGap(ctx, live, "node", before)).To(BeTrue())
	g.Expect(live.Create(ctx, &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: "node"}})).To(Succeed())
	_, err := leaderChangedDuringGap(ctx, live, "node", before)
	g.Expect(err).To(HaveOccurred())
}

var leaderGap = flag.Bool("cninode-ipv6-leader-gap", false, "hold the suite CNINode CREATE until an external VPC RC leader switch")

type agentIdentity struct {
	podUID      types.UID
	containerID string
	restarts    int32
}

func runningAgent(ctx context.Context, live client.Reader, node string) (agentIdentity, error) {
	pods := &v1.PodList{}
	err := live.List(ctx, pods, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": "aws-node"},
		client.MatchingFields{"spec.nodeName": node})
	if err != nil {
		return agentIdentity{}, err
	}
	if len(pods.Items) == 1 && pods.Items[0].DeletionTimestamp == nil {
		pod := &pods.Items[0]
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name == "aws-node" && s.State.Running != nil && s.ContainerID != "" {
				return agentIdentity{pod.UID, s.ContainerID, s.RestartCount}, nil
			}
		}
	}
	return agentIdentity{}, fmt.Errorf("expected one running aws-node on %s", node)
}

func holdCreation(ctx context.Context, live client.Client, node string) func(context.Context) {
	const message = "CNINode creation held for leader switch"
	policy := &admission.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "cninode-gap-"},
		Spec: admission.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admission.Ignore),
			MatchConstraints: &admission.MatchResources{ResourceRules: []admission.NamedRuleWithOperations{{
				RuleWithOperations: admission.RuleWithOperations{
					Operations: []admission.OperationType{admission.Create},
					Rule:       admission.Rule{APIGroups: []string{"vpcresources.k8s.aws"}, APIVersions: []string{"v1alpha1"}, Resources: []string{"cninodes"}},
				},
			}}},
			Validations: []admission.Validation{{Expression: fmt.Sprintf("object.metadata.name != %q", node), Message: message}},
		},
	}
	remove := func(ctx context.Context, obj client.Object) {
		Expect(client.IgnoreNotFound(live.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())}))).To(Succeed())
	}
	Expect(live.Create(ctx, policy)).To(Succeed())
	DeferCleanup(remove, policy)
	fmt.Printf("CNINode %s creation hold policy and binding: %s\n", node, policy.Name)
	binding := &admission.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
		Spec: admission.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: policy.Name, ValidationActions: []admission.ValidationAction{admission.Deny},
		},
	}
	Expect(live.Create(ctx, binding)).To(Succeed())
	DeferCleanup(remove, binding)
	Eventually(func() error {
		probe := &v1alpha1.CNINode{ObjectMeta: metav1.ObjectMeta{Name: node}}
		return live.Create(ctx, probe, client.DryRunAll)
	}, testUtils.PollTimeout, testUtils.PollIntervalShort).WithContext(ctx).Should(MatchError(ContainSubstring(message)))
	return func(ctx context.Context) { remove(ctx, binding) }
}

func switchLeader(ctx context.Context, live client.Client, old *v1alpha1.CNINode) {
	node := old.Name
	release := holdCreation(ctx, live, node)
	held := &v1alpha1.CNINode{}
	Expect(live.Get(ctx, client.ObjectKey{Name: node}, held)).To(Succeed())
	Expect(held.UID).To(Equal(old.UID))
	Expect(held.DeletionTimestamp).NotTo(BeNil())
	Expect(held.Finalizers).To(ContainElement(testHoldFinalizer))
	releaseCNINodeHold(ctx)
	before := leaseAfterDeletion(ctx, live, node)
	fmt.Printf("CNINode %s absent. Switch the VPC RC leader now (lease %s, holder %s, timeout 3m).\n",
		node, client.ObjectKeyFromObject(before), *before.Spec.HolderIdentity)
	Expect(wait.PollUntilContextTimeout(ctx, time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		return leaderChangedDuringGap(ctx, live, node, before)
	})).To(Succeed())
	release(ctx)
}

func leaseAfterDeletion(ctx context.Context, live client.Reader, node string) *coordination.Lease {
	Eventually(func() bool {
		return apierrors.IsNotFound(live.Get(ctx, client.ObjectKey{Name: node}, &v1alpha1.CNINode{}))
	}, testUtils.ResourceCreationTimeout, testUtils.PollIntervalShort).WithContext(ctx).Should(BeTrue())

	before := &coordination.Lease{}
	key := client.ObjectKey{Namespace: config.LeaderElectionNamespace, Name: config.LeaderElectionKey}
	Expect(live.Get(ctx, key, before)).To(Succeed())
	Expect(ptr.Deref(before.Spec.HolderIdentity, "")).NotTo(BeEmpty())
	return before
}

func leaderChangedDuringGap(ctx context.Context, live client.Reader, node string, before *coordination.Lease) (bool, error) {
	current := &coordination.Lease{}
	if err := live.Get(ctx, client.ObjectKeyFromObject(before), current); err != nil {
		return false, err
	}
	err := live.Get(ctx, client.ObjectKey{Name: node}, &v1alpha1.CNINode{})
	if err == nil {
		return false, fmt.Errorf("CNINode %s appeared before release", node)
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	holder := ptr.Deref(current.Spec.HolderIdentity, "")
	changed := current.UID == before.UID && holder != "" && holder != ptr.Deref(before.Spec.HolderIdentity, "") &&
		ptr.Deref(current.Spec.LeaseTransitions, 0) > ptr.Deref(before.Spec.LeaseTransitions, 0)
	if changed {
		fmt.Printf("VPC RC holder changed to %s while CNINode %s was absent\n", holder, node)
	}
	return changed, nil
}
