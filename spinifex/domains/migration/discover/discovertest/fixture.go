// Package discovertest builds a resource map shaped like a small web shop:
// one VPC, NAT, an NLB in front of two web instances, a database with a data
// volume, an IAM role and a bucket.
package discovertest

import "github.com/mulgadc/spinifex/spinifex/domains/migration/discover"

// Shop returns a fresh map. Callers may change it.
func Shop() *discover.Map {
	tags := func(name string) map[string]string {
		return map[string]string{"Name": name, "Project": "shop"}
	}
	inst := func(id, name, ip, root string, data ...discover.BlockDevice) discover.Resource {
		bd := append([]discover.BlockDevice{{DeviceName: "/dev/sda1", VolumeID: root, DeleteOnTermination: true}}, data...)
		return discover.Resource{AwsID: id, Kind: discover.KindInstance, TerraformType: "aws_instance", Name: name,
			AvailabilityZone: "ap-southeast-2a", Tags: tags(name), Instance: &discover.Instance{
				InstanceType: "t3.micro", ImageID: "ami-0aaa", SubnetID: "subnet-priv", VpcID: "vpc-1",
				SecurityGroups: []string{"sg-web"}, PrivateIP: ip, RootDeviceName: "/dev/sda1",
				InstanceProfileARN: "arn:aws:iam::111122223333:instance-profile/shop-web",
				HTTPTokens:         "required", HTTPHopLimit: 2, BlockDevices: bd, Architecture: "x86_64",
				PlatformDetails: "Linux/UNIX",
				State:           "running",
				UserData: discover.UserDataHints{Present: true,
					ConfigFiles: []discover.ConfigFile{{Path: "/etc/shop/shop.json", Keys: []string{"bucket", "ca_bundle", "db_host", "region", "s3_endpoint"}}},
					Units:       []string{"shop.service"}}}}
	}
	vol := func(id, name, inst, dev string, size int32, root bool) discover.Resource {
		return discover.Resource{AwsID: id, Kind: discover.KindVolume, TerraformType: "aws_ebs_volume", Name: name,
			AvailabilityZone: "ap-southeast-2a", Tags: tags(name), Volume: &discover.Volume{SizeGiB: size, VolumeType: "gp3",
				IOPS: 3000, Throughput: 125, InstanceID: inst, Device: dev, Root: root}}
	}
	db := inst("i-db", "shop-db", "10.0.1.10", "vol-dbroot", discover.BlockDevice{DeviceName: "/dev/sdf", VolumeID: "vol-dbdata"})
	db.Instance.InstanceProfileARN = ""
	db.Instance.UserData = discover.UserDataHints{Present: true, Units: []string{"db-setup.service"}}
	return &discover.Map{
		Source: discover.Source{AwsAccountID: "111122223333", Region: "ap-southeast-2", Selector: "tag:Project=shop"},
		Resources: []discover.Resource{
			{AwsID: "vpc-1", Kind: discover.KindVPC, TerraformType: "aws_vpc", Tags: tags("shop-vpc"),
				VPC: &discover.VPC{CidrBlock: "10.0.0.0/16", EnableDNSSupport: true, EnableDNSHostnames: true}},
			{AwsID: "subnet-pub", Kind: discover.KindSubnet, TerraformType: "aws_subnet", AvailabilityZone: "ap-southeast-2a",
				Tags: tags("shop-public"), Subnet: &discover.Subnet{VpcID: "vpc-1", CidrBlock: "10.0.0.0/24", MapPublicIPOnLaunch: true}},
			{AwsID: "subnet-priv", Kind: discover.KindSubnet, TerraformType: "aws_subnet", AvailabilityZone: "ap-southeast-2a",
				Tags: tags("shop-private"), Subnet: &discover.Subnet{VpcID: "vpc-1", CidrBlock: "10.0.1.0/24"}},
			{AwsID: "igw-1", Kind: discover.KindInternetGateway, TerraformType: "aws_internet_gateway", Tags: tags("shop-igw"),
				InternetGateway: &discover.InternetGateway{VpcID: "vpc-1"}},
			{AwsID: "eipalloc-1", Kind: discover.KindEIP, TerraformType: "aws_eip", Tags: tags("shop-nat"),
				EIP: &discover.EIP{PublicIP: "3.3.3.3", Domain: "vpc"}},
			{AwsID: "nat-1", Kind: discover.KindNATGateway, TerraformType: "aws_nat_gateway", Tags: tags("shop-nat"),
				NATGateway: &discover.NATGateway{VpcID: "vpc-1", SubnetID: "subnet-pub", ConnectivityType: "public", AllocationID: "eipalloc-1"}},
			{AwsID: "rtb-main", Kind: discover.KindRouteTable, TerraformType: "aws_route_table",
				RouteTable: &discover.RouteTable{VpcID: "vpc-1", Main: true}},
			{AwsID: "rtb-pub", Kind: discover.KindRouteTable, TerraformType: "aws_route_table", Tags: tags("shop-public"),
				RouteTable: &discover.RouteTable{VpcID: "vpc-1", Routes: []discover.Route{{Destination: "0.0.0.0/0", GatewayID: "igw-1"}},
					Associations: []string{"subnet-pub"}}},
			{AwsID: "rtb-priv", Kind: discover.KindRouteTable, TerraformType: "aws_route_table", Tags: tags("shop-private"),
				RouteTable: &discover.RouteTable{VpcID: "vpc-1", Routes: []discover.Route{{Destination: "0.0.0.0/0", NATGatewayID: "nat-1"}},
					Associations: []string{"subnet-priv"}}},
			{AwsID: "sg-default", Kind: discover.KindSecurityGroup, TerraformType: "aws_security_group", Name: "default",
				SecurityGroup: &discover.SecurityGroup{GroupName: "default", Description: "default VPC security group", VpcID: "vpc-1"}},
			{AwsID: "sg-web", Kind: discover.KindSecurityGroup, TerraformType: "aws_security_group", Name: "shop-web",
				SecurityGroup: &discover.SecurityGroup{GroupName: "shop-web", Description: "web ${tier}", VpcID: "vpc-1"}},
			{AwsID: "sg-nlb", Kind: discover.KindSecurityGroup, TerraformType: "aws_security_group", Name: "shop-nlb",
				SecurityGroup: &discover.SecurityGroup{GroupName: "shop-nlb", Description: "nlb", VpcID: "vpc-1"}},
			{AwsID: "sgr-1", Kind: discover.KindSecurityRule, TerraformType: "aws_vpc_security_group_ingress_rule",
				SecurityRule: &discover.SecurityRule{GroupID: "sg-nlb", Protocol: "tcp", FromPort: 80, ToPort: 80, CidrIPv4: "203.0.113.7/32"}},
			{AwsID: "sgr-2", Kind: discover.KindSecurityRule, TerraformType: "aws_vpc_security_group_ingress_rule",
				SecurityRule: &discover.SecurityRule{GroupID: "sg-web", Protocol: "tcp", FromPort: 80, ToPort: 80, ReferencedGroupID: "sg-nlb"}},
			{AwsID: "sgr-3", Kind: discover.KindSecurityRule, TerraformType: "aws_vpc_security_group_egress_rule",
				SecurityRule: &discover.SecurityRule{GroupID: "sg-web", Egress: true, Protocol: "-1", CidrIPv4: "0.0.0.0/0"}},
			{AwsID: "sgr-4", Kind: discover.KindSecurityRule, TerraformType: "aws_vpc_security_group_ingress_rule",
				SecurityRule: &discover.SecurityRule{GroupID: "sg-default", Protocol: "-1", ReferencedGroupID: "sg-default"}},
			inst("i-web1", "shop-web-1", "10.0.1.21", "vol-web1"),
			inst("i-web2", "shop-web-2", "10.0.1.22", "vol-web2"),
			db,
			vol("vol-web1", "shop-web-1-root", "i-web1", "/dev/sda1", 8, true),
			vol("vol-web2", "shop-web-2-root", "i-web2", "/dev/sda1", 8, true),
			vol("vol-dbroot", "shop-db-root", "i-db", "/dev/sda1", 8, true),
			vol("vol-dbdata", "shop-db-data", "i-db", "/dev/sdf", 4, false),
			{AwsID: "ami-0aaa", Kind: discover.KindImage, TerraformType: "data.aws_ami", Name: "ubuntu-noble",
				Image: &discover.Image{ImageName: "ubuntu-noble", OwnerID: "099720109477"}},
			{AwsID: "arn:aws:iam::111122223333:instance-profile/shop-web", Kind: discover.KindInstanceProfile,
				TerraformType: "aws_iam_instance_profile", Name: "shop-web",
				InstanceProfile: &discover.InstanceProfile{ProfileName: "shop-web", Path: "/", Roles: []string{"shop-web"}}},
			{AwsID: "arn:aws:iam::111122223333:role/shop-web", Kind: discover.KindRole, TerraformType: "aws_iam_role", Name: "shop-web",
				Role: &discover.Role{RoleName: "shop-web", Path: "/", MaxSessionDuration: 3600,
					AssumeRolePolicy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`}},
			{AwsID: "arn:aws:iam::111122223333:policy/shop-s3", Kind: discover.KindManagedPolicy, TerraformType: "aws_iam_policy", Name: "shop-s3",
				ManagedPolicy: &discover.ManagedPolicy{PolicyName: "shop-s3", Path: "/",
					Document: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::shop-assets/*"]}]}`}},
			{AwsID: "arn:aws:elasticloadbalancing:ap-southeast-2:111122223333:loadbalancer/net/shop/abc", Kind: discover.KindLoadBalancer,
				TerraformType: "aws_lb", Name: "shop", Tags: tags("shop-nlb"), LoadBalancer: &discover.LoadBalancer{LBName: "shop", Type: "network",
					Scheme: "internet-facing", VpcID: "vpc-1", Subnets: []string{"subnet-pub"}, Zones: []string{"ap-southeast-2a"},
					SecurityGroups: []string{"sg-nlb"}, Attributes: map[string]string{"load_balancing.cross_zone.enabled": "true"}}},
			{AwsID: "arn:aws:elasticloadbalancing:ap-southeast-2:111122223333:listener/net/shop/abc/l1", Kind: discover.KindListener,
				TerraformType: "aws_lb_listener", Listener: &discover.Listener{
					LoadBalancerARN: "arn:aws:elasticloadbalancing:ap-southeast-2:111122223333:loadbalancer/net/shop/abc",
					Port:            80, Protocol: "TCP", DefaultActions: []discover.ListenerAction{{Type: "forward",
						TargetGroupARN: "arn:aws:elasticloadbalancing:ap-southeast-2:111122223333:targetgroup/shop-web/def"}}}},
			{AwsID: "arn:aws:elasticloadbalancing:ap-southeast-2:111122223333:targetgroup/shop-web/def", Kind: discover.KindTargetGroup,
				TerraformType: "aws_lb_target_group", Name: "shop-web", Tags: tags("shop-web-tg"), TargetGroup: &discover.TargetGroup{
					TGName: "shop-web", Port: 80, Protocol: "TCP", VpcID: "vpc-1", TargetType: "instance",
					HealthCheck: discover.HealthCheck{Protocol: "HTTP", Port: "traffic-port", Path: "/health", Matcher: "200",
						IntervalSeconds: 10, TimeoutSeconds: 6, HealthyThreshold: 2, UnhealthyThreshold: 2},
					Attributes: map[string]string{"deregistration_delay.timeout_seconds": "30", "preserve_client_ip.enabled": "true"},
					Targets:    []discover.Target{{ID: "i-web1", Port: 80}, {ID: "i-web2", Port: 80}}}},
			{AwsID: "arn:aws:s3:::shop-assets", Kind: discover.KindBucket, TerraformType: "aws_s3_bucket", Name: "shop-assets",
				Tags: map[string]string{"Project": "shop"}, Bucket: &discover.Bucket{BucketName: "shop-assets", EncryptionAlgo: "AES256",
					PublicAccessBlock: "all", AllPublicBlocked: true, ObjectOwnership: "BucketOwnerEnforced"}},
		},
		Links: []discover.Link{
			{From: "arn:aws:iam::111122223333:instance-profile/shop-web", To: "arn:aws:iam::111122223333:role/shop-web", Type: "role"},
			{From: "arn:aws:iam::111122223333:role/shop-web", To: "arn:aws:iam::111122223333:policy/shop-s3", Type: "attached"},
		},
	}
}
