package instance

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fullVM returns a VM whose every vm.VM-sourced projection field is populated,
// so a projection either carries each through or deliberately drops it.
func fullVM(status vm.InstanceState) *vm.VM {
	return &vm.VM{
		ID:     "i-abc123",
		Status: status,
		Instance: &ec2.Instance{
			InstanceId:       aws.String("i-abc123"),
			PrivateIpAddress: aws.String("10.0.0.5"),
		},
		AccountID:             "123456789012",
		PublicIP:              "203.0.113.7",
		PlacementGroupName:    "pg-1",
		IamInstanceProfileArn: "arn:aws:iam::123456789012:instance-profile/role",
		CapacityReservationId: "cr-1",
		InstanceLifecycle:     "spot",
		SpotInstanceRequestId: "sir-1",
	}
}

// runningCfg is the projection the running describe path passes.
func runningCfg() InstanceProjection {
	return InstanceProjection{
		Region:                "us-east-1",
		DNSBaseDomain:         "example.com",
		DNSInternalDomain:     "compute.internal",
		AZ:                    "us-east-1a",
		IncludeRuntimeNetwork: true,
		FallbackStateName:     "pending",
	}
}

// stoppedCfg is the projection the stopped/terminated KV path passes.
func stoppedCfg(code int64, name string) InstanceProjection {
	return InstanceProjection{
		Region:            "us-east-1",
		DNSBaseDomain:     "example.com",
		DNSInternalDomain: "compute.internal",
		AZ:                "us-east-1a",
		FallbackStateCode: code,
		FallbackStateName: name,
	}
}

func TestProjectInstance_RunningProjectsAllFields(t *testing.T) {
	got, mapped := ProjectInstance(fullVM(vm.StateRunning), runningCfg())

	require.True(t, mapped)
	assert.Equal(t, int64(16), aws.Int64Value(got.State.Code))
	assert.Equal(t, "running", aws.StringValue(got.State.Name))

	// Runtime network is present for a running instance.
	assert.Equal(t, "203.0.113.7", aws.StringValue(got.PublicIpAddress))
	assert.NotEmpty(t, aws.StringValue(got.PublicDnsName))
	assert.NotEmpty(t, aws.StringValue(got.PrivateDnsName))

	require.NotNil(t, got.Placement)
	assert.Equal(t, "pg-1", aws.StringValue(got.Placement.GroupName))
	assert.Equal(t, "us-east-1a", aws.StringValue(got.Placement.AvailabilityZone))

	require.NotNil(t, got.IamInstanceProfile)
	assert.Equal(t, "arn:aws:iam::123456789012:instance-profile/role", aws.StringValue(got.IamInstanceProfile.Arn))
	// Id is left for the gateway to resolve post-aggregation.
	assert.Nil(t, got.IamInstanceProfile.Id)

	assert.Equal(t, "cr-1", aws.StringValue(got.CapacityReservationId))
	require.NotNil(t, got.CapacityReservationSpecification)

	assert.Equal(t, "spot", aws.StringValue(got.InstanceLifecycle))
	assert.Equal(t, "sir-1", aws.StringValue(got.SpotInstanceRequestId))
}

// TestProjectInstance_StoppedRetainsPlacementAndSpot is the direct bug fix:
// Placement and Spot lineage survive a stop, while the runtime network and the
// capacity reservation — all released by AWS on stop — do not.
func TestProjectInstance_StoppedRetainsPlacementAndSpot(t *testing.T) {
	got, mapped := ProjectInstance(fullVM(vm.StateStopped), stoppedCfg(80, "stopped"))

	require.True(t, mapped)
	assert.Equal(t, "stopped", aws.StringValue(got.State.Name))

	// Retained across the stop.
	require.NotNil(t, got.Placement)
	assert.Equal(t, "pg-1", aws.StringValue(got.Placement.GroupName))
	assert.Equal(t, "spot", aws.StringValue(got.InstanceLifecycle))
	assert.Equal(t, "sir-1", aws.StringValue(got.SpotInstanceRequestId))

	// The private name survives a stop; the public one reads "" once the
	// address is released, as AWS reports it.
	assert.Equal(t, "ip-10-0-0-5.us-east-1.compute.internal", aws.StringValue(got.PrivateDnsName))
	require.NotNil(t, got.PublicDnsName)
	assert.Empty(t, *got.PublicDnsName)

	// Released on stop, so never projected onto a stopped instance.
	assert.Nil(t, got.PublicIpAddress)
	assert.Nil(t, got.CapacityReservationId)
	assert.Equal(t, &ec2.CapacityReservationSpecificationResponse{
		CapacityReservationPreference: aws.String(ec2.CapacityReservationPreferenceOpen),
	}, got.CapacityReservationSpecification)
}

