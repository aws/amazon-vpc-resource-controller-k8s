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

package ec2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/aws/vpc"
	"github.com/aws/amazon-vpc-resource-controller-k8s/test/framework/utils"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"k8s.io/apimachinery/pkg/util/wait"
)

func NewManager(ec2Client *ec2.Client, vpcID string) *Manager {
	return &Manager{ec2Client: ec2Client, vpcID: vpcID}
}

type Manager struct {
	ec2Client *ec2.Client
	vpcID     string
}

func (d *Manager) CreateSecurityGroup(groupName string) (string, error) {
	createSecurityGroupOutput, err := d.ec2Client.CreateSecurityGroup(context.TODO(), &ec2.CreateSecurityGroupInput{
		Description: &groupName,
		GroupName:   &groupName,
		VpcId:       &d.vpcID,
	})
	if err != nil {
		return "", err
	}

	return *createSecurityGroupOutput.GroupId, err
}

func (d *Manager) GetInstanceDetails(instanceID string) (*ec2types.Instance, error) {
	return d.GetInstanceDetailsContext(context.TODO(), instanceID)
}

func (d *Manager) GetInstanceDetailsContext(
	ctx context.Context,
	instanceID string,
) (*ec2types.Instance, error) {
	describeInstanceOutput, err := d.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		return nil, err
	}
	if describeInstanceOutput == nil || describeInstanceOutput.Reservations == nil ||
		len(describeInstanceOutput.Reservations) == 0 ||
		len(describeInstanceOutput.Reservations[0].Instances) == 0 {
		return nil, fmt.Errorf("couldn't find the instnace %s", instanceID)
	}
	return &describeInstanceOutput.Reservations[0].Instances[0], nil
}

func (d *Manager) AuthorizeSecurityGroupIngress(securityGroupID string, port int,
	protocol string,
) error {
	_, err := d.ec2Client.AuthorizeSecurityGroupIngress(context.TODO(), &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: &securityGroupID,
		IpPermissions: []ec2types.IpPermission{
			{
				FromPort:   aws.Int32(int32(port)),
				IpProtocol: aws.String(protocol),
				IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
				ToPort:     aws.Int32(int32(port)),
			},
		},
	})
	return err
}

func (d *Manager) AuthorizeSecurityGroupIngressFromSecurityGroup(
	securityGroupID string,
	sourceSecurityGroupID string,
	port int,
	protocol string,
) error {
	_, err := d.ec2Client.AuthorizeSecurityGroupIngress(context.TODO(), &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: &securityGroupID,
		IpPermissions: []ec2types.IpPermission{
			{
				FromPort:   aws.Int32(int32(port)),
				IpProtocol: aws.String(protocol),
				ToPort:     aws.Int32(int32(port)),
				UserIdGroupPairs: []ec2types.UserIdGroupPair{
					{GroupId: aws.String(sourceSecurityGroupID)},
				},
			},
		},
	})
	return err
}

func (d *Manager) AuthorizeSecurityGroupEgress(securityGroupID string, port int,
	protocol string,
) error {
	_, err := d.ec2Client.AuthorizeSecurityGroupEgress(context.TODO(), &ec2.AuthorizeSecurityGroupEgressInput{
		GroupId: &securityGroupID,
		IpPermissions: []ec2types.IpPermission{
			{
				FromPort:   aws.Int32(int32(port)),
				IpProtocol: aws.String(protocol),
				IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
				ToPort:     aws.Int32(int32(port)),
			},
		},
	})
	return err
}

func (d *Manager) RevokeSecurityGroupIngress(securityGroupID string, port int,
	protocol string,
) error {
	_, err := d.ec2Client.RevokeSecurityGroupIngress(context.TODO(), &ec2.RevokeSecurityGroupIngressInput{
		GroupId: aws.String(securityGroupID),
		IpPermissions: []ec2types.IpPermission{
			{
				FromPort:   aws.Int32(int32(port)),
				IpProtocol: aws.String(protocol),
				IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
				ToPort:     aws.Int32(int32(port)),
			},
		},
	})
	return err
}

