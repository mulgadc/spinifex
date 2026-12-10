package discover

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// IAMAPI is the part of the IAM client that discovery calls.
type IAMAPI interface {
	GetInstanceProfile(context.Context, *iam.GetInstanceProfileInput, ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error)
	GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	ListRolePolicies(context.Context, *iam.ListRolePoliciesInput, ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error)
	GetRolePolicy(context.Context, *iam.GetRolePolicyInput, ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error)
	ListAttachedRolePolicies(context.Context, *iam.ListAttachedRolePoliciesInput, ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error)
	GetPolicy(context.Context, *iam.GetPolicyInput, ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	GetPolicyVersion(context.Context, *iam.GetPolicyVersionInput, ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error)
}

var _ IAMAPI = (*iam.Client)(nil)

// Clients are the AWS service clients of a discovery-role session.
type Clients struct {
	EC2 *ec2.Client
	ELB *elb.Client
	IAM IAMAPI
	S3  *s3.Client
	STS *sts.Client
}

// NewClients builds the clients from one AWS configuration.
func NewClients(cfg aws.Config) Clients {
	return Clients{
		EC2: ec2.NewFromConfig(cfg),
		ELB: elb.NewFromConfig(cfg),
		IAM: iam.NewFromConfig(cfg),
		S3:  s3.NewFromConfig(cfg),
		STS: sts.NewFromConfig(cfg),
	}
}

// Selector limits discovery to resources that carry one tag. An empty key
// selects every VPC that is not a default VPC.
type Selector struct {
	TagKey   string
	TagValue string
}

// String is the selector in the form the console shows.
func (s Selector) String() string {
	if s.TagKey == "" {
		return "all non-default VPCs"
	}
	return "tag:" + s.TagKey + "=" + s.TagValue
}

// ParseSelector reads "Key=Value". An empty string selects everything.
func ParseSelector(s string) (Selector, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Selector{}, nil
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return Selector{}, fmt.Errorf("selector %q has a control character", s)
	}
	k, v, ok := strings.Cut(s, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return Selector{}, fmt.Errorf("selector %q is not Key=Value", s)
	}
	return Selector{TagKey: strings.TrimSpace(k), TagValue: strings.TrimSpace(v)}, nil
}

// Progress receives the running count of each kind as discovery finds it.
type Progress func(counts map[string]int)

type iamTag = iamtypes.Tag

type enumerator struct {
	c        Clients
	region   string
	sel      Selector
	m        *Map
	calls    int
	progress Progress
}

// Enumerate reads the workload in region. Calls that fail are recorded as
// findings; a failure of a call that the map cannot do without is returned.
func Enumerate(ctx context.Context, c Clients, region string, sel Selector, progress Progress) (*Map, error) {
	start := time.Now()
	e := &enumerator{c: c, region: region, sel: sel, m: &Map{}, progress: progress}
	if err := e.run(ctx); err != nil {
		return nil, err
	}
	e.m.Source.Region = region
	e.m.Source.Selector = sel.String()
	e.m.Source.APICalls = e.calls
	e.m.Source.Seconds = float64(time.Since(start).Milliseconds()) / 1000
	return e.m, nil
}

func tagMap[T any](tags []T, kv func(T) (string, string)) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		k, v := kv(t)
		if strings.HasPrefix(k, "aws:") {
			continue
		}
		out[k] = v
	}
	return out
}

func ec2Tags(tags []ec2types.Tag) map[string]string {
	return tagMap(tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
}

func (e *enumerator) add(r Resource) {
	if r.Name == "" {
		r.Name = r.Tags["Name"]
	}
	e.m.Resources = append(e.m.Resources, r)
	if e.progress != nil {
		e.progress(e.m.Counts())
	}
}

func (e *enumerator) link(from, to, typ, detail string) {
	if from == "" || to == "" {
		return
	}
	e.m.Links = append(e.m.Links, Link{From: from, To: to, Type: typ, Detail: detail})
}

func (e *enumerator) finding(call string, err error) {
	e.m.Findings = append(e.m.Findings, Finding{Call: call, Error: err.Error()})
}

func (e *enumerator) selected(tags map[string]string) bool {
	return e.sel.TagKey == "" || tags[e.sel.TagKey] == e.sel.TagValue
}

func (e *enumerator) tagFilter() []ec2types.Filter {
	if e.sel.TagKey == "" {
		return nil
	}
	return []ec2types.Filter{{Name: aws.String("tag:" + e.sel.TagKey), Values: []string{e.sel.TagValue}}}
}

func filter(name string, values ...string) ec2types.Filter {
	return ec2types.Filter{Name: aws.String(name), Values: values}
}

func apiCode(err error) string {
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		return ae.ErrorCode()
	}
	return ""
}

