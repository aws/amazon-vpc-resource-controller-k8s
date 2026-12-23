# Run the PR 722 CNINode reuse tests on EKS

Use a disposable cluster with no workloads or concurrent scaling. The suite
raises desired capacity by one, terminates that instance, then launches and
terminates two standalone replacements at the same private IPv4 address.
The last test deletes and recreates only the suite CNINode while the replacement
Node stays alive. AWS charges apply. Keep the terminal output for cleanup.

## Full fix

These ranges include the code and tests from each upstream base through the
tested revision. The controller range includes PR #722 and all follow-up fixes.

| Component | Upstream base | Full diff |
| --- | --- | --- |
| VPC Resource Controller | `aws/main` | [`98710fbf...review/722-node-ownership`](https://github.com/Issacwww/amazon-vpc-resource-controller-k8s/compare/98710fbf543cbcc642a9ce2830636858fc8f49c0...review/722-node-ownership) |
| VPC CNI | `aws/master` | [`7fa551cd...review/722-cninode-features`](https://github.com/Issacwww/amazon-vpc-cni-k8s/compare/7fa551cdf66e3f8dd680ddc61d979c69ba9b7141...review/722-cninode-features) |

## Pick a rollout scenario

The controller branch builds on PR #722 at `938b11bf`. Both changes can ship
independently. There is no compatibility label or CNI version check.

| Installed controller | Installed CNI | What to run |
| --- | --- | --- |
| Review branch | Existing SGP-capable CNI | Run the standard suite first. The controller preserves features for agents that publish once. |
| Review branch | [CNI review branch](https://github.com/Issacwww/amazon-vpc-cni-k8s/tree/review/722-cninode-features) | Repeat the standard suite and run the IPv6 leader change below. |
| Existing controller | CNI review branch | Verify the agent on a correctly owned CNINode. The CNI cannot fix stale ownership or delayed controller cleanup by itself. |

An older IPv6 agent can still lose SGP if the controller changes leaders after
deletion and before recreation. Use that combination only as a negative control
for the leader change. A passing standard run does not exercise that window.

## Test setup

```bash
git clone --single-branch --branch review/722-node-ownership \
  https://github.com/Issacwww/amazon-vpc-resource-controller-k8s.git rc-722
cd rc-722
git rev-parse HEAD
git diff --stat 98710fbf...HEAD
```

Run these checks without cluster credentials. They cover controller repair,
Windows queued work, and the leader transition assertion. See the
[CNI test guide](https://github.com/Issacwww/amazon-vpc-cni-k8s/blob/review/722-cninode-features/TEST_GUIDE.md)
for the Linux agent tests.

```bash
CGO_ENABLED=0 go test -count=1 -p 2 ./controllers/crds ./pkg/provider/ip \
  ./test/integration/cninode -run '^(TestCNINodeReconcile.*|TestSkipCNINodeCreationForTerminatingNode|TestWindowsPoolReplacement|TestLeaderGap)$'
```

The EKS runner assumes your selected builds and CRDs are already deployed.
It does not install images, create a cluster or change the active controller.

## Prepare the target

1. Connect to the EKS endpoint through your company network. Use Bash,
   Go from `go.mod`, AWS CLI v2, `kubectl`, and `jq`. Authenticate with
   your approved AWS profile and select the intended kubeconfig context.
   Use credentials that last at least 50 minutes.
2. Confirm the VPC RC release with your control-plane operator. Use only one
   active controller. Verify that the intended `aws-node` version has finished
   rolling out and that `ENABLE_POD_ENI=true`. Record both versions with the
   results. The runner checks the SGP setting. Verify the agent image separately.
3. Choose a dedicated ASG with Ready Linux nodes, a spare capacity slot,
   trunk-capable instances and IP-based private DNS names. Its launch template
   must bootstrap outside the ASG and accept a subnet and private IP override.
   Verify SGP and checkpoint support. You need STS, EKS and EC2 reads, ASG
   describe, update and termination, EC2 launch, tagging and termination, and
   permission to pass the instance role. Kubernetes access must cover the test
   namespace, pods, SecurityGroupPolicies, Nodes and CNINodes, including
   finalizer patches, Node and CNINode deletion and pod collection deletion.

From the repository root, substitute values you verified independently.

```bash
export AWS_PROFILE=disposable ACCOUNT_ID=123456789012 REGION=us-west-2
export CLUSTER_NAME=rc-test KUBE_CONTEXT=rc-test CNINODE_ASG_NAME=rc-test-linux
kubectl --context "$KUBE_CONTEXT" -n kube-system rollout status ds/aws-node
kubectl --context "$KUBE_CONTEXT" -n kube-system get pods -l k8s-app=aws-node -o wide
scripts/test/run-cninode-reuse.sh --allow-instance-replacement
```

The runner checks the account, EKS endpoint and CA, current context, ASG
members and SGP setting. Three specs must run and pass. Skipped specs and
Ginkgo dry runs fail the runner.

1. **Delayed cleanup.** After the first IP reuse, wait beyond the old instance’s
   one-minute cleanup delay. The policy-matching pod must get a branch ENI
   associated with the new instance’s trunk. Check the owner UID and checkpoint.
2. **Terminating CNINode.** Hold the old object during the second IP reuse.
   The new CNINode must have a different UID, the current Node as controller,
   SGP, and a working branch ENI for a new policy-matching pod.
3. **Same-node repair.** Delete just the CNINode by UID. Check that the recreated
   object retains the owner, features, tags and manager. The pod outside the policy
   must become Ready with an IP, no pod-eni request or limit and no branch
   annotation. The test checks the saved spec separately from the status
   checkpoint, which can be empty immediately after recreation.

## Reproduce the IPv6 leader gap

Use both review builds on an IPv6 EKS cluster with dual-stack subnets,
an IPv6-enabled CNI and
two leader-electing VPC RC replicas. Arrange an approved external leader
switch in advance. You need read access to the controller Lease, permission
to create CNINodes for a server dry run, and create/delete access to
`admissionregistration.k8s.io/v1` validating admission policies and bindings.

```bash
scripts/test/run-cninode-reuse.sh --allow-instance-replacement --ipv6-leader-gap
```

In the second spec, the test holds A's terminating CNINode until B's
`aws-node` container runs. A temporary policy denies only CREATE for the
suite CNINode name. When the test prints **Switch the VPC RC leader now**,
use the approved control-plane procedure to move leadership within three
minutes. Leave the Lease and `aws-node` untouched. The test waits for a
different holder and a higher transition count on the same Lease while
the CNINode is absent. It then unblocks creation and checks B's owner,
full EC2 checkpoint, SGP and IPv6 pod branch ENI with the same agent
pod UID, container ID and zero restarts.

## Check cleanup even after failure

Compare the ASG with the printed starting capacity and instance IDs. The
suite normally restores capacity and removes its resources. If interrupted,
verify each ID and UID against the log and the target before cleanup.

- Remove only the printed `cninode-gap-*` binding, then its policy.
- Remove only `vpcresources.k8s.aws/integration-test-hold` from the suite's
  Node or CNINode. Check the namespace
  `vpc-resource-controller-integration-node-name-reuse` and delete it if left.
- Terminate any surviving standalone suite instances. If the added instance
  still belongs to the ASG, terminate that instance through the ASG with
  desired capacity decrement if still above baseline. Verify capacity and
  check for leftover test ENIs before tearing down the disposable cluster.

## Additional rollout checks

- **Different ENIConfigs.** On IPv4 with custom networking and SGP enabled,
  use two node configurations in the same AZ with different ENIConfigs.
  Arrange private-IP reuse between the two and capture
  `kubectl get cninode "$NODE" -w -o yaml` during replacement. Check the new
  owner UID and ENIConfig and compare each newly allocated interface’s subnet
  with the desired subnet in EC2. Record any interface created with the old
  config before the agent corrected the spec. Updating the spec does not move
  an existing interface. The automated runner reuses one launch template.
- **Same instance re-registered (issue #733).** Delete only the Node object of
  a managed SGP node and let the same kubelet re-register it in under 60 s
  (restart the kubelet, or a managed to unmanaged to managed label toggle).
  More than 60 s after the deletion, create a policy-matching pod and check it
  receives a branch ENI. The delayed cleanup of the old registration must not
  remove the re-registered node's trunk from the cache.
- **SGP disabled.** Check separately with a fresh node on which
  `ENABLE_POD_ENI=false`. The agent must leave CNINode features untouched.
  This differs from an ordinary pod on an SGP-enabled node. An inherited
  request or an existing trunk can remain. The EKS runner requires SGP.
- **Churn.** In a dedicated load environment, run the full controller at
  `--apiserver-qps=20`, then 100, with burst 30 and 10 workers. Drive 30 joins
  and 30 deletions per second for 12 seconds. Refresh leadership halfway
  through each run. Match Node creation to CNINode creation by owner UID.
  Compare p95 latency, pending operations at input stop, drain time and
  API-server 429s for the controller in audit logs.
- **Windows.** On a separate IPv4 cluster, repeat same-name replacement with
  Windows IPAM in address mode and prefix delegation mode. Queue refill,
  delete, resync and cooldown work on A before B takes over. Check that B
  retains its target warm pool, no stale job touches B's ENI, only B's
  sweep repeats and B can launch a pod after A's teardown.
