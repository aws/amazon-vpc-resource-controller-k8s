#!/usr/bin/env bash
# See cninode-reuse.md in this directory. This test launches and terminates real EC2 instances.
set -euo pipefail

die() { echo "$*" >&2; exit 1; }
[[ ${1:-} == --allow-instance-replacement && $# -le 2 ]] ||
  die "Usage: $0 --allow-instance-replacement [--ipv6-leader-gap]"
gap=false
if [[ $# == 2 ]]; then
  [[ $2 == --ipv6-leader-gap ]] || die "Unknown option: $2"
  gap=true
fi
: "${ACCOUNT_ID:?}" "${REGION:?}" "${CLUSTER_NAME:?}" "${KUBE_CONTEXT:?}" "${CNINODE_ASG_NAME:?}"

export AWS_REGION="$REGION" AWS_DEFAULT_REGION="$REGION" AWS_PAGER=""
account=$(aws sts get-caller-identity --query Account --output text)
[[ $account == "$ACCOUNT_ID" ]] || die "Unexpected AWS account $account"
cluster=$(aws eks describe-cluster --name "$CLUSTER_NAME" --output json | jq -e '.cluster | select(.status == "ACTIVE")')
family=$(jq -er '.kubernetesNetworkConfig.ipFamily' <<<"$cluster")
vpc=$(jq -er '.resourcesVpcConfig.vpcId | select(startswith("vpc-"))' <<<"$cluster")

# Pin the validated context even if the operator changes contexts during the run.
umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/cninode.XXXXXXXX")
trap 'rm -- "$tmp"/* && rmdir "$tmp"' EXIT
kubectl config view --minify --flatten --raw -o json >"$tmp/config"
export KUBECONFIG="$tmp/config"
jq -e --arg context "$KUBE_CONTEXT" --argjson eks "$cluster" '
  .["current-context"] == $context and (.clusters | length) == 1 and
  (.clusters[0].cluster | .server == $eks.endpoint and
    .["certificate-authority-data"] == $eks.certificateAuthority.data and
    .["insecure-skip-tls-verify"] != true)' "$KUBECONFIG" >/dev/null ||
  die "Check the current context, endpoint and CA against EKS"

group=$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$CNINODE_ASG_NAME" --output json |
  jq -e --arg name "$CNINODE_ASG_NAME" '.AutoScalingGroups | select(length == 1) | .[0] | select(.AutoScalingGroupName == $name)')
arn=$(jq -er '.AutoScalingGroupARN | select(startswith("arn:"))' <<<"$group")
kubectl get nodes -l kubernetes.io/os=linux -o json | jq -e --argjson group "$group" '
  [.items[] | select(any(.status.conditions[]; .type == "Ready" and .status == "True")) |
    .spec.providerID | select(startswith("aws:///")) | split("/")[-1]] as $ready |
  $group | .DesiredCapacity > 0 and .DesiredCapacity < .MaxSize and
  (.Instances | length) == .DesiredCapacity and
  all(.Instances[]; .LifecycleState == "InService" and .HealthStatus == "Healthy" and .LaunchTemplate != null) and
  ([.Instances[].InstanceId] - $ready | length) == 0' >/dev/null ||
  die "Require a stable launch-template ASG of Ready Linux nodes in this cluster with room for one more"

kubectl -n kube-system get ds aws-node -o json | jq -e '
  any(.spec.template.spec.containers[]; .name == "aws-node" and
    any(.env[]; .name == "ENABLE_POD_ENI" and .value == "true"))' >/dev/null ||
  die "Enable Security Groups for Pods before running"
kubectl auth can-i delete cninodes.vpcresources.k8s.aws
if [[ $gap == true ]]; then
  [[ $family == ipv6 ]] || die "Leader gap requires IPv6"
  kubectl -n kube-system get lease cp-vpc-resource-controller -o json |
    jq -e '.spec.holderIdentity | length > 0' >/dev/null || die "No active VPC RC leader"
  for kind in validatingadmissionpolicies validatingadmissionpolicybindings; do
    kubectl auth can-i create "$kind"
    kubectl auth can-i delete "$kind"
  done
  kubectl auth can-i create cninodes.vpcresources.k8s.aws
fi

echo "Account $account, region $REGION, cluster $CLUSTER_NAME, VPC $vpc, ASG $CNINODE_ASG_NAME"
jq '{DesiredCapacity,originalInstances:[.Instances[].InstanceId]}' <<<"$group"
cd "$(dirname "$0")/../.."
CGO_ENABLED=0 go test -p 2 -count=1 -timeout=50m -v -run '^TestCNINode$' ./test/integration/cninode -args \
  -ginkgo.v -ginkgo.timeout=45m -ginkgo.json-report="$tmp/report.json" \
  -ginkgo.focus='when a new instance reuses the private IP of the suite node' \
  -cluster-kubeconfig="$KUBECONFIG" -cluster-name="$CLUSTER_NAME" -aws-region="$REGION" -aws-vpc-id="$vpc" \
  -cninode-asg-name="$CNINODE_ASG_NAME" -cninode-expected-asg-arn="$arn" \
  -cninode-allow-instance-replacement -cninode-ipv6-leader-gap="$gap"

jq -e --arg family "$family" 'length == 1 and .[0].SuiteSucceeded and (.[0].SuiteConfig.DryRun != true) and
  ([.[0].SpecReports[] | select(.LeafNodeType == "It" and .State == "passed" and .RunTime > 0) | .LeafNodeText] |
    sort == ["keeps the trunk of the new instance inside the old instance\u0027s delete window",
             ("keeps the trunk when the same instance registers again inside the delete window" | select($family == "ipv4")),
             "moves to the new node a CNINode that is still being deleted",
             "preserves features when only the replacement CNINode is deleted"])' "$tmp/report.json" >/dev/null ||
  die "All four CNINode specs must run and pass, on IPv6 all but the same-instance one"
