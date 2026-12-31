# CNINode reuse tests

`run-cninode-reuse.sh` checks on EKS that a node name can be used again, by a new instance or by the same one, without losing Security Groups for Pods.
It runs the CNINode specs that the regular integration runner leaves out, because they replace EC2 instances.

Use a disposable cluster with no workloads and no concurrent scaling.
The run adds one instance to the Auto Scaling group, terminates it, and launches two standalone replacements with the same private IPv4 address.
AWS charges apply.
Keep the terminal output, because it lists what to clean up after an interrupted run.

## Prepare

1. Deploy the controller and `aws-node` versions under test and record both.
   The runner does not install images or change the active controller.
2. Set `ENABLE_POD_ENI=true` on `aws-node` and wait for the rollout.
3. Choose an Auto Scaling group with Ready Linux nodes, room for one more instance, trunk-capable instance types and private DNS names based on the IP address.
   Its launch template must also work outside the group, with a subnet and private IP override.
4. Use Bash, Go, AWS CLI v2, `kubectl`, `jq`, and credentials that last at least 50 minutes.
   They must allow reading STS, EKS and EC2, updating the group, and launching, tagging and terminating instances, including passing the instance role.
   In Kubernetes they must allow privileged pods in the test namespace and changes to Nodes, CNINodes, SecurityGroupPolicies, pods and namespaces, and reading events.

## Run

```bash
export AWS_PROFILE=disposable ACCOUNT_ID=123456789012 REGION=us-west-2
export CLUSTER_NAME=rc-test KUBE_CONTEXT=rc-test CNINODE_ASG_NAME=rc-test-linux
scripts/test/run-cninode-reuse.sh --allow-instance-replacement
```

The runner checks the account, the cluster endpoint and CA, the current context, the group and the Security Groups for Pods setting before it changes anything.
Then it passes `-cninode-allow-instance-replacement` and the group's ARN to the suite.
All four specs must run and pass, except that the first one is skipped on IPv6.
The first and the third one need an `aws-node` version that publishes its features periodically, see the known limits.

1. **Same instance.**
   Delete the Node and restart its kubelet, so that it registers again within the 60 second cleanup delay of the old registration.
   A branch ENI created inside that delay must still work after it.
   The spec fails if the controller did not initialize the trunk again before that delay was over.
   It is skipped on IPv6, where `aws-node` publishes its features again only after 60 to 90 seconds.
2. **New instance.**
   After the first IP reuse and the cleanup delay, a pod must get a branch ENI on the new instance's trunk.
3. **CNINode still being deleted.**
   The old CNINode is held during the second IP reuse.
   The new one must belong to the new Node, and the agent of the new instance must publish the Security Groups for Pods feature on it.
4. **CNINode deleted alone.**
   The recreated CNINode must keep the features, tags and manager of the same Node.

## IPv6 leader change

This needs an IPv6 cluster, two controller replicas with leader election, a way to switch the leader, an `aws-node` version that publishes its features periodically, and permission to create and delete validating admission policies and bindings.

```bash
scripts/test/run-cninode-reuse.sh --allow-instance-replacement --ipv6-leader-gap
```

In the third spec, a temporary admission policy blocks the creation of the new CNINode.
When the test prints **Switch the VPC RC leader now**, switch the leader within three minutes.
Do not change the Lease or restart `aws-node`.

## Known limits

A pod can stay bound to a node name while a new instance takes it.
The controller removes the old branch ENI from such a pod before it creates the trunk of the new instance, and gives it a new one afterwards.
If that instance already has a trunk when the controller first initializes it, for example from a launch template or from an earlier controller version, the pod keeps the branch ENI of the old instance and has no network.
Delete the pod.

On IPv6, new pods can wait up to 90 seconds for a branch ENI after the same instance registers again.
Running pods keep theirs.

The features on a CNINode belong to the agent of the instance that wrote them.
A new instance under the same name does not get those of the old one, if the checkpoint in the CNINode status names the old instance.
Without a checkpoint, or while the new Node has no provider ID, the controller keeps them, and the new instance can get a trunk that it does not use.

The following limits apply to `aws-node` versions that publish a feature only at startup.
Up to v1.23.4 this is true for all features on IPv6, and for custom networking on IPv4.
For the same instance, the controller carries the features over to the new CNINode only if the Node exists when the controller releases the old one, and only in the memory of the current leader.
In these cases the node loses the feature, until `aws-node` is upgraded or restarted:

- The same instance registers again, and its CNINode was deleted while no Node existed.
- Another finalizer holds the old CNINode until a new instance has the name.
  Its `aws-node` can see the features on the old CNINode and then not write them again.
- The leader changes between deletion and recreation of the CNINode.
- The `aws-node` of a new instance starts before the controller has taken over the old CNINode, for example because no controller is running.
  The controller then also drops what the new agent has published, or the agent has seen the old features and written nothing.

## Clean up an interrupted run

Check every ID against the terminal output first.

- Delete the printed `cninode-gap-*` binding, then its policy.
- Remove only the finalizer `vpcresources.k8s.aws/integration-test-hold` from the suite's Node or CNINode.
- Delete the namespace `vpc-resource-controller-integration-node-name-reuse`.
- Terminate standalone suite instances, and restore the printed desired capacity of the group.
- Look for leftover test ENIs.
  The cluster cleaner deletes an available ENI after it has seen it in two sweeps, 30 minutes apart.

## Not covered by the runner

- **Windows.**
  Repeat both kinds of registration on a separate IPv4 cluster with Windows IPAM, in address mode and in prefix delegation mode.
  The pool of the new registration must keep its warm target, and a new pod must start.
- **Different ENIConfigs.**
  With custom networking, let a node with another ENIConfig reuse the IP, and compare the subnet of each new branch ENI with the expected one.
- **Security Groups for Pods turned off.**
  On a new node with `ENABLE_POD_ENI=false`, the agent must leave the CNINode features alone.