// A terminated instance has given up its interfaces, volumes and addresses, so
// AWS reports them empty and omits the fields derived from them, while the
// reason the customer terminated it stays.
func TestProjectInstance_TerminatedDropsNetworkAndDevices(t *testing.T) {
	v := fullVM(vm.StateTerminated)
	v.Instance.SubnetId = aws.String("subnet-1")
	v.Instance.VpcId = aws.String("vpc-1")
	v.Instance.BlockDeviceMappings = []*ec2.InstanceBlockDeviceMapping{{DeviceName: aws.String("/dev/xvda")}}
	v.Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{{NetworkInterfaceId: aws.String("eni-1")}}
	v.Instance.SecurityGroups = []*ec2.GroupIdentifier{{GroupId: aws.String("sg-1")}}
	v.Instance.StateReason = &ec2.StateReason{Code: aws.String("Client.UserInitiatedShutdown")}

	got, _ := ProjectInstance(v, stoppedCfg(48, "terminated"))

	assert.Equal(t, "terminated", aws.StringValue(got.State.Name))
	require.NotNil(t, got.PrivateDnsName)
	assert.Empty(t, *got.PrivateDnsName)
	require.NotNil(t, got.PublicDnsName)
	assert.Empty(t, *got.PublicDnsName)
	assert.Nil(t, got.PrivateIpAddress)
	assert.Nil(t, got.SubnetId)
	assert.Nil(t, got.VpcId)
	assert.Nil(t, got.SourceDestCheck)
	assert.NotNil(t, got.BlockDeviceMappings)
	assert.Empty(t, got.BlockDeviceMappings)
	assert.NotNil(t, got.NetworkInterfaces)
	assert.Empty(t, got.NetworkInterfaces)
	assert.NotNil(t, got.SecurityGroups)
	assert.Empty(t, got.SecurityGroups)
	assert.Equal(t, "Client.UserInitiatedShutdown", aws.StringValue(got.StateReason.Code))

	// The stored record keeps them: only the projection drops them.
	assert.Equal(t, "10.0.0.5", aws.StringValue(v.Instance.PrivateIpAddress))
	assert.Len(t, v.Instance.NetworkInterfaces, 1)
}

// TestProjectInstance_ProjectsAZWithoutPlacementGroup is the direct bug fix: an
// ordinary instance is in no placement group, and it used to get no Placement at
// all — so describe-instances reported a null AZ for every normal instance.
func TestProjectInstance_ProjectsAZWithoutPlacementGroup(t *testing.T) {
	cfgs := map[string]InstanceProjection{
		"running": runningCfg(),
		"stopped": stoppedCfg(80, "stopped"),
	}

	for name, cfg := range cfgs {
		t.Run(name, func(t *testing.T) {
			v := fullVM(vm.StateRunning)
			v.PlacementGroupName = ""

			got, _ := ProjectInstance(v, cfg)

			require.NotNil(t, got.Placement)
			assert.Equal(t, "us-east-1a", aws.StringValue(got.Placement.AvailabilityZone))
			require.NotNil(t, got.Placement.GroupName)
			assert.Empty(t, *got.Placement.GroupName)
			assert.Equal(t, ec2.TenancyDefault, aws.StringValue(got.Placement.Tenancy))
		})
	}
}

// TestProjectInstance_PlacementRetainsLaunchFields covers a Placement already on
// the stored instance: the projection stamps the AZ onto a copy, leaving the
// launch-time fields intact and the stored instance untouched.
func TestProjectInstance_PlacementRetainsLaunchFields(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.PlacementGroupName = ""
	v.Instance.Placement = &ec2.Placement{Tenancy: aws.String("default")}

	got, _ := ProjectInstance(v, runningCfg())

	require.NotNil(t, got.Placement)
	assert.Equal(t, "default", aws.StringValue(got.Placement.Tenancy))
	assert.Equal(t, "us-east-1a", aws.StringValue(got.Placement.AvailabilityZone))
	assert.Nil(t, v.Instance.Placement.AvailabilityZone,
		"the stored Placement is shared with the VM record, so it must be copied before it is stamped")
}

