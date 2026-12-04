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
	"fmt"
	"testing"

	rcv1alpha1 "github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1alpha1"
	mock_api "github.com/aws/amazon-vpc-resource-controller-k8s/mocks/amazon-vcp-resource-controller-k8s/pkg/aws/ec2/api"
	"github.com/aws/amazon-vpc-resource-controller-k8s/pkg/utils"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	nodeName      = "name"
	os            = "linux"
	instanceID    = "i-000000000000000"
	subnetID      = "subnet-id"
	privateIPAddr = "192.168.1.0"

	securityGroup1 = "sg-1"
	securityGroup2 = "sg-2"

	securityGroup3 = "sg-3"

	instanceType    = ec2types.InstanceTypeC5Large
	subnetCidrBlock = "192.168.0.0/16"

	primaryInterfaceID = "192.168.0.2"

	deviceIndex0 = int32(0)
	deviceIndex2 = int32(2)

	nwInterfaces = &ec2types.Instance{
		InstanceId:       &instanceID,
		InstanceType:     instanceType,
		SubnetId:         &subnetID,
		PrivateIpAddress: &privateIPAddr,
		NetworkInterfaces: []ec2types.InstanceNetworkInterface{
			{
				NetworkInterfaceId: &primaryInterfaceID,
				PrivateIpAddress:   &privateIPAddr,
				Groups: []ec2types.GroupIdentifier{
					{
						GroupId: &securityGroup1,
					},
					{
						GroupId: &securityGroup2,
					},
				},
				Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: &deviceIndex0},
			},
			{
				PrivateIpAddress: aws.String("192.168.1.2"),
				Groups: []ec2types.GroupIdentifier{
					{
						GroupId: &securityGroup3,
					},
				},
				Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: &deviceIndex2},
			},
		},
	}

	subnet = ec2types.Subnet{
		CidrBlock: &subnetCidrBlock,
	}

	mockError = fmt.Errorf("mock error")
)

func getMockInstanceInterface() EC2Instance {
	return NewEC2Instance(nodeName, instanceID, os, zap.New())
}

func getMockInstance(ctrl *gomock.Controller) (ec2Instance, *mock_api.MockEC2APIHelper) {
	mockEC2ApiHelper := mock_api.NewMockEC2APIHelper(ctrl)
	return ec2Instance{instanceID: instanceID, os: os, name: nodeName}, mockEC2ApiHelper
}

// TestNewEC2Instance tests that the returned instance is not nil and the passed information is initialized correctly
func TestNewEC2Instance(t *testing.T) {
	ec2Instance := getMockInstanceInterface()
	assert.NotNil(t, ec2Instance)
	assert.Equal(t, nodeName, ec2Instance.Name())
	assert.Equal(t, os, ec2Instance.Os())
	assert.Equal(t, instanceID, ec2Instance.InstanceID())
}

func validNodeNetworkState() rcv1alpha1.NodeNetworkState {
	return rcv1alpha1.NodeNetworkState{
		InstanceID:                instanceID,
		InstanceType:              string(instanceType),
		SubnetID:                  subnetID,
		SubnetCIDRBlock:           subnetCidrBlock,
		SubnetV6CIDRBlock:         "2001:db8::/64",
		PrimaryNetworkInterfaceID: primaryInterfaceID,
	}
}

func TestEc2Instance_LoadFromNodeNetworkState(t *testing.T) {
	instance := getMockInstanceInterface()
	state := validNodeNetworkState()

	assert.NoError(t, instance.LoadFromNodeNetworkState(state, "eni-trunk"))

	assert.NoError(t, instance.UpdateCurrentSubnetAndCidrBlock(nil))
	assert.Equal(t, "eni-trunk", instance.RestoredTrunkENIID())
	assert.Equal(t, string(instanceType), instance.Type())
	assert.Equal(t, subnetID, instance.SubnetID())
	assert.Equal(t, subnetCidrBlock, instance.SubnetCidrBlock())
	assert.Equal(t, "2001:db8::/64", instance.SubnetV6CidrBlock())
	assert.Equal(t, "16", instance.SubnetMask())
	assert.Equal(t, "64", instance.SubnetV6Mask())
	assert.Equal(t, primaryInterfaceID, instance.PrimaryNetworkInterfaceID())
	assert.Empty(t, instance.CurrentInstanceSecurityGroups())

	tcpTimeout, udpStreamTimeout, udpTimeout := instance.GetConnectionTrackingSpec()
	assert.Nil(t, tcpTimeout)
	assert.Nil(t, udpStreamTimeout)
	assert.Nil(t, udpTimeout)
}