func (d *Manager) RevokeSecurityGroupIngressFromSecurityGroup(
	securityGroupID string,
	sourceSecurityGroupID string,
	port int,
	protocol string,
) error {
	_, err := d.ec2Client.RevokeSecurityGroupIngress(context.TODO(), &ec2.RevokeSecurityGroupIngressInput{
		GroupId: aws.String(securityGroupID),
		IpPermissions: []ec2types.IpPermission{
			{
				FromPort:   aws.Int32(int32(port)),
				IpProtocol: aws.String(protocol),
				ToPort:     aws.Int32(int32(port)),
				UserIdGroupPairs: []ec2types.UserIdGroupPair{
					{GroupId: aws.String(sourceSecurityGroupID)},
				},
			},
		},
	})
	return err
}

func (d *Manager) DeleteSecurityGroup(ctx context.Context, securityGroupID string) error {
	return wait.PollUntil(utils.PollIntervalShort, func() (done bool, err error) {
		if _, err = d.ec2Client.DeleteSecurityGroup(context.TODO(), &ec2.DeleteSecurityGroupInput{GroupId: &securityGroupID}); err != nil {
			var apiErr smithy.APIError
			if errors.As(err, &apiErr) {
				code := apiErr.ErrorCode()
				if code == "DependencyViolation" {
					return false, nil
				}
			}
			return false, err
		}
		return true, nil
	}, ctx.Done())
}

func (d *Manager) GetENISecurityGroups(eniID string) ([]string, error) {
	networkInterface, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []string{eniID},
	})
	if err != nil {
		return nil, err
	}
	if len(networkInterface.NetworkInterfaces) == 0 {
		return nil, fmt.Errorf("no network interface found for ENI %s", eniID)
	}

	var securityGroups []string
	for _, groupIdentifier := range networkInterface.NetworkInterfaces[0].Groups {
		securityGroups = append(securityGroups, *groupIdentifier.GroupId)
	}

	return securityGroups, nil
}

func (d *Manager) GetENISubnetID(eniID string) (string, error) {
	networkInterface, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []string{eniID},
	})
	if err != nil {
		return "", err
	}
	if len(networkInterface.NetworkInterfaces) == 0 ||
		networkInterface.NetworkInterfaces[0].SubnetId == nil {
		return "", fmt.Errorf("no subnet found for ENI %s", eniID)
	}
	return *networkInterface.NetworkInterfaces[0].SubnetId, nil
}

func (d *Manager) GetSubnetDetailsContext(
	ctx context.Context,
	subnetID string,
) (*ec2types.Subnet, error) {
	output, err := d.ec2Client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{
		SubnetIds: []string{subnetID},
	})
	if err != nil {
		return nil, err
	}
	if len(output.Subnets) == 0 {
		return nil, fmt.Errorf("no subnet found for subnet ID %s", subnetID)
	}
	return &output.Subnets[0], nil
}

func (d *Manager) GetENIConnectionTrackingConfiguration(eniID string) (*ec2types.ConnectionTrackingConfiguration, error) {
	output, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []string{eniID},
	})
	if err != nil {
		return nil, err
	}
	if len(output.NetworkInterfaces) == 0 {
		return nil, fmt.Errorf("no network interface found for ENI %s", eniID)
	}
	return output.NetworkInterfaces[0].ConnectionTrackingConfiguration, nil
}

func (d *Manager) GetPrimaryENIConnectionTrackingConfiguration(instanceID string) (*ec2types.ConnectionTrackingConfiguration, error) {
	output, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("attachment.instance-id"),
				Values: []string{instanceID},
			},
			{
				Name:   aws.String("attachment.device-index"),
				Values: []string{"0"},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	if len(output.NetworkInterfaces) == 0 {
		return nil, fmt.Errorf("no primary ENI found for instance %s", instanceID)
	}
	return output.NetworkInterfaces[0].ConnectionTrackingConfiguration, nil
}

func (d *Manager) GetSecurityGroupID(securityGroupName string) (string, error) {
	securityGroupOutput, err := d.ec2Client.DescribeSecurityGroups(context.TODO(), &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{d.vpcID},
			},
			{
				Name:   aws.String("group-name"),
				Values: []string{securityGroupName},
			},
		},
	})
	if err != nil {
		return "", err
	}
	if securityGroupOutput == nil || securityGroupOutput.SecurityGroups == nil ||
		len(securityGroupOutput.SecurityGroups) == 0 {
		return "", fmt.Errorf("failed to find security group ID %s", securityGroupName)
	}

	return *securityGroupOutput.SecurityGroups[0].GroupId, nil
}