// TestProjectInstance_EmptyIamArnClearsStaleProfile guards the auto-clear: an
// empty ARN on the VM record must wipe any profile left on the stored instance.
func TestProjectInstance_EmptyIamArnClearsStaleProfile(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.IamInstanceProfileArn = ""
	v.Instance.IamInstanceProfile = &ec2.IamInstanceProfile{Arn: aws.String("arn:aws:iam::123456789012:instance-profile/stale")}

	got, _ := ProjectInstance(v, runningCfg())

	assert.Nil(t, got.IamInstanceProfile)
}

// TestProjectInstance_UnmappedStatusUsesFallback covers a stored status with no
// EC2 equivalent: the caller's fallback labels it and stateMapped reports the gap.
func TestProjectInstance_UnmappedStatusUsesFallback(t *testing.T) {
	got, mapped := ProjectInstance(fullVM(vm.InstanceState("weird-status")), stoppedCfg(48, "terminated"))

	assert.False(t, mapped)
	assert.Equal(t, int64(48), aws.Int64Value(got.State.Code))
	assert.Equal(t, "terminated", aws.StringValue(got.State.Name))
}

// TestProjectInstance_DoesNotMutateSource confirms the projection writes only to
// its fresh copy, never back to the stored vm.VM.Instance shared under the lock.
func TestProjectInstance_DoesNotMutateSource(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("eni-1"),
		Attachment:         &ec2.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int64(0)},
	}}

	_, _ = ProjectInstance(v, runningCfg())

	assert.Nil(t, v.Instance.PublicIpAddress)
	assert.Nil(t, v.Instance.State)
	assert.Nil(t, v.Instance.Placement)
	assert.Nil(t, v.Instance.SourceDestCheck)
	assert.Nil(t, v.Instance.NetworkInterfaces[0].SourceDestCheck,
		"the interfaces are shared with the stored instance, so they must be copied before they are stamped")
	assert.Nil(t, v.Instance.NetworkInterfaces[0].Association,
		"the interfaces are shared with the stored instance, so the new Association must not be written back onto it")
}

// An unset check reads as true: the Terraform provider reads it off the
// primary interface against a schema that defaults it to true.
func TestProjectInstance_ReportsSourceDestCheckEnabled(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{
		{NetworkInterfaceId: aws.String("eni-1"), Attachment: &ec2.InstanceNetworkInterfaceAttachment{
			DeviceIndex: aws.Int64(0),
		}},
		{NetworkInterfaceId: aws.String("eni-2")},
	}

	got, _ := ProjectInstance(v, runningCfg())

	assert.True(t, aws.BoolValue(got.SourceDestCheck))
	require.Len(t, got.NetworkInterfaces, 2)
	for _, nic := range got.NetworkInterfaces {
		assert.True(t, aws.BoolValue(nic.SourceDestCheck), aws.StringValue(nic.NetworkInterfaceId))
	}
}

// A disabled check stored on the instance record is reported, per interface.
func TestProjectInstance_ReportsStoredSourceDestCheck(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.Instance.SourceDestCheck = aws.Bool(false)
	v.Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{
		{NetworkInterfaceId: aws.String("eni-1"), SourceDestCheck: aws.Bool(false)},
		{NetworkInterfaceId: aws.String("eni-2")},
	}

	got, _ := ProjectInstance(v, runningCfg())

	assert.False(t, aws.BoolValue(got.SourceDestCheck))
	assert.False(t, aws.BoolValue(got.NetworkInterfaces[0].SourceDestCheck))
	assert.True(t, aws.BoolValue(got.NetworkInterfaces[1].SourceDestCheck))
	got.NetworkInterfaces[0].SourceDestCheck = aws.Bool(true)
	assert.False(t, aws.BoolValue(v.Instance.NetworkInterfaces[0].SourceDestCheck), "the stored interface is not shared")
}

