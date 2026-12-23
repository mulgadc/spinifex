// Package generate writes an OpenTofu project that rebuilds a discovered AWS
// workload on Spinifex. The copied root volumes become AMIs and the copied
// data volumes and buckets are adopted with import blocks.
package generate

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
)

// Endpoints are the Spinifex service URLs the provider calls.
type Endpoints struct {
	EC2   string `json:"ec2"`
	ELBv2 string `json:"elbv2"`
	IAM   string `json:"iam"`
	STS   string `json:"sts"`
	S3    string `json:"s3"`
}

// Options configure one project.
type Options struct {
	MigrationID string
	AccountID   string
	Region      string
	Endpoints   Endpoints
	// GuestS3Endpoint is the S3 URL that migrated instances use.
	GuestS3Endpoint string
	// CAPEM is the CA that signs the Spinifex endpoints. Guests trust it.
	CAPEM   []byte
	CidrMap map[string]string
	AZMap   map[string]string
}

// CopyItem is one volume or bucket that the copy must finish before apply.
type CopyItem struct {
	Address        string `json:"address"`
	SourceVolumeID string `json:"sourceVolumeId,omitempty"`
	SourceBucket   string `json:"sourceBucket,omitempty"`
	SizeGiB        int32  `json:"sizeGiB,omitempty"`
	Root           bool   `json:"root,omitempty"`
	InstanceID     string `json:"instanceId,omitempty"`
	InstanceName   string `json:"instanceName,omitempty"`
	Device         string `json:"device,omitempty"`
	AZ             string `json:"availabilityZone,omitempty"`
	Architecture   string `json:"architecture,omitempty"`
	BootMode       string `json:"bootMode,omitempty"`
	// KeepOnTermination is true when the source root has DeleteOnTermination false.
	KeepOnTermination bool `json:"keepOnTermination,omitempty"`
}

// CopyResults are the Spinifex IDs the copy made, keyed by address.
type CopyResults struct {
	RootAMI map[string]string `json:"root_ami"`
	Volumes map[string]string `json:"volumes"`
}

// Project is the generated OpenTofu project.
type Project struct {
	Files       map[string][]byte `json:"-"`
	CopyPlan    []CopyItem        `json:"copyPlan"`
	Differences []string          `json:"differences"`
	Resources   []Planned         `json:"resources"`
}

// Planned links a Terraform address to the AWS resource it rebuilds.
type Planned struct {
	Address string `json:"address"`
	AwsID   string `json:"awsId,omitempty"`
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
}

// ErrBlocked is returned when the map holds a resource Spinifex cannot create.
var ErrBlocked = errors.New("the workload holds resources that Spinifex cannot create")

type gen struct {
	m      *discover.Map
	opt    Options
	byID   map[string]*discover.Resource
	names  map[string]string
	blocks []string
	diffs  []string
	plan   []CopyItem
	files  map[string][]byte
	res    []Planned
}

// Generate builds the project from an assessed map.
func Generate(m *discover.Map, opt Options) (*Project, error) {
	var blocked []string
	for _, r := range m.Resources {
		if r.Status == discover.StatusNotSupported {
			blocked = append(blocked, fmt.Sprintf("%s %s: %s", r.Kind, displayName(&r), strings.Join(r.Differences, "; ")))
		}
	}
	if len(blocked) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrBlocked, strings.Join(blocked, "; "))
	}
	g := &gen{m: m, opt: opt, byID: m.ByID(), names: map[string]string{}, files: map[string][]byte{}}
	g.assignNames()
	if err := g.build(); err != nil {
		return nil, err
	}
	for _, r := range m.Resources {
		for _, d := range r.Differences {
			g.diffs = append(g.diffs, fmt.Sprintf("%s %s: %s", r.Kind, displayName(&r), d))
		}
	}
	g.diffs = dedupe(g.diffs)
	g.files["main.tf"] = []byte(strings.Join(g.blocks, "\n"))
	g.files["spinifex-ca.pem"] = opt.CAPEM
	g.files["DIFFERENCES.md"] = []byte(g.differencesDoc())
	g.files["README.md"] = []byte(readme)
	g.files[EndpointsFile] = EndpointsVars(opt.Endpoints)
	return &Project{Files: g.files, CopyPlan: g.plan, Differences: g.diffs, Resources: g.res}, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func displayName(r *discover.Resource) string {
	if r.Name != "" {
		return r.Name
	}
	return r.AwsID
}