func (d *Manager) WaitTillTheENIIsDeleted(ctx context.Context, eniID string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := d.ec2Client.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
			NetworkInterfaceIds: []string{eniID},
		})
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if err == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(utils.PollIntervalMedium):
			}
			continue
		}

		var apiErr smithy.APIError
		if errors.As(err, &apiErr) &&
			apiErr.ErrorCode() == "InvalidNetworkInterfaceID.NotFound" {
			return nil
		}
		return err
	}
}

func (d *Manager) IsBranchENIAssociated(
	ctx context.Context,
	associationID string,
	branchENIID string,
	trunkENIID string,
) (bool, error) {
	output, err := d.ec2Client.DescribeTrunkInterfaceAssociations(
		ctx,
		&ec2.DescribeTrunkInterfaceAssociationsInput{
			AssociationIds: []string{associationID},
		},
	)
	if err != nil {
		return false, err
	}
	for _, association := range output.InterfaceAssociations {
		if aws.ToString(association.BranchInterfaceId) == branchENIID &&
			aws.ToString(association.TrunkInterfaceId) == trunkENIID {
			return true, nil
		}
	}
	return false, nil
}

func (d *Manager) UnAssignSecondaryIPv4Address(instanceID string, secondaryIPv4Address []string) error {
	describeInstanceOutput, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("attachment.instance-id"),
				Values: []string{instanceID},
			},
		},
	})
	if err != nil {
		return err
	}
	if len(describeInstanceOutput.NetworkInterfaces) == 0 {
		return fmt.Errorf("no instnace found")
	}

	_, err = d.ec2Client.UnassignPrivateIpAddresses(context.TODO(), &ec2.UnassignPrivateIpAddressesInput{
		NetworkInterfaceId: describeInstanceOutput.NetworkInterfaces[0].NetworkInterfaceId,
		PrivateIpAddresses: secondaryIPv4Address,
	})
	return err
}

func (d *Manager) GetPrivateIPv4AddressAndPrefix(instanceID string) ([]string, []string, error) {
	describeNetworkInterfaceOutput, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("attachment.instance-id"),
				Values: []string{instanceID},
			},
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if len(describeNetworkInterfaceOutput.NetworkInterfaces) == 0 {
		return nil, nil, fmt.Errorf("no instance found")
	}

	primaryENI := describeNetworkInterfaceOutput.NetworkInterfaces[0]

	var secondaryIPAddresses []string
	if len(primaryENI.PrivateIpAddresses) > 0 {
		for _, ip := range primaryENI.PrivateIpAddresses {
			if *ip.Primary != true {
				secondaryIPAddresses = append(secondaryIPAddresses, *ip.PrivateIpAddress)
			}
		}
	}

	var ipV4Prefixes []string
	if len(describeNetworkInterfaceOutput.NetworkInterfaces[0].Ipv4Prefixes) > 0 {
		for _, prefix := range primaryENI.Ipv4Prefixes {
			ipV4Prefixes = append(ipV4Prefixes, *prefix.Ipv4Prefix)
		}
	}

	return secondaryIPAddresses, ipV4Prefixes, err
}

func (d *Manager) CreateAndAttachNetworkInterface(subnetID, instanceID, instanceType string) (string, error) {
	createENIOp, err := d.ec2Client.CreateNetworkInterface(context.TODO(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String("VPC-Resource-Controller integration test ENI"),
	})
	if err != nil {
		return "", err
	}
	nwInterfaceID := *createENIOp.NetworkInterface.NetworkInterfaceId
	// for test just use the max index - 2 (as trunk maybe attached to max index)
	indexID := vpc.Limits[instanceType].NetworkCards[0].MaximumNetworkInterfaces - 2
	_, err = d.ec2Client.AttachNetworkInterface(context.TODO(), &ec2.AttachNetworkInterfaceInput{
		InstanceId:         aws.String(instanceID),
		NetworkInterfaceId: aws.String(nwInterfaceID),
		DeviceIndex:        aws.Int32(int32(indexID)),
	})
	return nwInterfaceID, err
}