// TestProjectInstance_PathsAgreeOnRetainedFields is the regression guard that
// would have caught the original drift: for one vm.VM, the fields AWS keeps
// across a stop must be identical whether projected by the running path or the
// stopped path. The running-only fields must, conversely, differ.
func TestProjectInstance_PathsAgreeOnRetainedFields(t *testing.T) {
	v := fullVM(vm.StateStopped)

	running, _ := ProjectInstance(v, runningCfg())
	stopped, _ := ProjectInstance(v, stoppedCfg(80, "stopped"))

	// Retained-field set must match across both paths.
	assert.Equal(t, running.Placement, stopped.Placement)
	assert.Equal(t, running.InstanceLifecycle, stopped.InstanceLifecycle)
	assert.Equal(t, running.SpotInstanceRequestId, stopped.SpotInstanceRequestId)
	assert.Equal(t, running.IamInstanceProfile, stopped.IamInstanceProfile)

	// Runtime-only fields are intentionally path-specific.
	assert.NotEqual(t, running.PublicIpAddress, stopped.PublicIpAddress)
	assert.NotEqual(t, running.CapacityReservationId, stopped.CapacityReservationId)

	// EnclaveOptions is launch configuration, not runtime network state, so it
	// must be present and identical on both paths.
	require.NotNil(t, running.EnclaveOptions)
	require.NotNil(t, stopped.EnclaveOptions)
	assert.Equal(t, running.EnclaveOptions, stopped.EnclaveOptions)
	assert.False(t, aws.BoolValue(stopped.EnclaveOptions.Enabled))
}

// TestProjectInstance_PrimaryNICAssociation covers the force-new
// associate_public_ip_address regression: Terraform reads it off the primary
// interface, so an instance with a public IP must report an Association there.
func TestProjectInstance_PrimaryNICAssociation(t *testing.T) {
	newNICs := func() []*ec2.InstanceNetworkInterface {
		return []*ec2.InstanceNetworkInterface{
			{
				NetworkInterfaceId: aws.String("eni-primary"),
				Attachment:         &ec2.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int64(0)},
			},
			{
				NetworkInterfaceId: aws.String("eni-secondary"),
				Attachment:         &ec2.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int64(1)},
			},
		}
	}

	t.Run("running with public IP stamps the primary NIC only", func(t *testing.T) {
		v := fullVM(vm.StateRunning)
		v.Instance.NetworkInterfaces = newNICs()

		got, _ := ProjectInstance(v, runningCfg())

		require.Len(t, got.NetworkInterfaces, 2)
		primary := got.NetworkInterfaces[0]
		secondary := got.NetworkInterfaces[1]

		require.NotNil(t, primary.Association)
		assert.Equal(t, "203.0.113.7", aws.StringValue(primary.Association.PublicIp))
		assert.Equal(t, aws.StringValue(got.PublicDnsName), aws.StringValue(primary.Association.PublicDnsName))
		assert.NotEmpty(t, aws.StringValue(primary.Association.PublicDnsName))
		assert.Equal(t, "123456789012", aws.StringValue(primary.Association.IpOwnerId))

		assert.Nil(t, secondary.Association)
	})

	t.Run("IncludeRuntimeNetwork off leaves Association unset", func(t *testing.T) {
		v := fullVM(vm.StateStopped)
		v.Instance.NetworkInterfaces = newNICs()

		got, _ := ProjectInstance(v, stoppedCfg(80, "stopped"))

		require.Len(t, got.NetworkInterfaces, 2)
		assert.Nil(t, got.NetworkInterfaces[0].Association)
		assert.Nil(t, got.NetworkInterfaces[1].Association)
	})

	t.Run("no public IP leaves Association unset", func(t *testing.T) {
		v := fullVM(vm.StateRunning)
		v.PublicIP = ""
		v.Instance.NetworkInterfaces = newNICs()

		got, _ := ProjectInstance(v, runningCfg())

		require.Len(t, got.NetworkInterfaces, 2)
		assert.Nil(t, got.NetworkInterfaces[0].Association)
	})
}