func (g *gen) assignNames() {
	used := map[string]bool{}
	for _, r := range g.m.Resources {
		base := r.Tags["Name"]
		switch {
		case base != "":
		case r.Bucket != nil:
			base = r.Bucket.BucketName
		case r.KeyPair != nil:
			base = r.KeyPair.KeyName
		case r.Name != "":
			base = r.Name
		default:
			base = r.AwsID
		}
		n := ident(base)
		key := r.TerraformType + "." + n
		for i := 2; used[key]; i++ {
			n = fmt.Sprintf("%s_%d", ident(base), i)
			key = r.TerraformType + "." + n
		}
		used[key] = true
		g.names[r.AwsID] = n
	}
}

func (g *gen) addr(id string) (string, error) {
	r, ok := g.byID[id]
	if !ok {
		return "", fmt.Errorf("unresolved reference %s", id)
	}
	return r.TerraformType + "." + g.names[id], nil
}

func (g *gen) ref(id, attr string) (string, error) {
	a, err := g.addr(id)
	if err != nil {
		return "", err
	}
	return a + "." + attr, nil
}

// refs resolves a list of IDs and fails on the first that is unknown.
func (g *gen) refs(ids []string, attr string) (string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		r, err := g.ref(id, attr)
		if err != nil {
			return "", err
		}
		out = append(out, r)
	}
	sort.Strings(out)
	return "[" + strings.Join(out, ", ") + "]", nil
}

func (g *gen) resource(r *discover.Resource, tfType, name, body string) {
	g.blocks = append(g.blocks, fmt.Sprintf("resource %q %q {\n%s}\n", tfType, name, body))
	p := Planned{Address: tfType + "." + name, Kind: tfType}
	if r != nil {
		p.AwsID, p.Name, p.Kind = r.AwsID, displayName(r), r.Kind
	}
	g.res = append(g.res, p)
}

func shortID(id string) string {
	if i := strings.LastIndexAny(id, "/:"); i >= 0 {
		return id[i+1:]
	}
	return id
}

func (g *gen) tags(r *discover.Resource) map[string]string {
	t := maps.Clone(r.Tags)
	if t == nil {
		t = map[string]string{}
	}
	t["spinifex-migrated-from"] = shortID(r.AwsID)
	if g.opt.MigrationID != "" {
		t["spinifex-migration"] = g.opt.MigrationID
	}
	return t
}