func (d *Manager) TerminateInstances(instanceID string) error {
	_, err := d.ec2Client.TerminateInstances(context.TODO(), &ec2.TerminateInstancesInput{
		InstanceIds: []string{instanceID},
	})
	return err
}

func (d *Manager) DescribeNetworkInterface(nwInterfaceID string) error {
	_, err := d.ec2Client.DescribeNetworkInterfaces(context.TODO(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []string{nwInterfaceID},
	})
	return err
}

func (d *Manager) DeleteNetworkInterface(nwInterfaceID string) error {
	_, err := d.ec2Client.DeleteNetworkInterface(context.TODO(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(nwInterfaceID),
	})
	return err
}

func (d *Manager) ReCreateSG(securityGroupName string, ctx context.Context) (string, error) {
	groupID, err := d.GetSecurityGroupID(securityGroupName)
	// If the security group already exists, no error will be returned
	// We need to delete the security Group in this case so ingres/egress
	// rules from last run don't interfere with the current test
	if err == nil {
		if err = d.DeleteSecurityGroup(ctx, groupID); err != nil {
			return "", err
		}
	}
	// If error is not nil, then the Security Group doesn't exists, we need
	// to create new rule
	if groupID, err = d.CreateSecurityGroup(securityGroupName); err != nil {
		return "", err
	}
	return groupID, nil
}

// RunInstanceWithPrivateIP launches one instance from the launch template with the given primary private IP and
// returns its ID. It retries while EC2 still holds the IP for a terminating instance, so a caller can take over the
// private IP, and with it the node name, of an instance it just terminated.
func (d *Manager) RunInstanceWithPrivateIP(
	ctx context.Context,
	launchTemplate ec2types.LaunchTemplateSpecification,
	instanceType ec2types.InstanceType,
	subnetID string,
	privateIP string,
	tags []ec2types.Tag,
) (string, error) {
	input := &ec2.RunInstancesInput{
		LaunchTemplate:   &launchTemplate,
		InstanceType:     instanceType,
		MinCount:         aws.Int32(1),
		MaxCount:         aws.Int32(1),
		SubnetId:         aws.String(subnetID),
		PrivateIpAddress: aws.String(privateIP),
	}
	if len(tags) > 0 {
		input.TagSpecifications = []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeInstance, Tags: tags}}
	}

	var instanceID string
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, utils.PollIntervalShort, utils.PrivateIPReleaseTimeout, true,
		func(ctx context.Context) (bool, error) {
			out, err := d.ec2Client.RunInstances(ctx, input)
			if err != nil {
				var apiErr smithy.APIError
				if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidIPAddress.InUse" {
					lastErr = err
					return false, nil
				}
				return false, err
			}
			if len(out.Instances) == 0 {
				return false, fmt.Errorf("RunInstances returned no instances")
			}
			instanceID = aws.ToString(out.Instances[0].InstanceId)
			return true, nil
		})
	if wait.Interrupted(err) && lastErr != nil {
		return "", fmt.Errorf("launching an instance with private IP %s: %w", privateIP, lastErr)
	}
	return instanceID, err
}

// GetAvailableNetworkInterfacesByInstanceTag returns the IDs of available ENIs in the VPC tagged as belonging
// to the given instance.
func (d *Manager) GetAvailableNetworkInterfacesByInstanceTag(
	ctx context.Context,
	tagKey string,
	instanceID string,
) ([]string, error) {
	out, err := d.ec2Client.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + tagKey), Values: []string{instanceID}},
			{Name: aws.String("status"), Values: []string{string(ec2types.NetworkInterfaceStatusAvailable)}},
			{Name: aws.String("vpc-id"), Values: []string{d.vpcID}},
		},
	})
	if err != nil {
		return nil, err
	}
	var eniIDs []string
	for _, eni := range out.NetworkInterfaces {
		eniIDs = append(eniIDs, aws.ToString(eni.NetworkInterfaceId))
	}
	return eniIDs, nil
}

// NetworkInterfaceExists reports whether the ENI still exists.
func (d *Manager) NetworkInterfaceExists(ctx context.Context, eniID string) (bool, error) {
	_, err := d.ec2Client.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []string{eniID},
	})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidNetworkInterfaceID.NotFound" {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