// An interface stored without the launch-time fields still reports the ones
// projected at describe time, and its PrivateIpAddresses entry carries the association only while the
// public address is held.
func TestProjectInstance_InterfaceFields(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.Instance.NetworkInterfaces = []*ec2.InstanceNetworkInterface{{
		NetworkInterfaceId: aws.String("eni-primary"),
		PrivateIpAddress:   aws.String("10.0.0.5"),
		Attachment:         &ec2.InstanceNetworkInterfaceAttachment{DeviceIndex: aws.Int64(0)},
	}}

	running, _ := ProjectInstance(v, runningCfg())
	stopped, _ := ProjectInstance(v, stoppedCfg(80, "stopped"))

	nic := running.NetworkInterfaces[0]
	assert.Equal(t, "interface", aws.StringValue(nic.InterfaceType))
	assert.Equal(t, "123456789012", aws.StringValue(nic.OwnerId))
	require.NotNil(t, nic.Description)
	assert.Empty(t, *nic.Description)
	require.NotNil(t, nic.Attachment.NetworkCardIndex)
	assert.Equal(t, int64(0), *nic.Attachment.NetworkCardIndex)
	require.Len(t, nic.PrivateIpAddresses, 1)
	assert.True(t, aws.BoolValue(nic.PrivateIpAddresses[0].Primary))
	assert.Equal(t, "10.0.0.5", aws.StringValue(nic.PrivateIpAddresses[0].PrivateIpAddress))
	require.NotNil(t, nic.PrivateIpAddresses[0].Association)
	assert.Equal(t, "203.0.113.7", aws.StringValue(nic.PrivateIpAddresses[0].Association.PublicIp))

	require.Len(t, stopped.NetworkInterfaces[0].PrivateIpAddresses, 1)
	assert.Nil(t, stopped.NetworkInterfaces[0].PrivateIpAddresses[0].Association)

	assert.Nil(t, v.Instance.NetworkInterfaces[0].Attachment.NetworkCardIndex,
		"the attachment is shared with the stored instance and must be copied before it is stamped")
}

// TestProjectInstance_AWSDescribeFields pins the members a recorded AWS
// DescribeInstances returns on every instance, running or stopped, for a
// Linux/UNIX instance launched from a uefi-preferred AMI without a public IP.
func TestProjectInstance_AWSDescribeFields(t *testing.T) {
	for name, cfg := range map[string]InstanceProjection{
		"running": runningCfg(),
		"stopped": stoppedCfg(80, "stopped"),
	} {
		t.Run(name, func(t *testing.T) {
			v := fullVM(vm.StateRunning)
			v.PublicIP = ""
			v.PlacementGroupName = ""
			v.CapacityReservationId = ""
			v.BootMode = ec2.BootModeValuesUefiPreferred
			v.InstanceType = "t3.micro"
			v.RunInstancesInput = &ec2.RunInstancesInput{ClientToken: aws.String("09bead7a-de9d-439c-9682-b4f79eaa56ca")}

			got, _ := ProjectInstance(v, cfg)

			assert.Equal(t, "uefi-preferred", aws.StringValue(got.BootMode))
			assert.Equal(t, "uefi", aws.StringValue(got.CurrentInstanceBootMode))
			assert.Equal(t, &ec2.CapacityReservationSpecificationResponse{
				CapacityReservationPreference: aws.String("open"),
			}, got.CapacityReservationSpecification)
			assert.Equal(t, "09bead7a-de9d-439c-9682-b4f79eaa56ca", aws.StringValue(got.ClientToken))
			assert.Equal(t, &ec2.CpuOptions{CoreCount: aws.Int64(2), ThreadsPerCore: aws.Int64(1)}, got.CpuOptions)
			require.NotNil(t, got.EbsOptimized)
			assert.False(t, *got.EbsOptimized)
			assert.Equal(t, &ec2.HibernationOptions{Configured: aws.Bool(false)}, got.HibernationOptions)
			assert.Equal(t, "xen", aws.StringValue(got.Hypervisor))
			assert.Equal(t, &ec2.InstanceMaintenanceOptions{AutoRecovery: aws.String("default")}, got.MaintenanceOptions)
			require.NotNil(t, got.Placement.GroupName)
			assert.Empty(t, *got.Placement.GroupName)
			assert.Equal(t, "default", aws.StringValue(got.Placement.Tenancy))
			assert.Equal(t, &ec2.PrivateDnsNameOptionsResponse{
				HostnameType:                    aws.String("ip-name"),
				EnableResourceNameDnsARecord:    aws.Bool(false),
				EnableResourceNameDnsAAAARecord: aws.Bool(false),
			}, got.PrivateDnsNameOptions)
			require.NotNil(t, got.PublicDnsName)
			assert.Empty(t, *got.PublicDnsName)
			assert.Equal(t, "hvm", aws.StringValue(got.VirtualizationType))
		})
	}
}