// CopyZones lists the destination zones of the volumes that a migration of m
// copies, without rendering the project.
func CopyZones(m *discover.Map, azmap map[string]string) []string {
	g := &gen{opt: Options{AZMap: azmap}}
	byID := m.ByID()
	seen := map[string]struct{}{}
	for _, r := range m.OfKind(discover.KindInstance) {
		for _, b := range r.Instance.BlockDevices {
			if v, ok := byID[b.VolumeID]; ok && v.Volume != nil {
				seen[g.az(v.AvailabilityZone)] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (g *gen) az(src string) string {
	if dst, ok := g.opt.AZMap[src]; ok {
		return dst
	}
	return src
}

type field struct{ k, v string }

func body(fields ...field) string {
	w := 0
	for _, f := range fields {
		if !strings.HasPrefix(f.k, "#") && len(f.k) > w {
			w = len(f.k)
		}
	}
	var b strings.Builder
	for _, f := range fields {
		if strings.HasPrefix(f.k, "#") {
			b.WriteString(f.v)
			continue
		}
		fmt.Fprintf(&b, "  %-*s = %s\n", w, f.k, f.v)
	}
	return b.String()
}

// raw inserts a nested block as is.
func raw(s string) field { return field{"#", s} }

func (g *gen) build() error {
	g.blocks = append(g.blocks, fmt.Sprintf(`terraform {
  required_providers {
    aws = { source = "hashicorp/aws", version = "~> 5.0" }
  }
}

# Written by the Spinifex migration copy: the AMI of each copied root and the
# ID of each copied data volume, keyed by Terraform address.
variable "copy_results" {
  type = object({
    root_ami = map(string)
    volumes  = map(string)
  })
}

# Written by each Spinifex node that applies the project: the service URLs
# that this node reaches.
variable "spinifex_endpoints" {
  type = object({
    ec2   = string
    elbv2 = string
    iam   = string
    sts   = string
    s3    = string
  })
}

provider "aws" {
  region = %q
  endpoints {
    ec2   = var.spinifex_endpoints.ec2
    elbv2 = var.spinifex_endpoints.elbv2
    iam   = var.spinifex_endpoints.iam
    sts   = var.spinifex_endpoints.sts
    s3    = var.spinifex_endpoints.s3
  }
  s3_use_path_style           = true
  skip_metadata_api_check     = true
  skip_region_validation      = true
  skip_credentials_validation = true
  skip_requesting_account_id  = true
}
`, g.opt.Region))
	g.diffs = append(g.diffs, "provider: AWS endpoints replaced with the Spinifex endpoints, path-style S3, account lookup skipped")

	steps := []func() error{g.network, g.securityGroups, g.keyPairs, g.iam, g.buckets, g.loadBalancers, g.instances, g.targets}
	for _, s := range steps {
		if err := s(); err != nil {
			return err
		}
	}
	return nil
}

func (g *gen) network() error {
	for _, r := range g.m.OfKind(discover.KindVPC) {
		g.resource(r, "aws_vpc", g.names[r.AwsID], body(
			field{"cidr_block", quote(r.VPC.CidrBlock)},
			field{"enable_dns_support", strconv.FormatBool(r.VPC.EnableDNSSupport)},
			field{"enable_dns_hostnames", strconv.FormatBool(r.VPC.EnableDNSHostnames)},
			field{"tags", tagsHCL(g.tags(r), 2)}))
	}
	var igwAddrs []string
	for _, r := range g.m.OfKind(discover.KindInternetGateway) {
		vpc, err := g.ref(r.InternetGateway.VpcID, "id")
		if err != nil {
			return err
		}
		g.resource(r, "aws_internet_gateway", g.names[r.AwsID], body(field{"vpc_id", vpc}, field{"tags", tagsHCL(g.tags(r), 2)}))
		igwAddrs = append(igwAddrs, "aws_internet_gateway."+g.names[r.AwsID])
	}
	for _, r := range g.m.OfKind(discover.KindSubnet) {
		vpc, err := g.ref(r.Subnet.VpcID, "id")
		if err != nil {
			return err
		}
		g.resource(r, "aws_subnet", g.names[r.AwsID], body(
			field{"vpc_id", vpc}, field{"cidr_block", quote(r.Subnet.CidrBlock)},
			field{"availability_zone", quote(g.az(r.AvailabilityZone))},
			field{"map_public_ip_on_launch", strconv.FormatBool(r.Subnet.MapPublicIPOnLaunch)},
			field{"tags", tagsHCL(g.tags(r), 2)}))
	}
	for _, r := range g.m.OfKind(discover.KindEIP) {
		g.resource(r, "aws_eip", g.names[r.AwsID], body(field{"domain", `"vpc"`}, field{"tags", tagsHCL(g.tags(r), 2)}))
	}
	for _, r := range g.m.OfKind(discover.KindNATGateway) {
		alloc, err := g.ref(r.NATGateway.AllocationID, "id")
		if err != nil {
			return err
		}
		sub, err := g.ref(r.NATGateway.SubnetID, "id")
		if err != nil {
			return err
		}
		g.resource(r, "aws_nat_gateway", g.names[r.AwsID], body(
			field{"allocation_id", alloc}, field{"subnet_id", sub}, field{"tags", tagsHCL(g.tags(r), 2)},
			field{"depends_on", "[" + strings.Join(igwAddrs, ", ") + "]"}))
	}
	for _, r := range g.m.OfKind(discover.KindRouteTable) {
		rt := r.RouteTable
		if rt.Main && len(rt.Routes) == 0 {
			continue
		}
		vpc, err := g.ref(rt.VpcID, "id")
		if err != nil {
			return err
		}
		var routes strings.Builder
		for _, rr := range rt.Routes {
			var target string
			switch {
			case rr.NATGatewayID != "":
				t, err := g.ref(rr.NATGatewayID, "id")
				if err != nil {
					return err
				}
				target = "nat_gateway_id = " + t
			case strings.HasPrefix(rr.GatewayID, "igw-"):
				t, err := g.ref(rr.GatewayID, "id")
				if err != nil {
					return err
				}
				target = "gateway_id = " + t
			default:
				return fmt.Errorf("route table %s: route to %s has a target type that is not migrated", r.AwsID, rr.Destination)
			}
			fmt.Fprintf(&routes, "  route {\n    cidr_block = %q\n    %s\n  }\n", rr.Destination, target)
		}
		name := g.names[r.AwsID]
		g.resource(r, "aws_route_table", name, body(field{"vpc_id", vpc}, raw(routes.String()), field{"tags", tagsHCL(g.tags(r), 2)}))
		for _, s := range rt.Associations {
			sub, err := g.ref(s, "id")
			if err != nil {
				return err
			}
			g.resource(nil, "aws_route_table_association", name+"_"+g.names[s], body(
				field{"subnet_id", sub}, field{"route_table_id", "aws_route_table." + name + ".id"}))
		}
	}
	return nil
}

func (g *gen) securityGroups() error {
	groups := map[string]bool{}
	for _, r := range g.m.OfKind(discover.KindSecurityGroup) {
		if r.SecurityGroup.GroupName == "default" {
			continue
		}
		groups[r.AwsID] = true
		vpc, err := g.ref(r.SecurityGroup.VpcID, "id")
		if err != nil {
			return err
		}
		g.resource(r, "aws_security_group", g.names[r.AwsID], body(
			field{"name", quote(r.SecurityGroup.GroupName)}, field{"description", quote(r.SecurityGroup.Description)},
			field{"vpc_id", vpc}, field{"tags", tagsHCL(g.tags(r), 2)}))
	}
	seen := map[string]int{}
	for _, r := range g.m.OfKind(discover.KindSecurityRule) {
		sr := r.SecurityRule
		if !groups[sr.GroupID] {
			continue
		}
		cidr := sr.CidrIPv4
		if dst, ok := g.opt.CidrMap[cidr]; ok {
			cidr = dst
		}
		dir := "ingress"
		if sr.Egress {
			dir = "egress"
		}
		peer := strings.NewReplacer(".", "_", "/", "_", ":", "_").Replace(cidr + sr.CidrIPv6)
		if sr.ReferencedGroupID != "" {
			peer = g.names[sr.ReferencedGroupID]
		}
		if peer == "" {
			peer = "any"
		}
		port := "all"
		if sr.Protocol != "-1" {
			port = fmt.Sprintf("%s_%d", sr.Protocol, sr.FromPort)
		}
		name := ident(fmt.Sprintf("%s_%s_%s_%s", g.names[sr.GroupID], dir, port, peer))
		seen[name]++
		if seen[name] > 1 {
			name = fmt.Sprintf("%s_%d", name, seen[name])
		}
		sg, err := g.ref(sr.GroupID, "id")
		if err != nil {
			return err
		}
		fs := []field{{"security_group_id", sg}, {"ip_protocol", quote(sr.Protocol)}}
		if sr.Protocol != "-1" {
			fs = append(fs, field{"from_port", strconv.Itoa(int(sr.FromPort))}, field{"to_port", strconv.Itoa(int(sr.ToPort))})
		}
		switch {
		case sr.ReferencedGroupID != "":
			ref, err := g.ref(sr.ReferencedGroupID, "id")
			if err != nil {
				return err
			}
			fs = append(fs, field{"referenced_security_group_id", ref})
		case cidr != "":
			fs = append(fs, field{"cidr_ipv4", quote(cidr)})
		case sr.CidrIPv6 != "":
			fs = append(fs, field{"cidr_ipv6", quote(sr.CidrIPv6)})
		}
		if sr.Description != "" {
			fs = append(fs, field{"description", quote(sr.Description)})
		}
		g.resource(r, r.TerraformType, name, body(fs...))
	}
	return nil
}

func (g *gen) keyPairs() error {
	for _, r := range g.m.OfKind(discover.KindKeyPair) {
		if r.KeyPair.PublicKey == "" {
			return fmt.Errorf("key pair %s: AWS returned no public key", r.KeyPair.KeyName)
		}
		g.resource(r, "aws_key_pair", g.names[r.AwsID], body(
			field{"key_name", quote(r.KeyPair.KeyName)}, field{"public_key", quote(r.KeyPair.PublicKey)}))
	}
	return nil
}

func (g *gen) iam() error {
	src, dst := g.m.Source.AwsAccountID, g.opt.AccountID
	for _, r := range g.m.OfKind(discover.KindManagedPolicy) {
		doc, err := policyHCL(r.ManagedPolicy.Document, src, dst, 2)
		if err != nil {
			return fmt.Errorf("policy %s: %w", r.Name, err)
		}
		path := r.ManagedPolicy.Path
		if r.ManagedPolicy.AWSManaged {
			path = "/"
		}
		g.resource(r, "aws_iam_policy", g.names[r.AwsID], body(
			field{"name", quote(r.ManagedPolicy.PolicyName)}, field{"path", quote(path)}, field{"policy", doc}))
	}
	roles := map[string]string{}
	for _, r := range g.m.OfKind(discover.KindRole) {
		name := g.names[r.AwsID]
		roles[r.Role.RoleName] = name
		doc, err := policyHCL(r.Role.AssumeRolePolicy, src, dst, 2)
		if err != nil {
			return fmt.Errorf("role %s: %w", r.Name, err)
		}
		g.resource(r, "aws_iam_role", name, body(
			field{"name", quote(r.Role.RoleName)}, field{"path", quote(r.Role.Path)},
			field{"max_session_duration", strconv.Itoa(int(r.Role.MaxSessionDuration))}, field{"assume_role_policy", doc}))
		for _, l := range g.m.Links {
			if l.From != r.AwsID || l.Type != "attached" {
				continue
			}
			arnRef, err := g.ref(l.To, "arn")
			if err != nil {
				return err
			}
			g.resource(nil, "aws_iam_role_policy_attachment", name+"_"+g.names[l.To], body(
				field{"role", "aws_iam_role." + name + ".name"}, field{"policy_arn", arnRef}))
		}
	}
	for _, r := range g.m.OfKind(discover.KindRolePolicy) {
		role, ok := roles[r.RolePolicy.RoleName]
		if !ok {
			return fmt.Errorf("inline policy %s: role %s is not in the map", r.Name, r.RolePolicy.RoleName)
		}
		doc, err := policyHCL(r.RolePolicy.Document, src, dst, 2)
		if err != nil {
			return fmt.Errorf("inline policy %s: %w", r.Name, err)
		}
		g.resource(r, "aws_iam_role_policy", g.names[r.AwsID], body(
			field{"name", quote(r.RolePolicy.PolicyName)}, field{"role", "aws_iam_role." + role + ".id"}, field{"policy", doc}))
	}
	for _, r := range g.m.OfKind(discover.KindInstanceProfile) {
		if len(r.InstanceProfile.Roles) == 0 {
			continue
		}
		role, ok := roles[r.InstanceProfile.Roles[0]]
		if !ok {
			return fmt.Errorf("instance profile %s: role %s is not in the map", r.Name, r.InstanceProfile.Roles[0])
		}
		g.resource(r, "aws_iam_instance_profile", g.names[r.AwsID], body(
			field{"name", quote(r.InstanceProfile.ProfileName)}, field{"path", quote(r.InstanceProfile.Path)},
			field{"role", "aws_iam_role." + role + ".name"}))
	}
	return nil
}

func (g *gen) buckets() error {
	for _, r := range g.m.OfKind(discover.KindBucket) {
		name := g.names[r.AwsID]
		addr := "aws_s3_bucket." + name
		g.blocks = append(g.blocks, fmt.Sprintf("import {\n  to = %s\n  id = %q\n}\n", addr, r.Bucket.BucketName))
		g.resource(r, "aws_s3_bucket", name, body(field{"bucket", quote(r.Bucket.BucketName)}, field{"tags", tagsHCL(g.tags(r), 2)}))
		g.plan = append(g.plan, CopyItem{Address: addr, SourceBucket: r.Bucket.BucketName})
		g.diffs = append(g.diffs, fmt.Sprintf("s3_bucket %s: created and filled by the copy, then adopted with an import block", r.Bucket.BucketName))
	}
	return nil
}

func (g *gen) loadBalancers() error {
	for _, r := range g.m.OfKind(discover.KindTargetGroup) {
		tg := r.TargetGroup
		vpc, err := g.ref(tg.VpcID, "id")
		if err != nil {
			return err
		}
		fs := []field{{"name", quote(tg.TGName)}, {"port", strconv.Itoa(int(tg.Port))}, {"protocol", quote(tg.Protocol)},
			{"vpc_id", vpc}, {"target_type", quote(tg.TargetType)}}
		if v := tg.Attributes["deregistration_delay.timeout_seconds"]; v != "" && v != "300" {
			fs = append(fs, field{"deregistration_delay", v})
		}
		if tg.Protocol == "TCP" || tg.Protocol == "UDP" || tg.Protocol == "TCP_UDP" || tg.Protocol == "TLS" {
			if v := tg.Attributes["preserve_client_ip.enabled"]; v != "" {
				fs = append(fs, field{"preserve_client_ip", v})
			}
		}
		hc := tg.HealthCheck
		var hb strings.Builder
		fmt.Fprintf(&hb, "  health_check {\n    protocol            = %q\n    port                = %q\n", hc.Protocol, hc.Port)
		if hc.Path != "" {
			fmt.Fprintf(&hb, "    path                = %q\n", hc.Path)
		}
		if hc.Matcher != "" {
			fmt.Fprintf(&hb, "    matcher             = %q\n", hc.Matcher)
		}
		fmt.Fprintf(&hb, "    interval            = %d\n    timeout             = %d\n    healthy_threshold   = %d\n    unhealthy_threshold = %d\n  }\n",
			hc.IntervalSeconds, hc.TimeoutSeconds, hc.HealthyThreshold, hc.UnhealthyThreshold)
		fs = append(fs, raw(hb.String()), field{"tags", tagsHCL(g.tags(r), 2)})
		g.resource(r, "aws_lb_target_group", g.names[r.AwsID], body(fs...))
	}
	for _, r := range g.m.OfKind(discover.KindLoadBalancer) {
		lb := r.LoadBalancer
		subnets, err := g.refs(lb.Subnets, "id")
		if err != nil {
			return err
		}
		fs := []field{{"name", quote(lb.LBName)}, {"internal", strconv.FormatBool(lb.Scheme == "internal")},
			{"load_balancer_type", quote(lb.Type)}}
		if len(lb.SecurityGroups) > 0 {
			sgs, err := g.refs(lb.SecurityGroups, "id")
			if err != nil {
				return err
			}
			fs = append(fs, field{"security_groups", sgs})
		}
		fs = append(fs, field{"subnets", subnets})
		if lb.Type == "network" && lb.Attributes["load_balancing.cross_zone.enabled"] == "true" {
			fs = append(fs, field{"enable_cross_zone_load_balancing", "true"})
		}
		if lb.Type == "application" {
			if v := lb.Attributes["idle_timeout.timeout_seconds"]; v != "" && v != "60" {
				fs = append(fs, field{"idle_timeout", v})
			}
		}
		fs = append(fs, field{"tags", tagsHCL(g.tags(r), 2)})
		name := g.names[r.AwsID]
		g.resource(r, "aws_lb", name, body(fs...))
		g.blocks = append(g.blocks, fmt.Sprintf("output %q {\n  value = aws_lb.%s.dns_name\n}\n", name+"_dns", name))
	}
	for _, r := range g.m.OfKind(discover.KindListener) {
		l := r.Listener
		lbName := g.names[l.LoadBalancerARN]
		tgRef, err := g.ref(l.DefaultActions[0].TargetGroupARN, "arn")
		if err != nil {
			return err
		}
		g.resource(r, "aws_lb_listener", fmt.Sprintf("%s_%s_%d", lbName, strings.ToLower(l.Protocol), l.Port), body(
			field{"load_balancer_arn", "aws_lb." + lbName + ".arn"}, field{"port", strconv.Itoa(int(l.Port))},
			field{"protocol", quote(l.Protocol)},
			raw(fmt.Sprintf("  default_action {\n    type             = \"forward\"\n    target_group_arn = %s\n  }\n", tgRef))))
	}
	return nil
}

func (g *gen) instances() error {
	insts := g.m.OfKind(discover.KindInstance)
	sort.Slice(insts, func(a, b int) bool { return g.names[insts[a].AwsID] < g.names[insts[b].AwsID] })
	for _, r := range insts {
		in := r.Instance
		name := g.names[r.AwsID]
		addr := "aws_instance." + name
		var root *discover.Resource
		var rootDelete bool
		var data []discover.BlockDevice
		for _, b := range in.BlockDevices {
			v, ok := g.byID[b.VolumeID]
			if !ok {
				return fmt.Errorf("instance %s: volume %s is not in the map", displayName(r), b.VolumeID)
			}
			if b.DeviceName == in.RootDeviceName {
				root = v
				g.plan = append(g.plan, CopyItem{Address: addr, SourceVolumeID: v.AwsID, SizeGiB: v.Volume.SizeGiB, Root: true,
					InstanceID: r.AwsID, InstanceName: displayName(r), Device: b.DeviceName, AZ: g.az(v.AvailabilityZone),
					Architecture: in.Architecture, BootMode: in.BootMode, KeepOnTermination: !b.DeleteOnTermination})
				rootDelete = b.DeleteOnTermination
			} else {
				data = append(data, b)
			}
		}
		if root == nil {
			return fmt.Errorf("instance %s: no EBS root volume", displayName(r))
		}
		sub, err := g.ref(in.SubnetID, "id")
		if err != nil {
			return err
		}
		sgs, err := g.refs(in.SecurityGroups, "id")
		if err != nil {
			return err
		}
		fs := []field{{"ami", fmt.Sprintf("var.copy_results.root_ami[%q]", addr)}, {"instance_type", quote(in.InstanceType)},
			{"subnet_id", sub}, {"private_ip", quote(in.PrivateIP)}, {"vpc_security_group_ids", sgs}}
		if in.KeyName != "" {
			if _, ok := g.byID["key:"+in.KeyName]; ok {
				k, _ := g.ref("key:"+in.KeyName, "key_name")
				fs = append(fs, field{"key_name", k})
			}
		}
		if in.InstanceProfileARN != "" {
			p, err := g.ref(in.InstanceProfileARN, "name")
			if err != nil {
				return err
			}
			fs = append(fs, field{"iam_instance_profile", p})
		}
		var mb strings.Builder
		if in.HTTPTokens != "" {
			fmt.Fprintf(&mb, "  metadata_options {\n    http_tokens                 = %q\n    http_put_response_hop_limit = %d\n  }\n", in.HTTPTokens, max(in.HTTPHopLimit, 1))
		}
		fmt.Fprintf(&mb, "  root_block_device {\n    volume_size           = %d\n    volume_type           = %q\n    delete_on_termination = %t\n  }\n",
			root.Volume.SizeGiB, root.Volume.VolumeType, rootDelete)
		ud := "user-data/" + name + ".sh"
		g.files[ud] = []byte(g.userData(r, len(data) > 0))
		fs = append(fs, raw(mb.String()), field{"user_data", fmt.Sprintf("file(\"${path.module}/%s\")", ud)},
			field{"tags", tagsHCL(g.tags(r), 2)})
		g.resource(r, "aws_instance", name, body(fs...))
		g.blocks = append(g.blocks, fmt.Sprintf("output %q {\n  value = aws_instance.%s.id\n}\n", name+"_id", name))

		for _, b := range data {
			v := g.byID[b.VolumeID]
			vn := g.names[v.AwsID]
			vaddr := "aws_ebs_volume." + vn
			g.plan = append(g.plan, CopyItem{Address: vaddr, SourceVolumeID: v.AwsID, SizeGiB: v.Volume.SizeGiB,
				InstanceID: r.AwsID, InstanceName: displayName(r), Device: b.DeviceName, AZ: g.az(v.AvailabilityZone)})
			g.blocks = append(g.blocks, fmt.Sprintf("import {\n  to = %s\n  id = var.copy_results.volumes[%q]\n}\n", vaddr, vaddr))
			g.resource(v, "aws_ebs_volume", vn, body(
				field{"availability_zone", quote(g.az(v.AvailabilityZone))}, field{"size", strconv.Itoa(int(v.Volume.SizeGiB))},
				field{"type", quote(v.Volume.VolumeType)}, field{"tags", tagsHCL(g.tags(v), 2)}))
			g.resource(nil, "aws_volume_attachment", vn, body(
				field{"device_name", quote(b.DeviceName)}, field{"volume_id", vaddr + ".id"}, field{"instance_id", addr + ".id"}))
		}
	}
	return nil
}

func (g *gen) targets() error {
	for _, r := range g.m.OfKind(discover.KindTargetGroup) {
		for _, t := range r.TargetGroup.Targets {
			ti, ok := g.byID[t.ID]
			if !ok || ti.Kind != discover.KindInstance {
				g.diffs = append(g.diffs, fmt.Sprintf("target_group %s: target %s is outside the migration and is not registered", r.Name, t.ID))
				continue
			}
			g.resource(nil, "aws_lb_target_group_attachment", g.names[r.AwsID]+"_"+g.names[t.ID], body(
				field{"target_group_arn", "aws_lb_target_group." + g.names[r.AwsID] + ".arn"},
				field{"target_id", "aws_instance." + g.names[t.ID] + ".id"}, field{"port", strconv.Itoa(int(t.Port))}))
		}
	}
	return nil
}

// awsConfigKeys are app config keys that usually name an AWS endpoint, Region
// or CA bundle. The generator reports them and leaves the file alone.
var awsConfigKeys = []string{"ca_bundle", "region", "s3_endpoint"}

// noteConfigKeys lists, for the customer, the config keys of an instance that
// may still point at AWS.
func (g *gen) noteConfigKeys(r *discover.Resource) {
	for _, cf := range r.Instance.UserData.ConfigFiles {
		var hits []string
		for _, k := range cf.Keys {
			if slices.Contains(awsConfigKeys, k) {
				hits = append(hits, k)
			}
		}
		if len(hits) > 0 {
			g.diffs = append(g.diffs, fmt.Sprintf("instance %s: %s sets %s; Spinifex does not change it, so check that it does not point at AWS",
				displayName(r), cf.Path, strings.Join(hits, ", ")))
		}
	}
}

const guestCAPath = "/etc/spinifex-migration/ca.pem"

// userData is a script for the copied root: the instance is already set up,
// so it only trusts the Spinifex CA and waits for the copied data volumes. It
// does not change the application.
func (g *gen) userData(r *discover.Resource, hasData bool) string {
	g.noteConfigKeys(r)
	var b strings.Builder
	b.WriteString(`#!/bin/bash
# Spinifex migration: this root is a copy of the AWS root and is already set
# up. Trust the Spinifex CA and mount the copied data volumes.
set -uo pipefail
exec >> /var/log/spinifex-migration.log 2>&1
echo "spinifex-migration: start $(date -Is)"
install -d -m 0755 /etc/spinifex-migration
`)
	fmt.Fprintf(&b, "echo '%s' | base64 -d > %s\n", base64.StdEncoding.EncodeToString(g.opt.CAPEM), guestCAPath)
	b.WriteString(`if [ -d /usr/local/share/ca-certificates ]; then
  cp ` + guestCAPath + ` /usr/local/share/ca-certificates/spinifex-migration.crt
  update-ca-certificates >/dev/null 2>&1 || true
fi
`)
	b.WriteString(`cat > /usr/local/sbin/spinifex-migration-settle <<'SH'
#!/bin/bash
# Mount every fstab entry once its copied volume is attached, then start the
# units that the boot could not start without it.
set -uo pipefail
missing=0
while read -r dev mnt fstype opts _; do
  case "$dev" in ''|'#'*) continue ;; esac
  case "$fstype" in swap|tmpfs|proc|sysfs|devpts|none) continue ;; esac
  case "$mnt" in /|/boot|/boot/efi) continue ;; esac
  mountpoint -q "$mnt" && continue
  mount "$mnt" 2>/dev/null || { echo "spinifex-migration: $mnt not ready"; missing=1; }
done < /etc/fstab
[ "$missing" = 0 ] || exit 1
systemctl reset-failed
systemctl start --no-block default.target
`)
	b.WriteString(`echo "spinifex-migration: settled $(date -Is)"
SH
chmod 0755 /usr/local/sbin/spinifex-migration-settle
cat > /etc/systemd/system/spinifex-migration-settle.service <<'UNIT'
[Unit]
Description=Spinifex migration: wait for the copied data volumes
After=network-online.target
StartLimitIntervalSec=0
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/spinifex-migration-settle
Restart=on-failure
RestartSec=5
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable spinifex-migration-settle.service
`)
	if hasData {
		b.WriteString("systemctl start --no-block spinifex-migration-settle.service\n")
	} else {
		b.WriteString("systemctl start spinifex-migration-settle.service\n")
	}
	b.WriteString("echo \"spinifex-migration: done $(date -Is)\"\n")
	return b.String()
}

func (g *gen) differencesDoc() string {
	var b strings.Builder
	b.WriteString("# Differences from the AWS source\n\n")
	fmt.Fprintf(&b, "Source: AWS account %s, %s, selector %s.\n\n", g.m.Source.AwsAccountID, g.m.Source.Region, g.m.Source.Selector)
	for _, d := range g.diffs {
		b.WriteString("- " + d + "\n")
	}
	return b.String()
}

const readme = `# Spinifex migration project

Spinifex applied this project after it copied the volumes and buckets.
To apply it again yourself:

    export AWS_CA_BUNDLE=$PWD/spinifex-ca.pem
    export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...   # a Spinifex key of the target account
    tofu init
    tofu apply

copy-results.auto.tfvars.json holds the AMI of each copied root and the ID of
each copied data volume. endpoints.auto.tfvars.json holds the Spinifex service
URLs. DIFFERENCES.md lists what changed from AWS.
`

// EndpointsFile holds the service URLs of the node that applies the project.
// Each node writes its own, so it is not part of the project's identity.
const EndpointsFile = "endpoints.auto.tfvars.json"

// EndpointsVars renders EndpointsFile. It holds the endpoints only.
func EndpointsVars(e Endpoints) []byte {
	b, _ := json.MarshalIndent(map[string]Endpoints{"spinifex_endpoints": e}, "", "  ") //nolint:errchkjson // strings always encode
	return append(b, '\n')
}

// NodeEndpoint is the https URL of a service host on one node. A wildcard
// or loopback bind takes the node's advertised address.
func NodeEndpoint(hostPort, advertiseIP string) string {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) {
		host = advertiseIP
	}
	if host == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(host, port)
}

// CopyResultsFile renders copy-results.auto.tfvars.json.
func CopyResultsFile(cr CopyResults) []byte {
	if cr.RootAMI == nil {
		cr.RootAMI = map[string]string{}
	}
	if cr.Volumes == nil {
		cr.Volumes = map[string]string{}
	}
	b, _ := json.MarshalIndent(map[string]CopyResults{"copy_results": cr}, "", "  ") //nolint:errchkjson // maps of strings always encode
	return append(b, '\n')
}