func (e *enumerator) run(ctx context.Context) error {
	e.calls++
	ident, err := e.c.STS.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("sts GetCallerIdentity: %w", err)
	}
	e.m.Source.AwsAccountID = aws.ToString(ident.Account)

	e.calls++
	azs, err := e.c.EC2.DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{})
	if err != nil {
		return fmt.Errorf("ec2 DescribeAvailabilityZones: %w", err)
	}
	for _, z := range azs.AvailabilityZones {
		e.m.Source.AvailabilityZones = append(e.m.Source.AvailabilityZones, aws.ToString(z.ZoneName))
	}

	vpcIDs, err := e.vpcs(ctx)
	if err != nil {
		return err
	}
	if len(vpcIDs) > 0 {
		if err := e.network(ctx, vpcIDs); err != nil {
			return err
		}
		if err := e.instances(ctx, vpcIDs); err != nil {
			return err
		}
		e.loadBalancers(ctx, vpcIDs)
	}
	e.buckets(ctx)
	e.policyBucketLinks()
	return nil
}

func (e *enumerator) vpcs(ctx context.Context) ([]string, error) {
	e.calls++
	out, err := e.c.EC2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{Filters: e.tagFilter()})
	if err != nil {
		return nil, fmt.Errorf("ec2 DescribeVpcs: %w", err)
	}
	var ids []string
	for _, v := range out.Vpcs {
		if e.sel.TagKey == "" && aws.ToBool(v.IsDefault) {
			continue
		}
		id := aws.ToString(v.VpcId)
		attrs := &VPC{CidrBlock: aws.ToString(v.CidrBlock), InstanceTenancy: string(v.InstanceTenancy)}
		e.calls += 2
		if a, err := e.c.EC2.DescribeVpcAttribute(ctx, &ec2.DescribeVpcAttributeInput{VpcId: v.VpcId, Attribute: ec2types.VpcAttributeNameEnableDnsSupport}); err == nil && a.EnableDnsSupport != nil {
			attrs.EnableDNSSupport = aws.ToBool(a.EnableDnsSupport.Value)
		} else if err != nil {
			e.finding("ec2 DescribeVpcAttribute", err)
		}
		if a, err := e.c.EC2.DescribeVpcAttribute(ctx, &ec2.DescribeVpcAttributeInput{VpcId: v.VpcId, Attribute: ec2types.VpcAttributeNameEnableDnsHostnames}); err == nil && a.EnableDnsHostnames != nil {
			attrs.EnableDNSHostnames = aws.ToBool(a.EnableDnsHostnames.Value)
		} else if err != nil {
			e.finding("ec2 DescribeVpcAttribute", err)
		}
		e.add(Resource{AwsID: id, Kind: KindVPC, TerraformType: "aws_vpc", Tags: ec2Tags(v.Tags), VPC: attrs})
		ids = append(ids, id)
	}
	return ids, nil
}