func TestEc2Instance_StableNodeNetworkStateRoundTrip(t *testing.T) {
	state := validNodeNetworkState()
	instance := getMockInstanceInterface()
	assert.NoError(t, instance.LoadFromNodeNetworkState(state, "eni-trunk"))

	assert.Equal(t, state, instance.BuildNodeNetworkState())
}

func TestEc2Instance_LoadFromNodeNetworkState_CustomNetworking(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	instance := getMockInstanceInterface()
	mockEC2API := mock_api.NewMockEC2APIHelper(ctrl)
	customSubnetID := "subnet-custom"
	customSubnetCIDR := "10.1.0.0/24"

	instance.SetNewCustomNetworkingSpec(customSubnetID, []string{securityGroup3})
	assert.NoError(t, instance.LoadFromNodeNetworkState(validNodeNetworkState(), "eni-trunk"))
	mockEC2API.EXPECT().GetSubnet(&customSubnetID).Return(&ec2types.Subnet{
		CidrBlock: &customSubnetCIDR,
	}, nil)

	assert.NoError(t, instance.UpdateCurrentSubnetAndCidrBlock(mockEC2API))
	assert.Equal(t, customSubnetID, instance.SubnetID())
	assert.Equal(t, customSubnetCIDR, instance.SubnetCidrBlock())
	assert.Equal(t, []string{securityGroup3}, instance.CurrentInstanceSecurityGroups())
}

func TestEc2Instance_RefreshPrimaryNetworkInterface(t *testing.T) {
	instance := getMockInstanceInterface()
	assert.NoError(t, instance.LoadFromNodeNetworkState(validNodeNetworkState(), "eni-trunk"))
	assert.NoError(t, instance.UpdateCurrentSubnetAndCidrBlock(nil))
	instance.SetNewCustomNetworkingSpec(subnetID, nil)
	assert.NoError(t, instance.UpdateCurrentSubnetAndCidrBlock(nil))
	assert.Empty(t, instance.CurrentInstanceSecurityGroups())

	refreshedSecurityGroup := "sg-refreshed"
	tcpTimeout := int32(600)
	udpStreamTimeout := int32(180)
	udpTimeout := int32(60)
	assert.NoError(t, instance.RefreshPrimaryNetworkInterface(ec2types.NetworkInterface{
		NetworkInterfaceId: &primaryInterfaceID,
		Groups: []ec2types.GroupIdentifier{
			{GroupId: &refreshedSecurityGroup},
		},
		ConnectionTrackingConfiguration: &ec2types.ConnectionTrackingConfiguration{
			TcpEstablishedTimeout: &tcpTimeout,
			UdpStreamTimeout:      &udpStreamTimeout,
			UdpTimeout:            &udpTimeout,
		},
	}))

	assert.Equal(t, []string{refreshedSecurityGroup}, instance.CurrentInstanceSecurityGroups())
	refreshedTCP, refreshedUDPStream, refreshedUDP := instance.GetConnectionTrackingSpec()
	assert.Equal(t, tcpTimeout, *refreshedTCP)
	assert.Equal(t, udpStreamTimeout, *refreshedUDPStream)
	assert.Equal(t, udpTimeout, *refreshedUDP)

	checkpoint := instance.BuildNodeNetworkState()
	assert.Equal(t, validNodeNetworkState(), checkpoint)
}

