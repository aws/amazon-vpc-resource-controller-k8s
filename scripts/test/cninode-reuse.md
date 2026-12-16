# Run the PR 722 CNINode reuse tests on EKS

Use a disposable cluster with no workloads or concurrent scaling. The suite
raises desired capacity by one, terminates that instance, then launches and
terminates two standalone replacements at the same private IPv4 address.
AWS charges apply. Keep the terminal output for cleanup.

## Prepare the target

1. Connect to the EKS endpoint through your company network. Use Bash,
   Go from `go.mod`, AWS CLI v2, `kubectl`, and `jq`. Authenticate with
   your approved AWS profile and select the intended kubeconfig context.
   Use credentials that last at least 50 minutes.
2. Deploy the compatible VPC CNI first. Enable `ENABLE_POD_ENI=true` and
   verify that `aws-node` republishes features on CNINode replacement.
   Install the fixed VPC RC and CRDs as the only active controller.
   Have the operator set `vpcresources.k8s.aws/cninode-feature-reconciliation=true`
   at Node registration in the test launch template **only after CNI rollout**.
   Unlabeled nodes use the compatibility path.
3. Choose a dedicated ASG with Ready Linux nodes, a spare capacity slot,
   trunk-capable instances and IP-based private DNS names. Its launch template
   must bootstrap outside the ASG and accept a subnet and private IP override.
   Verify SGP and checkpoint support. You need STS, EKS and EC2 reads, ASG
   describe, update and termination, EC2 launch, tagging and termination, and
   permission to pass the instance role. Kubernetes access must cover the test
   namespace, pods, SecurityGroupPolicies, Nodes and CNINodes, including
   finalizer patches, Node deletion and pod collection deletion.

From the repository root, substitute values you verified independently.

```bash
export AWS_PROFILE=disposable ACCOUNT_ID=123456789012 REGION=us-west-2
export CLUSTER_NAME=rc-test KUBE_CONTEXT=rc-test CNINODE_ASG_NAME=rc-test-linux
scripts/test/run-cninode-reuse.sh --allow-instance-replacement
```

The runner checks the account, EKS endpoint and CA, current context, ASG
members and SGP setting. It runs only the delayed trunk cleanup and terminating
CNINode reuse specs. Both must pass, including EC2 branch-to-trunk association,
SGP, owner UID and checkpoint instance checks. A skipped spec fails the run.

## Reproduce the IPv6 leader gap

Use an IPv6 EKS cluster with dual-stack subnets, an IPv6-enabled CNI and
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

## Separate rollout checks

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
  sweep repeats and B can launch a pod after A's teardown. Exercise those
  job orderings offline with
  `CGO_ENABLED=0 go test -p 2 -run '^TestWindowsPoolReplacement$' ./pkg/provider/ip`.