func (e *enumerator) network(ctx context.Context, vpcIDs []string) error {
	vf := []ec2types.Filter{filter("vpc-id", vpcIDs...)}

	e.calls++
	subnets, err := e.c.EC2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{Filters: vf})
	if err != nil {
		return fmt.Errorf("ec2 DescribeSubnets: %w", err)
	}
	for _, s := range subnets.Subnets {
		id := aws.ToString(s.SubnetId)
		e.add(Resource{AwsID: id, Kind: KindSubnet, TerraformType: "aws_subnet", AvailabilityZone: aws.ToString(s.AvailabilityZone),
			Tags: ec2Tags(s.Tags), Subnet: &Subnet{VpcID: aws.ToString(s.VpcId), CidrBlock: aws.ToString(s.CidrBlock),
				AvailabilityZoneID: aws.ToString(s.AvailabilityZoneId), MapPublicIPOnLaunch: aws.ToBool(s.MapPublicIpOnLaunch)}})
		e.link(id, aws.ToString(s.VpcId), "in", "")
	}

	e.calls++
	igws, err := e.c.EC2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{Filters: []ec2types.Filter{filter("attachment.vpc-id", vpcIDs...)}})
	if err != nil {
		return fmt.Errorf("ec2 DescribeInternetGateways: %w", err)
	}
	for _, g := range igws.InternetGateways {
		id := aws.ToString(g.InternetGatewayId)
		vpc := ""
		if len(g.Attachments) > 0 {
			vpc = aws.ToString(g.Attachments[0].VpcId)
		}
		e.add(Resource{AwsID: id, Kind: KindInternetGateway, TerraformType: "aws_internet_gateway", Tags: ec2Tags(g.Tags), InternetGateway: &InternetGateway{VpcID: vpc}})
		e.link(id, vpc, "attached", "")
	}

	e.calls++
	addrs, err := e.c.EC2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	if err != nil {
		return fmt.Errorf("ec2 DescribeAddresses: %w", err)
	}
	e.calls++
	nats, err := e.c.EC2.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{Filter: []ec2types.Filter{filter("vpc-id", vpcIDs...), filter("state", "available")}})
	if err != nil {
		return fmt.Errorf("ec2 DescribeNatGateways: %w", err)
	}
	natAllocs := map[string]bool{}
	for _, n := range nats.NatGateways {
		id := aws.ToString(n.NatGatewayId)
		attrs := &NATGateway{VpcID: aws.ToString(n.VpcId), SubnetID: aws.ToString(n.SubnetId), ConnectivityType: string(n.ConnectivityType)}
		if len(n.NatGatewayAddresses) > 0 {
			attrs.AllocationID = aws.ToString(n.NatGatewayAddresses[0].AllocationId)
			attrs.PublicIP = aws.ToString(n.NatGatewayAddresses[0].PublicIp)
			natAllocs[attrs.AllocationID] = true
		}
		e.add(Resource{AwsID: id, Kind: KindNATGateway, TerraformType: "aws_nat_gateway", Tags: ec2Tags(n.Tags), NATGateway: attrs})
		e.link(id, attrs.SubnetID, "in", "")
		e.link(id, attrs.AllocationID, "uses", "")
	}
	for _, a := range addrs.Addresses {
		tags := ec2Tags(a.Tags)
		alloc := aws.ToString(a.AllocationId)
		if alloc == "" || (!natAllocs[alloc] && (e.sel.TagKey == "" || !e.selected(tags))) {
			continue
		}
		e.add(Resource{AwsID: alloc, Kind: KindEIP, TerraformType: "aws_eip", Tags: tags, EIP: &EIP{PublicIP: aws.ToString(a.PublicIp),
			Domain: string(a.Domain), AssociationID: aws.ToString(a.AssociationId), NetworkInterfaceID: aws.ToString(a.NetworkInterfaceId)}})
	}

	e.calls++
	rts, err := e.c.EC2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{Filters: vf})
	if err != nil {
		return fmt.Errorf("ec2 DescribeRouteTables: %w", err)
	}
	for _, rt := range rts.RouteTables {
		id := aws.ToString(rt.RouteTableId)
		attrs := &RouteTable{VpcID: aws.ToString(rt.VpcId)}
		for _, a := range rt.Associations {
			if aws.ToBool(a.Main) {
				attrs.Main = true
			}
			if a.SubnetId != nil {
				attrs.Associations = append(attrs.Associations, aws.ToString(a.SubnetId))
			}
		}
		for _, r := range rt.Routes {
			if r.Origin != ec2types.RouteOriginCreateRoute || r.DestinationCidrBlock == nil {
				continue
			}
			attrs.Routes = append(attrs.Routes, Route{Destination: aws.ToString(r.DestinationCidrBlock), GatewayID: aws.ToString(r.GatewayId), NATGatewayID: aws.ToString(r.NatGatewayId)})
		}
		e.add(Resource{AwsID: id, Kind: KindRouteTable, TerraformType: "aws_route_table", Tags: ec2Tags(rt.Tags), RouteTable: attrs})
		for _, s := range attrs.Associations {
			e.link(id, s, "associated", "")
		}
		for _, r := range attrs.Routes {
			e.link(id, r.GatewayID+r.NATGatewayID, "routes", r.Destination)
		}
	}

	e.calls++
	sgs, err := e.c.EC2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: vf})
	if err != nil {
		return fmt.Errorf("ec2 DescribeSecurityGroups: %w", err)
	}
	var groupIDs []string
	for _, g := range sgs.SecurityGroups {
		id := aws.ToString(g.GroupId)
		e.add(Resource{AwsID: id, Kind: KindSecurityGroup, TerraformType: "aws_security_group", Name: aws.ToString(g.GroupName), Tags: ec2Tags(g.Tags),
			SecurityGroup: &SecurityGroup{GroupName: aws.ToString(g.GroupName), Description: aws.ToString(g.Description), VpcID: aws.ToString(g.VpcId)}})
		e.link(id, aws.ToString(g.VpcId), "in", "")
		groupIDs = append(groupIDs, id)
	}
	if len(groupIDs) == 0 {
		return nil
	}
	var token *string
	for {
		e.calls++
		rules, err := e.c.EC2.DescribeSecurityGroupRules(ctx, &ec2.DescribeSecurityGroupRulesInput{Filters: []ec2types.Filter{filter("group-id", groupIDs...)}, NextToken: token})
		if err != nil {
			return fmt.Errorf("ec2 DescribeSecurityGroupRules: %w", err)
		}
		for _, r := range rules.SecurityGroupRules {
			id := aws.ToString(r.SecurityGroupRuleId)
			attrs := &SecurityRule{GroupID: aws.ToString(r.GroupId), Egress: aws.ToBool(r.IsEgress), Protocol: aws.ToString(r.IpProtocol),
				FromPort: aws.ToInt32(r.FromPort), ToPort: aws.ToInt32(r.ToPort), CidrIPv4: aws.ToString(r.CidrIpv4), CidrIPv6: aws.ToString(r.CidrIpv6),
				Description: aws.ToString(r.Description)}
			if r.ReferencedGroupInfo != nil {
				attrs.ReferencedGroupID = aws.ToString(r.ReferencedGroupInfo.GroupId)
			}
			tf := "aws_vpc_security_group_ingress_rule"
			if attrs.Egress {
				tf = "aws_vpc_security_group_egress_rule"
			}
			e.add(Resource{AwsID: id, Kind: KindSecurityRule, TerraformType: tf, Tags: ec2Tags(r.Tags), SecurityRule: attrs})
			e.link(id, attrs.GroupID, "rule-of", "")
			e.link(id, attrs.ReferencedGroupID, "references", "")
		}
		if rules.NextToken == nil {
			break
		}
		token = rules.NextToken
	}

	e.calls++
	if ice, err := e.c.EC2.DescribeInstanceConnectEndpoints(ctx, &ec2.DescribeInstanceConnectEndpointsInput{}); err == nil {
		for _, c := range ice.InstanceConnectEndpoints {
			if !slices.Contains(vpcIDs, aws.ToString(c.VpcId)) || c.State != ec2types.Ec2InstanceConnectEndpointStateCreateComplete {
				continue
			}
			id := aws.ToString(c.InstanceConnectEndpointId)
			e.add(Resource{AwsID: id, Kind: KindConnectEndpoint, TerraformType: "aws_ec2_instance_connect_endpoint", Tags: ec2Tags(c.Tags),
				Other: map[string]string{"subnet_id": aws.ToString(c.SubnetId)}})
			e.link(id, aws.ToString(c.SubnetId), "in", "")
		}
	} else {
		e.finding("ec2 DescribeInstanceConnectEndpoints", err)
	}
	return nil
}