func TestEc2Instance_LoadFromNodeNetworkState_RejectsInvalidState(t *testing.T) {
	tests := map[string]func(*rcv1alpha1.NodeNetworkState){
		"missing instance type": func(state *rcv1alpha1.NodeNetworkState) {
			state.InstanceType = ""
		},
		"unsupported instance type": func(state *rcv1alpha1.NodeNetworkState) {
			state.InstanceType = "unsupported.large"
		},
		"invalid IPv4 CIDR": func(state *rcv1alpha1.NodeNetworkState) {
			state.SubnetCIDRBlock = "invalid"
		},
		"IPv6 CIDR in IPv4 field": func(state *rcv1alpha1.NodeNetworkState) {
			state.SubnetCIDRBlock = "2001:db8::/64"
		},
		"invalid IPv6 CIDR": func(state *rcv1alpha1.NodeNetworkState) {
			state.SubnetV6CIDRBlock = "invalid"
		},
		"IPv4 CIDR in IPv6 field": func(state *rcv1alpha1.NodeNetworkState) {
			state.SubnetV6CIDRBlock = "10.0.0.0/24"
		},
	}

	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			instance := getMockInstanceInterface()
			state := validNodeNetworkState()
			mutate(&state)

			assert.Error(t, instance.LoadFromNodeNetworkState(state, "eni-trunk"))
			assert.Empty(t, instance.RestoredTrunkENIID())
		})
	}
}

func TestEc2Instance_LoadDetailsClearsRestoredTrunk(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	instance, mockEC2API := getMockInstance(ctrl)
	assert.NoError(t, instance.LoadFromNodeNetworkState(validNodeNetworkState(), "eni-trunk"))
	mockEC2API.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2API.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)

	assert.NoError(t, instance.LoadDetails(mockEC2API))
	assert.Empty(t, instance.RestoredTrunkENIID())
}

// TestEc2Instance_LoadDetailsAgainFindsPrimaryENIWithLatestSettings runs a restore, then a cold fallback and its retry.
func TestEc2Instance_LoadDetailsAgainFindsPrimaryENIWithLatestSettings(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	instance := getMockInstanceInterface()
	mockEC2API := mock_api.NewMockEC2APIHelper(ctrl)
	assert.NoError(t, instance.LoadFromNodeNetworkState(validNodeNetworkState(), "eni-trunk"))
	tcpTimeout := int32(300)
	withConnTracking := &ec2types.Instance{
		InstanceId:       &instanceID,
		InstanceType:     instanceType,
		SubnetId:         &subnetID,
		PrivateIpAddress: &privateIPAddr,
		NetworkInterfaces: []ec2types.InstanceNetworkInterface{{
			NetworkInterfaceId: &primaryInterfaceID,
			PrivateIpAddress:   &privateIPAddr,
			Groups:             []ec2types.GroupIdentifier{{GroupId: &securityGroup3}},
			Attachment:         &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: &deviceIndex0},
			ConnectionTrackingConfiguration: &ec2types.ConnectionTrackingSpecificationResponse{
				TcpEstablishedTimeout: &tcpTimeout,
			},
		}},
	}
	gomock.InOrder(
		mockEC2API.EXPECT().GetInstanceDetails(&instanceID).Return(withConnTracking, nil),
		mockEC2API.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil),
		mockEC2API.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil),
		mockEC2API.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil),
	)

	assert.NoError(t, instance.LoadDetails(mockEC2API))
	assert.NoError(t, instance.LoadDetails(mockEC2API))

	assert.Equal(t, primaryInterfaceID, instance.PrimaryNetworkInterfaceID())
	assert.Equal(t, primaryInterfaceID, instance.BuildNodeNetworkState().PrimaryNetworkInterfaceID)
	assert.Equal(t, []string{securityGroup1, securityGroup2}, instance.CurrentInstanceSecurityGroups())
	tcp, udpStream, udp := instance.GetConnectionTrackingSpec()
	assert.Nil(t, tcp)
	assert.Nil(t, udpStream)
	assert.Nil(t, udp)
}