// AWS reports StateTransitionReason as "" while an instance runs.
func TestProjectInstance_RunningStateTransitionReasonEmpty(t *testing.T) {
	got, _ := ProjectInstance(fullVM(vm.StateRunning), runningCfg())

	require.NotNil(t, got.StateTransitionReason)
	assert.Empty(t, *got.StateTransitionReason)
}

// The current boot mode follows the firmware the guest boots: legacy BIOS for an
// AMI without a UEFI boot mode, and none reported as the AMI's own boot mode.
func TestProjectInstance_LegacyBootMode(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.BootMode = ""

	got, _ := ProjectInstance(v, runningCfg())

	assert.Nil(t, got.BootMode)
	assert.Equal(t, ec2.InstanceBootModeValuesLegacyBios, aws.StringValue(got.CurrentInstanceBootMode))
	require.NotNil(t, got.ClientToken)
	assert.Empty(t, *got.ClientToken)
}

// A launch that opted out of capacity reservations reports that preference.
func TestProjectInstance_RequestedCapacityReservationPreference(t *testing.T) {
	v := fullVM(vm.StateRunning)
	v.CapacityReservationId = ""
	v.RunInstancesInput = &ec2.RunInstancesInput{
		CapacityReservationSpecification: &ec2.CapacityReservationSpecification{
			CapacityReservationPreference: aws.String(ec2.CapacityReservationPreferenceNone),
		},
	}

	got, _ := ProjectInstance(v, runningCfg())

	assert.Equal(t, ec2.CapacityReservationPreferenceNone,
		aws.StringValue(got.CapacityReservationSpecification.CapacityReservationPreference))
}

// TestProjectInstance_EnclaveOptionsAlwaysDisabled covers the permanent
// enclave_options {} Terraform diff: AWS always reports the block, and
// Spinifex never enables it, on both the running and the stopped/KV paths.
func TestProjectInstance_EnclaveOptionsAlwaysDisabled(t *testing.T) {
	running, _ := ProjectInstance(fullVM(vm.StateRunning), runningCfg())
	stopped, _ := ProjectInstance(fullVM(vm.StateStopped), stoppedCfg(80, "stopped"))

	require.NotNil(t, running.EnclaveOptions)
	assert.False(t, aws.BoolValue(running.EnclaveOptions.Enabled))

	require.NotNil(t, stopped.EnclaveOptions)
	assert.False(t, aws.BoolValue(stopped.EnclaveOptions.Enabled))
}

// TestProjectInstance_EnaSupportAlwaysTrue covers DescribeInstances agreeing
// with DescribeInstanceAttribute, including for a stored instance that
// predates the field and one that carries a stale false.
func TestProjectInstance_EnaSupportAlwaysTrue(t *testing.T) {
	stale := fullVM(vm.StateRunning)
	stale.Instance.EnaSupport = aws.Bool(false)

	tests := []struct {
		name string
		vm   *vm.VM
		cfg  InstanceProjection
	}{
		{"running", fullVM(vm.StateRunning), runningCfg()},
		{"stopped", fullVM(vm.StateStopped), stoppedCfg(80, "stopped")},
		{"stale", stale, runningCfg()},
	}
	for _, tt := range tests {
		got, _ := ProjectInstance(tt.vm, tt.cfg)
		require.NotNil(t, got.EnaSupport, tt.name)
		assert.True(t, *got.EnaSupport, tt.name)
	}
}

func TestParseInstanceIDFilter(t *testing.T) {
	tests := []struct {
		name    string
		ids     []*string
		want    map[string]bool
		wantErr bool
	}{
		{
			name: "valid i- IDs",
			ids:  []*string{aws.String("i-aaa"), aws.String("i-bbb")},
			want: map[string]bool{"i-aaa": true, "i-bbb": true},
		},
		{
			name:    "malformed ID rejected",
			ids:     []*string{aws.String("not-an-id")},
			wantErr: true,
		},
		{
			name:    "empty string rejected as malformed",
			ids:     []*string{aws.String("")},
			wantErr: true,
		},
		{
			name: "nil entries skipped",
			ids:  []*string{nil, aws.String("i-aaa"), nil},
			want: map[string]bool{"i-aaa": true},
		},
		{
			name: "empty input yields empty filter",
			ids:  nil,
			want: map[string]bool{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseInstanceIDFilter(tt.ids)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, awserrors.ErrorInvalidInstanceIDMalformed, err.Error())
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