func (e *enumerator) instances(ctx context.Context, vpcIDs []string) error {
	filters := append([]ec2types.Filter{filter("vpc-id", vpcIDs...)}, e.tagFilter()...)
	var insts []ec2types.Instance
	var token *string
	for {
		e.calls++
		out, err := e.c.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{Filters: filters, NextToken: token})
		if err != nil {
			return fmt.Errorf("ec2 DescribeInstances: %w", err)
		}
		for _, r := range out.Reservations {
			for _, i := range r.Instances {
				if i.State != nil && (i.State.Name == ec2types.InstanceStateNameTerminated || i.State.Name == ec2types.InstanceStateNameShuttingDown) {
					continue
				}
				insts = append(insts, i)
			}
		}
		if out.NextToken == nil {
			break
		}
		token = out.NextToken
	}
	sort.Slice(insts, func(a, b int) bool {
		return ec2Tags(insts[a].Tags)["Name"] < ec2Tags(insts[b].Tags)["Name"]
	})

	var keyNames, imageIDs, volIDs []string
	profiles := map[string]bool{}
	rootOf := map[string]string{}
	for _, i := range insts {
		id := aws.ToString(i.InstanceId)
		attrs := &Instance{InstanceType: string(i.InstanceType), ImageID: aws.ToString(i.ImageId), SubnetID: aws.ToString(i.SubnetId),
			VpcID: aws.ToString(i.VpcId), KeyName: aws.ToString(i.KeyName), PrivateIP: aws.ToString(i.PrivateIpAddress),
			PublicIP: aws.ToString(i.PublicIpAddress), RootDeviceName: aws.ToString(i.RootDeviceName), Architecture: string(i.Architecture),
			BootMode: string(i.CurrentInstanceBootMode), PlatformDetails: aws.ToString(i.PlatformDetails)}
		if i.State != nil {
			attrs.State = string(i.State.Name)
		}
		for _, g := range i.SecurityGroups {
			attrs.SecurityGroups = append(attrs.SecurityGroups, aws.ToString(g.GroupId))
		}
		if i.IamInstanceProfile != nil {
			attrs.InstanceProfileARN = aws.ToString(i.IamInstanceProfile.Arn)
			profiles[attrs.InstanceProfileARN] = true
		}
		if i.MetadataOptions != nil {
			attrs.HTTPTokens = string(i.MetadataOptions.HttpTokens)
			attrs.HTTPHopLimit = aws.ToInt32(i.MetadataOptions.HttpPutResponseHopLimit)
		}
		for _, b := range i.BlockDeviceMappings {
			if b.Ebs == nil {
				continue
			}
			bd := BlockDevice{DeviceName: aws.ToString(b.DeviceName), VolumeID: aws.ToString(b.Ebs.VolumeId), DeleteOnTermination: aws.ToBool(b.Ebs.DeleteOnTermination)}
			attrs.BlockDevices = append(attrs.BlockDevices, bd)
			volIDs = append(volIDs, bd.VolumeID)
			if bd.DeviceName == attrs.RootDeviceName {
				rootOf[bd.VolumeID] = id
			}
		}
		e.calls++
		if ud, err := e.c.EC2.DescribeInstanceAttribute(ctx, &ec2.DescribeInstanceAttributeInput{InstanceId: i.InstanceId, Attribute: ec2types.InstanceAttributeNameUserData}); err == nil {
			if ud.UserData != nil && ud.UserData.Value != nil {
				if raw, err := base64.StdEncoding.DecodeString(aws.ToString(ud.UserData.Value)); err == nil {
					attrs.UserData = ReadUserDataHints(raw)
				}
			}
		} else {
			e.finding("ec2 DescribeInstanceAttribute userData", err)
		}
		placement := ""
		if i.Placement != nil {
			placement = aws.ToString(i.Placement.AvailabilityZone)
		}
		e.add(Resource{AwsID: id, Kind: KindInstance, TerraformType: "aws_instance", AvailabilityZone: placement, Tags: ec2Tags(i.Tags), Instance: attrs})
		e.link(id, attrs.SubnetID, "in", "")
		for _, g := range attrs.SecurityGroups {
			e.link(id, g, "uses", "")
		}
		e.link(id, attrs.InstanceProfileARN, "profile", "")
		if attrs.KeyName != "" {
			e.link(id, "key:"+attrs.KeyName, "key", "")
			if !slices.Contains(keyNames, attrs.KeyName) {
				keyNames = append(keyNames, attrs.KeyName)
			}
		}
		if !slices.Contains(imageIDs, attrs.ImageID) {
			imageIDs = append(imageIDs, attrs.ImageID)
		}
	}

	if len(volIDs) > 0 {
		e.calls++
		vols, err := e.c.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: volIDs})
		if err != nil {
			return fmt.Errorf("ec2 DescribeVolumes: %w", err)
		}
		for _, v := range vols.Volumes {
			id := aws.ToString(v.VolumeId)
			attrs := &Volume{SizeGiB: aws.ToInt32(v.Size), VolumeType: string(v.VolumeType), IOPS: aws.ToInt32(v.Iops), Throughput: aws.ToInt32(v.Throughput),
				Encrypted: aws.ToBool(v.Encrypted), KMSKeyID: aws.ToString(v.KmsKeyId), SnapshotID: aws.ToString(v.SnapshotId)}
			if len(v.Attachments) > 0 {
				attrs.InstanceID = aws.ToString(v.Attachments[0].InstanceId)
				attrs.Device = aws.ToString(v.Attachments[0].Device)
			}
			attrs.Root = rootOf[id] != ""
			e.add(Resource{AwsID: id, Kind: KindVolume, TerraformType: "aws_ebs_volume", AvailabilityZone: aws.ToString(v.AvailabilityZone), Tags: ec2Tags(v.Tags), Volume: attrs})
			e.link(id, attrs.InstanceID, "attached", attrs.Device)
		}
	}

	if len(keyNames) > 0 {
		e.calls++
		keys, err := e.c.EC2.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{KeyNames: keyNames, IncludePublicKey: aws.Bool(true)})
		if err != nil {
			e.finding("ec2 DescribeKeyPairs", err)
		} else {
			for _, k := range keys.KeyPairs {
				name := aws.ToString(k.KeyName)
				e.add(Resource{AwsID: "key:" + name, Kind: KindKeyPair, TerraformType: "aws_key_pair", Name: name, Tags: ec2Tags(k.Tags),
					KeyPair: &KeyPair{KeyName: name, KeyPairID: aws.ToString(k.KeyPairId), KeyType: string(k.KeyType), PublicKey: strings.TrimSpace(aws.ToString(k.PublicKey))}})
			}
		}
	}

	if len(imageIDs) > 0 {
		e.calls++
		imgs, err := e.c.EC2.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: imageIDs})
		if err != nil {
			e.finding("ec2 DescribeImages", err)
		} else {
			for _, im := range imgs.Images {
				e.add(Resource{AwsID: aws.ToString(im.ImageId), Kind: KindImage, TerraformType: "data.aws_ami", Name: aws.ToString(im.Name),
					Image: &Image{ImageName: aws.ToString(im.Name), OwnerID: aws.ToString(im.OwnerId), PlatformDetails: aws.ToString(im.PlatformDetails), BootMode: string(im.BootMode)}})
			}
		}
	}

	for _, arn := range slices.Sorted(mapKeys(profiles)) {
		e.profile(ctx, arn)
	}
	return nil
}