// TestEc2Instance_LoadDetails tests that load instance details loads all the instance details correctly by making calls
// to EC2 API Helper
func TestEc2Instance_LoadDetails(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NoError(t, err)
	assert.Equal(t, subnetID, ec2Instance.SubnetID())
	assert.Equal(t, subnetCidrBlock, ec2Instance.SubnetCidrBlock())
	assert.Equal(t, string(instanceType), ec2Instance.Type())
	assert.Equal(t, []bool{true, false, true}, ec2Instance.deviceIndexes)
	assert.Equal(t, []string{securityGroup1, securityGroup2}, ec2Instance.CurrentInstanceSecurityGroups())
	assert.Equal(t, primaryInterfaceID, ec2Instance.PrimaryNetworkInterfaceID())
	// No connection tracking config set in test data
	assert.Nil(t, ec2Instance.tcpEstablishedTimeout)
	assert.Nil(t, ec2Instance.udpStreamTimeout)
	assert.Nil(t, ec2Instance.udpTimeout)
	// The trunk cold init that follows reuses the loaded interfaces once; a later caller must describe them again.
	assert.Equal(t, nwInterfaces.NetworkInterfaces, ec2Instance.TakeNetworkInterfaces())
	assert.Nil(t, ec2Instance.TakeNetworkInterfaces())
}

// TestEc2Instance_LoadDetails_WithConnectionTracking tests that connection tracking config
// from the primary ENI is loaded correctly
func TestEc2Instance_LoadDetails_WithConnectionTracking(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	tcpTimeout := int32(300)
	udpStreamTimeout := int32(120)
	udpTimeout := int32(30)

	nwInterfacesWithConnTracking := &ec2types.Instance{
		InstanceId:       &instanceID,
		InstanceType:     instanceType,
		SubnetId:         &subnetID,
		PrivateIpAddress: &privateIPAddr,
		NetworkInterfaces: []ec2types.InstanceNetworkInterface{
			{
				NetworkInterfaceId: &primaryInterfaceID,
				PrivateIpAddress:   &privateIPAddr,
				Groups: []ec2types.GroupIdentifier{
					{GroupId: &securityGroup1},
					{GroupId: &securityGroup2},
				},
				Attachment: &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: &deviceIndex0},
				ConnectionTrackingConfiguration: &ec2types.ConnectionTrackingSpecificationResponse{
					TcpEstablishedTimeout: &tcpTimeout,
					UdpStreamTimeout:      &udpStreamTimeout,
					UdpTimeout:            &udpTimeout,
				},
			},
			{
				PrivateIpAddress: aws.String("192.168.1.2"),
				Groups:           []ec2types.GroupIdentifier{{GroupId: &securityGroup3}},
				Attachment:       &ec2types.InstanceNetworkInterfaceAttachment{DeviceIndex: &deviceIndex2},
			},
		},
	}

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfacesWithConnTracking, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NoError(t, err)
	assert.Equal(t, &tcpTimeout, ec2Instance.tcpEstablishedTimeout)
	assert.Equal(t, &udpStreamTimeout, ec2Instance.udpStreamTimeout)
	assert.Equal(t, &udpTimeout, ec2Instance.udpTimeout)

	// Verify via the public getter too
	gotTcp, gotUdpStream, gotUdp := ec2Instance.GetConnectionTrackingSpec()
	assert.Equal(t, &tcpTimeout, gotTcp)
	assert.Equal(t, &udpStreamTimeout, gotUdpStream)
	assert.Equal(t, &udpTimeout, gotUdp)
}

// TestEc2Instance_LoadDetails_InstanceDetailsIsNull tests error is returned if the instance details
// response from EC2 API is null
func TestEc2Instance_LoadDetails_InstanceDetailsIsNull(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nil, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NotNil(t, err)
	assert.NotErrorIs(t, err, ErrInstanceTerminated)
}