func mapKeys(m map[string]bool) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func decodePolicy(doc *string) string {
	s := aws.ToString(doc)
	if d, err := url.QueryUnescape(s); err == nil {
		return d
	}
	return s
}

func (e *enumerator) profile(ctx context.Context, arn string) {
	name := arn[strings.LastIndex(arn, "/")+1:]
	e.calls++
	ip, err := e.c.IAM.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	if err != nil {
		e.finding("iam GetInstanceProfile", err)
		return
	}
	attrs := &InstanceProfile{ProfileName: aws.ToString(ip.InstanceProfile.InstanceProfileName), Path: aws.ToString(ip.InstanceProfile.Path)}
	for _, r := range ip.InstanceProfile.Roles {
		attrs.Roles = append(attrs.Roles, aws.ToString(r.RoleName))
	}
	e.add(Resource{AwsID: arn, Kind: KindInstanceProfile, TerraformType: "aws_iam_instance_profile", Name: attrs.ProfileName, InstanceProfile: attrs})
	for _, roleName := range attrs.Roles {
		if err := e.role(ctx, arn, roleName); err != nil {
			attrs.ReadErrors = append(attrs.ReadErrors, err.Error())
		}
	}
}

// role reads one role and every policy of it. A failed policy read is kept on
// the role; a failed role read is returned for the instance profile.
func (e *enumerator) role(ctx context.Context, profileARN, roleName string) error {
	e.calls++
	role, err := e.c.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(roleName)})
	if err != nil {
		e.finding("iam GetRole", err)
		return fmt.Errorf("GetRole %s: %w", roleName, err)
	}
	rarn := aws.ToString(role.Role.Arn)
	tags := tagMap(role.Role.Tags, func(t iamTag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
	var boundary string
	if role.Role.PermissionsBoundary != nil {
		boundary = aws.ToString(role.Role.PermissionsBoundary.PermissionsBoundaryArn)
	}
	attrs := &Role{RoleName: roleName, Path: aws.ToString(role.Role.Path), AssumeRolePolicy: decodePolicy(role.Role.AssumeRolePolicyDocument),
		MaxSessionDuration: aws.ToInt32(role.Role.MaxSessionDuration), PermissionsBoundary: boundary}
	e.add(Resource{AwsID: rarn, Kind: KindRole, TerraformType: "aws_iam_role", Name: roleName, Tags: tags, Role: attrs})
	e.link(profileARN, rarn, "role", "")
	readErr := func(call string, err error) {
		e.finding("iam "+call, err)
		attrs.ReadErrors = append(attrs.ReadErrors, call+": "+err.Error())
	}

	var marker *string
	for {
		e.calls++
		pols, err := e.c.IAM.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String(roleName), Marker: marker})
		if err != nil {
			readErr("ListRolePolicies", err)
			break
		}
		for _, pn := range pols.PolicyNames {
			e.calls++
			doc, err := e.c.IAM.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(roleName), PolicyName: aws.String(pn)})
			if err != nil {
				readErr("GetRolePolicy "+pn, err)
				continue
			}
			pid := rarn + ":" + pn
			e.add(Resource{AwsID: pid, Kind: KindRolePolicy, TerraformType: "aws_iam_role_policy", Name: pn,
				RolePolicy: &RolePolicy{PolicyName: pn, RoleName: roleName, Document: decodePolicy(doc.PolicyDocument)}})
			e.link(pid, rarn, "inline", "")
		}
		if !pols.IsTruncated || aws.ToString(pols.Marker) == "" {
			break
		}
		marker = pols.Marker
	}

	marker = nil
	for {
		e.calls++
		att, err := e.c.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(roleName), Marker: marker})
		if err != nil {
			readErr("ListAttachedRolePolicies", err)
			break
		}
		for _, ap := range att.AttachedPolicies {
			parn := aws.ToString(ap.PolicyArn)
			e.link(rarn, parn, "attached", "")
			if _, seen := e.m.ByID()[parn]; seen {
				continue
			}
			e.calls += 2
			pol, err := e.c.IAM.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: ap.PolicyArn})
			if err != nil {
				readErr("GetPolicy "+parn, err)
				continue
			}
			ver, err := e.c.IAM.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: ap.PolicyArn, VersionId: pol.Policy.DefaultVersionId})
			if err != nil {
				readErr("GetPolicyVersion "+parn, err)
				continue
			}
			e.add(Resource{AwsID: parn, Kind: KindManagedPolicy, TerraformType: "aws_iam_policy", Name: aws.ToString(pol.Policy.PolicyName),
				ManagedPolicy: &ManagedPolicy{PolicyName: aws.ToString(pol.Policy.PolicyName), Path: aws.ToString(pol.Policy.Path),
					AWSManaged: strings.HasPrefix(parn, "arn:aws:iam::aws:"), Document: decodePolicy(ver.PolicyVersion.Document)}})
		}
		if !att.IsTruncated || aws.ToString(att.Marker) == "" {
			break
		}
		marker = att.Marker
	}
	return nil
}

func elbTags(ctx context.Context, e *enumerator, arn string) map[string]string {
	e.calls++
	out, err := e.c.ELB.DescribeTags(ctx, &elb.DescribeTagsInput{ResourceArns: []string{arn}})
	if err != nil || len(out.TagDescriptions) == 0 {
		return nil
	}
	return tagMap(out.TagDescriptions[0].Tags, func(t elbtypes.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
}

func (e *enumerator) loadBalancers(ctx context.Context, vpcIDs []string) {
	e.calls++
	lbs, err := e.c.ELB.DescribeLoadBalancers(ctx, &elb.DescribeLoadBalancersInput{})
	if err != nil {
		e.finding("elbv2 DescribeLoadBalancers", err)
		return
	}
	tgSeen := map[string]bool{}
	for _, lb := range lbs.LoadBalancers {
		if !slices.Contains(vpcIDs, aws.ToString(lb.VpcId)) {
			continue
		}
		arn := aws.ToString(lb.LoadBalancerArn)
		attrs := &LoadBalancer{LBName: aws.ToString(lb.LoadBalancerName), Type: string(lb.Type), Scheme: string(lb.Scheme), IPAddressType: string(lb.IpAddressType),
			DNSName: aws.ToString(lb.DNSName), VpcID: aws.ToString(lb.VpcId), SecurityGroups: lb.SecurityGroups, Attributes: map[string]string{}}
		for _, z := range lb.AvailabilityZones {
			attrs.Subnets = append(attrs.Subnets, aws.ToString(z.SubnetId))
			attrs.Zones = append(attrs.Zones, aws.ToString(z.ZoneName))
		}
		e.calls++
		if la, err := e.c.ELB.DescribeLoadBalancerAttributes(ctx, &elb.DescribeLoadBalancerAttributesInput{LoadBalancerArn: lb.LoadBalancerArn}); err == nil {
			for _, a := range la.Attributes {
				attrs.Attributes[aws.ToString(a.Key)] = aws.ToString(a.Value)
			}
		}
		e.add(Resource{AwsID: arn, Kind: KindLoadBalancer, TerraformType: "aws_lb", Name: attrs.LBName, Tags: elbTags(ctx, e, arn), LoadBalancer: attrs})
		for _, s := range attrs.Subnets {
			e.link(arn, s, "in", "")
		}
		for _, g := range attrs.SecurityGroups {
			e.link(arn, g, "uses", "")
		}
		e.calls++
		lis, err := e.c.ELB.DescribeListeners(ctx, &elb.DescribeListenersInput{LoadBalancerArn: lb.LoadBalancerArn})
		if err != nil {
			e.finding("elbv2 DescribeListeners", err)
			continue
		}
		for _, l := range lis.Listeners {
			larn := aws.ToString(l.ListenerArn)
			la := &Listener{LoadBalancerARN: arn, Port: aws.ToInt32(l.Port), Protocol: string(l.Protocol), Certificates: len(l.Certificates)}
			for _, a := range l.DefaultActions {
				act := ListenerAction{Type: string(a.Type), TargetGroupARN: aws.ToString(a.TargetGroupArn)}
				if act.TargetGroupARN == "" && a.ForwardConfig != nil && len(a.ForwardConfig.TargetGroups) > 0 {
					act.TargetGroupARN = aws.ToString(a.ForwardConfig.TargetGroups[0].TargetGroupArn)
				}
				la.DefaultActions = append(la.DefaultActions, act)
				if act.TargetGroupARN != "" {
					tgSeen[act.TargetGroupARN] = true
					e.link(larn, act.TargetGroupARN, "forwards", "")
				}
			}
			e.calls++
			if rules, err := e.c.ELB.DescribeRules(ctx, &elb.DescribeRulesInput{ListenerArn: l.ListenerArn}); err == nil {
				for _, r := range rules.Rules {
					if !aws.ToBool(r.IsDefault) {
						la.ExtraRules++
					}
				}
			}
			e.add(Resource{AwsID: larn, Kind: KindListener, TerraformType: "aws_lb_listener", Name: fmt.Sprintf("%s %s:%d", attrs.LBName, la.Protocol, la.Port), Listener: la})
			e.link(larn, arn, "listener-of", "")
		}
	}

	e.calls++
	tgs, err := e.c.ELB.DescribeTargetGroups(ctx, &elb.DescribeTargetGroupsInput{})
	if err != nil {
		e.finding("elbv2 DescribeTargetGroups", err)
		return
	}
	byID := e.m.ByID()
	for _, tg := range tgs.TargetGroups {
		arn := aws.ToString(tg.TargetGroupArn)
		if !tgSeen[arn] && !slices.Contains(vpcIDs, aws.ToString(tg.VpcId)) {
			continue
		}
		attrs := &TargetGroup{TGName: aws.ToString(tg.TargetGroupName), Port: aws.ToInt32(tg.Port), Protocol: string(tg.Protocol), VpcID: aws.ToString(tg.VpcId),
			TargetType: string(tg.TargetType), Attributes: map[string]string{}, HealthCheck: HealthCheck{Protocol: string(tg.HealthCheckProtocol),
				Port: aws.ToString(tg.HealthCheckPort), Path: aws.ToString(tg.HealthCheckPath), IntervalSeconds: aws.ToInt32(tg.HealthCheckIntervalSeconds),
				TimeoutSeconds: aws.ToInt32(tg.HealthCheckTimeoutSeconds), HealthyThreshold: aws.ToInt32(tg.HealthyThresholdCount),
				UnhealthyThreshold: aws.ToInt32(tg.UnhealthyThresholdCount)}}
		if tg.Matcher != nil {
			attrs.HealthCheck.Matcher = aws.ToString(tg.Matcher.HttpCode)
		}
		e.calls++
		if ta, err := e.c.ELB.DescribeTargetGroupAttributes(ctx, &elb.DescribeTargetGroupAttributesInput{TargetGroupArn: tg.TargetGroupArn}); err == nil {
			for _, a := range ta.Attributes {
				attrs.Attributes[aws.ToString(a.Key)] = aws.ToString(a.Value)
			}
		}
		e.calls++
		if th, err := e.c.ELB.DescribeTargetHealth(ctx, &elb.DescribeTargetHealthInput{TargetGroupArn: tg.TargetGroupArn}); err == nil {
			for _, d := range th.TargetHealthDescriptions {
				if d.Target == nil {
					continue
				}
				t := Target{ID: aws.ToString(d.Target.Id), Port: aws.ToInt32(d.Target.Port)}
				if d.TargetHealth != nil {
					t.Health = string(d.TargetHealth.State)
				}
				attrs.Targets = append(attrs.Targets, t)
				e.link(arn, t.ID, "targets", fmt.Sprintf("port %d", t.Port))
				if _, ok := byID[t.ID]; !ok {
					e.m.Findings = append(e.m.Findings, Finding{Call: "elbv2 DescribeTargetHealth", Error: "target " + t.ID + " is outside the selection"})
				}
			}
		}
		e.add(Resource{AwsID: arn, Kind: KindTargetGroup, TerraformType: "aws_lb_target_group", Name: attrs.TGName, Tags: elbTags(ctx, e, arn), TargetGroup: attrs})
	}
}

func (e *enumerator) buckets(ctx context.Context) {
	e.calls++
	out, err := e.c.S3.ListBuckets(ctx, &s3.ListBucketsInput{BucketRegion: aws.String(e.region)})
	if err != nil {
		e.finding("s3 ListBuckets", err)
		return
	}
	notFound := func(err error) bool {
		c := apiCode(err)
		return strings.HasPrefix(c, "NoSuch") || strings.Contains(c, "NotFound")
	}
	for _, b := range out.Buckets {
		name := aws.ToString(b.Name)
		e.calls++
		bt, err := e.c.S3.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: b.Name})
		var tags map[string]string
		if err == nil {
			tags = tagMap(bt.TagSet, func(t s3types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
		} else if !notFound(err) {
			e.finding("s3 GetBucketTagging "+name, err)
		}
		if e.sel.TagKey != "" && !e.selected(tags) {
			continue
		}
		attrs := &Bucket{BucketName: name}
		e.calls += 9
		if loc, err := e.c.S3.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: b.Name}); err == nil {
			attrs.Location = string(loc.LocationConstraint)
		}
		if v, err := e.c.S3.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: b.Name}); err == nil {
			attrs.Versioning = string(v.Status)
		}
		if enc, err := e.c.S3.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: b.Name}); err == nil && enc.ServerSideEncryptionConfiguration != nil {
			for _, r := range enc.ServerSideEncryptionConfiguration.Rules {
				if r.ApplyServerSideEncryptionByDefault != nil {
					attrs.EncryptionAlgo = string(r.ApplyServerSideEncryptionByDefault.SSEAlgorithm)
					attrs.KMSKey = aws.ToString(r.ApplyServerSideEncryptionByDefault.KMSMasterKeyID) != ""
				}
			}
		}
		if pab, err := e.c.S3.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: b.Name}); err == nil && pab.PublicAccessBlockConfiguration != nil {
			c := pab.PublicAccessBlockConfiguration
			attrs.AllPublicBlocked = aws.ToBool(c.BlockPublicAcls) && aws.ToBool(c.IgnorePublicAcls) && aws.ToBool(c.BlockPublicPolicy) && aws.ToBool(c.RestrictPublicBuckets)
			attrs.PublicAccessBlock = fmt.Sprintf("BlockPublicAcls=%t IgnorePublicAcls=%t BlockPublicPolicy=%t RestrictPublicBuckets=%t",
				aws.ToBool(c.BlockPublicAcls), aws.ToBool(c.IgnorePublicAcls), aws.ToBool(c.BlockPublicPolicy), aws.ToBool(c.RestrictPublicBuckets))
		}
		if oc, err := e.c.S3.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: b.Name}); err == nil && oc.OwnershipControls != nil && len(oc.OwnershipControls.Rules) > 0 {
			attrs.ObjectOwnership = string(oc.OwnershipControls.Rules[0].ObjectOwnership)
		}
		if p, err := e.c.S3.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: b.Name}); err == nil && aws.ToString(p.Policy) != "" {
			attrs.HasPolicy = true
		} else if err != nil && !notFound(err) {
			e.finding("s3 GetBucketPolicy "+name, err)
		}
		if _, err := e.c.S3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: b.Name}); err == nil {
			attrs.HasLifecycle = true
		}
		if _, err := e.c.S3.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: b.Name}); err == nil {
			attrs.HasCORS = true
		}
		if _, err := e.c.S3.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: b.Name}); err == nil {
			attrs.HasWebsite = true
		}
		e.add(Resource{AwsID: "arn:aws:s3:::" + name, Kind: KindBucket, TerraformType: "aws_s3_bucket", Name: name, Tags: tags, Bucket: attrs})
	}
}

// policyBucketLinks links a policy to every bucket its document names.
func (e *enumerator) policyBucketLinks() {
	buckets := e.m.OfKind(KindBucket)
	for _, r := range e.m.Resources {
		doc := ""
		switch {
		case r.RolePolicy != nil:
			doc = r.RolePolicy.Document
		case r.ManagedPolicy != nil:
			doc = r.ManagedPolicy.Document
		default:
			continue
		}
		for _, b := range buckets {
			if strings.Contains(doc, b.AwsID) {
				e.link(r.AwsID, b.AwsID, "grants-access", "")
			}
		}
	}
}