// TestEc2Instance_LoadDetails_InstanceDetails_SubnetID_IsNull tests error is returned if the instance
// is not details null but the subnet is nil
func TestEc2Instance_LoadDetails_InstanceDetails_SubnetID_IsNull(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(&ec2types.Instance{}, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NotNil(t, err)
	// No subnet but no terminated state either: not classified as terminated, keeps the retry path.
	assert.NotErrorIs(t, err, ErrInstanceTerminated)
}

// TestEc2Instance_LoadDetails_InstanceSubnet_IsNull tests error is returned if the instance subnet
// response from EC2 API is null
func TestEc2Instance_LoadDetails_InstanceSubnet_IsNull(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(nil, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NotNil(t, err)
}

// TestEc2Instance_LoadDetails_InstanceSubnet_CidrBlock_IsNull tests error is returned if the instance
// subnet CIDR Block from GetSubnet response from EC2 API is null
func TestEc2Instance_LoadDetails_InstanceSubnet_CidrBlock_IsNull(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&ec2types.Subnet{}, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NotNil(t, err)
}

// TestEc2Instance_LoadDetails_SubnetPreLoaded if the subnet is already loaded it's not set to the value of the instance's
// subnet
func TestEc2Instance_LoadDetails_SubnetPreLoaded(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)
	customNWSubnetID := "custom-networking"
	customNWSecurityGroups := []string{"sg-1"}
	customNWSubnetCidr := "192.2.0.0/24"

	// Set the instance subnet ID and CIDR block
	ec2Instance.instanceSubnetID = subnetID
	ec2Instance.instanceSubnetCidrBlock = subnetCidrBlock

	// Set the custom networking subnet ID and CIDR block
	ec2Instance.newCustomNetworkingSubnetID = customNWSubnetID
	ec2Instance.newCustomNetworkingSecurityGroups = customNWSecurityGroups

	customSubnet := &ec2types.Subnet{CidrBlock: &customNWSubnetCidr}

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&customNWSubnetID).Return(customSubnet, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NoError(t, err)
	assert.Equal(t, customNWSubnetID, ec2Instance.currentSubnetID)
	assert.Equal(t, customNWSecurityGroups, ec2Instance.currentInstanceSecurityGroups)
	assert.Equal(t, customNWSubnetCidr, ec2Instance.currentSubnetCIDRBlock)
}

// TestEc2Instance_LoadDetails_ErrInstanceDetails tests that if error is returned in loading instance details then the
// operation fails
func TestEc2Instance_LoadDetails_ErrInstanceDetails(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nil, mockError)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.Error(t, mockError, err)
}

// TestEc2Instance_LoadDetails_ErrGetSubnet tests that if error is returned in loading subnet details then the
// operation fails
func TestEc2Instance_LoadDetails_ErrGetSubnet(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(nil, mockError)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.Error(t, mockError, err)
}

// TestEc2Instance_LoadDetails_InstanceENILimitNotFound tests that the instance ENI limit is not found then the operation
// fails
func TestEc2Instance_LoadDetails_InstanceENILimitNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	unsupportedInstance := ec2types.InstanceType("c5.xlarge-2")

	nwInterfaces.InstanceType = unsupportedInstance

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NotNil(t, err)
	// ensure the expected error is returned to trigger a node event
	assert.ErrorIs(t, err, utils.ErrNotFound)

	// Clean up
	nwInterfaces.InstanceType = instanceType
}

// TestEc2Instance_GetHighestUnusedDeviceIndex tests that if a free index exists, it is returned
func TestEc2Instance_GetHighestUnusedDeviceIndex(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, _ := getMockInstance(ctrl)
	ec2Instance.deviceIndexes = []bool{true, false, true}

	index, err := ec2Instance.GetHighestUnusedDeviceIndex()
	assert.NoError(t, err)
	assert.Equal(t, int32(1), index)
}

// TestEc2Instance_GetHighestUnusedDeviceIndex_NoFreeIndex tests that error is returned if no free index exists
func TestEc2Instance_GetHighestUnusedDeviceIndex_NoFreeIndex(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, _ := getMockInstance(ctrl)
	ec2Instance.deviceIndexes = []bool{true, true, true}

	_, err := ec2Instance.GetHighestUnusedDeviceIndex()
	assert.NotNil(t, err)
}

// TestEc2Instance_FreeDeviceIndex tests that index is freed after making the call
func TestEc2Instance_FreeDeviceIndex(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, _ := getMockInstance(ctrl)
	ec2Instance.deviceIndexes = []bool{true, true, true}

	indexToFree := int32(2)
	ec2Instance.FreeDeviceIndex(indexToFree)

	assert.False(t, ec2Instance.deviceIndexes[2])
}

// TestEc2Instance_E2E tests end to end workflow of loading the instance details and then assigning a free index and
// finally releasing a used device index
func TestEc2Instance_E2E(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)

	// Assert no error on loading the instance details
	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NoError(t, err)

	// Check index is not used, assign index and verify index is used now
	assert.False(t, ec2Instance.deviceIndexes[1])
	index, err := ec2Instance.GetHighestUnusedDeviceIndex()
	assert.NoError(t, err)
	assert.Equal(t, int32(1), index)
	assert.True(t, ec2Instance.deviceIndexes[1])

	// Check index is used and then free that index
	assert.True(t, ec2Instance.deviceIndexes[1])
	ec2Instance.FreeDeviceIndex(deviceIndex0)
	assert.False(t, ec2Instance.deviceIndexes[deviceIndex0])
}

// Tests instance details when custom networking is incorrectly configured- missing security groups
func TestEc2Instance_LoadDetails_InvalidCustomNetworkingConfiguration(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ec2Instance, mockEC2ApiHelper := getMockInstance(ctrl)

	// Set the instance subnet ID and CIDR block
	ec2Instance.instanceSubnetID = subnetID
	ec2Instance.instanceSubnetCidrBlock = subnetCidrBlock

	// Set the custom networking subnet ID and CIDR block
	customNWSubnetID := "custom-networking"
	ec2Instance.newCustomNetworkingSubnetID = customNWSubnetID
	ec2Instance.newCustomNetworkingSecurityGroups = []string{}

	customNWSubnetCidr := "192.2.0.0/24"
	customSubnet := &ec2types.Subnet{CidrBlock: &customNWSubnetCidr}

	mockEC2ApiHelper.EXPECT().GetInstanceDetails(&instanceID).Return(nwInterfaces, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&subnetID).Return(&subnet, nil)
	mockEC2ApiHelper.EXPECT().GetSubnet(&customNWSubnetID).Return(customSubnet, nil)

	err := ec2Instance.LoadDetails(mockEC2ApiHelper)
	assert.NoError(t, err)
	assert.Equal(t, customNWSubnetID, ec2Instance.currentSubnetID)
	// Expect the primary network interface security groups when ENIConfig SG is missing
	assert.Equal(t, []string{securityGroup1, securityGroup2}, ec2Instance.currentInstanceSecurityGroups)
	assert.Equal(t, customNWSubnetCidr, ec2Instance.currentSubnetCIDRBlock)
}

func TestEc2Instance_BuildNodeNetworkState(t *testing.T) {
	ec2Instance := ec2Instance{
		instanceID:                "i-0123456789abcdef0",
		instanceType:              "c5.large",
		instanceSubnetID:          "subnet-0123456789abcdef0",
		instanceSubnetCidrBlock:   "10.0.0.0/24",
		instanceSubnetV6CidrBlock: "2001:db8::/64",
		primaryENIID:              "eni-0123456789abcdef0",
		currentSubnetID:           "subnet-0fedcba9876543210",
		currentSubnetCIDRBlock:    "10.1.0.0/24",
		currentInstanceSecurityGroups: []string{
			"sg-0fedcba9876543210",
		},
	}

	state := ec2Instance.BuildNodeNetworkState()

	assert.Equal(t, "i-0123456789abcdef0", state.InstanceID)
	assert.Equal(t, "c5.large", state.InstanceType)
	assert.Equal(t, "subnet-0123456789abcdef0", state.SubnetID)
	assert.Equal(t, "10.0.0.0/24", state.SubnetCIDRBlock)
	assert.Equal(t, "2001:db8::/64", state.SubnetV6CIDRBlock)
	assert.Equal(t, "eni-0123456789abcdef0", state.PrimaryNetworkInterfaceID)
}
