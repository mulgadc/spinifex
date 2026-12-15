// Package discover reads an AWS workload through the discovery role into a
// typed resource map, and checks each resource against what Spinifex offers.
package discover

// Resource kinds. Each kind fills exactly one of the typed fields of Resource.
const (
	KindVPC              = "vpc"
	KindSubnet           = "subnet"
	KindInternetGateway  = "internet_gateway"
	KindNATGateway       = "nat_gateway"
	KindEIP              = "eip"
	KindRouteTable       = "route_table"
	KindSecurityGroup    = "security_group"
	KindSecurityRule     = "security_group_rule"
	KindInstance         = "instance"
	KindVolume           = "ebs_volume"
	KindKeyPair          = "key_pair"
	KindImage            = "ami"
	KindInstanceProfile  = "instance_profile"
	KindRole             = "iam_role"
	KindRolePolicy       = "iam_role_policy"
	KindManagedPolicy    = "iam_policy"
	KindLoadBalancer     = "load_balancer"
	KindListener         = "listener"
	KindTargetGroup      = "target_group"
	KindBucket           = "s3_bucket"
	KindAutoScalingGroup = "autoscaling_group"
	KindConnectEndpoint  = "instance_connect_endpoint"
)

// Verdict statuses of one resource.
const (
	StatusSupported       = "supported"
	StatusWithDifferences = "supported-with-differences"
	StatusNotSupported    = "not-supported"
)

// Map is the result of one discovery: the resources, the typed links between
// them, and the calls that failed.
type Map struct {
	Source    Source     `json:"source"`
	Resources []Resource `json:"resources"`
	Links     []Link     `json:"links"`
	Findings  []Finding  `json:"findings,omitempty"`
}

// Source describes the AWS side that was read.
type Source struct {
	AwsAccountID      string   `json:"awsAccountId"`
	Region            string   `json:"region"`
	Selector          string   `json:"selector,omitempty"`
	AvailabilityZones []string `json:"availabilityZones,omitempty"`
	APICalls          int      `json:"apiCalls"`
	Seconds           float64  `json:"seconds"`
}

// Finding is an AWS call that failed during discovery.
type Finding struct {
	Call  string `json:"call"`
	Error string `json:"error"`
}

// Link is a typed edge, such as a subnet "in" a VPC.
type Link struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Type   string `json:"type"`
	Detail string `json:"detail,omitempty"`
}

// Resource is one AWS resource with its verdict.
type Resource struct {
	AwsID            string            `json:"awsId"`
	Kind             string            `json:"kind"`
	TerraformType    string            `json:"terraformType"`
	Name             string            `json:"name,omitempty"`
	AvailabilityZone string            `json:"availabilityZone,omitempty"`
	Tags             map[string]string `json:"tags,omitempty"`

	Status      string   `json:"status,omitempty"`
	Differences []string `json:"differences,omitempty"`
	Evidence    []string `json:"evidence,omitempty"`

	VPC             *VPC              `json:"vpc,omitempty"`
	Subnet          *Subnet           `json:"subnet,omitempty"`
	InternetGateway *InternetGateway  `json:"internetGateway,omitempty"`
	NATGateway      *NATGateway       `json:"natGateway,omitempty"`
	EIP             *EIP              `json:"eip,omitempty"`
	RouteTable      *RouteTable       `json:"routeTable,omitempty"`
	SecurityGroup   *SecurityGroup    `json:"securityGroup,omitempty"`
	SecurityRule    *SecurityRule     `json:"securityRule,omitempty"`
	Instance        *Instance         `json:"instance,omitempty"`
	Volume          *Volume           `json:"volume,omitempty"`
	KeyPair         *KeyPair          `json:"keyPair,omitempty"`
	Image           *Image            `json:"image,omitempty"`
	InstanceProfile *InstanceProfile  `json:"instanceProfile,omitempty"`
	Role            *Role             `json:"role,omitempty"`
	RolePolicy      *RolePolicy       `json:"rolePolicy,omitempty"`
	ManagedPolicy   *ManagedPolicy    `json:"managedPolicy,omitempty"`
	LoadBalancer    *LoadBalancer     `json:"loadBalancer,omitempty"`
	Listener        *Listener         `json:"listener,omitempty"`
	TargetGroup     *TargetGroup      `json:"targetGroup,omitempty"`
	Bucket          *Bucket           `json:"bucket,omitempty"`
	Other           map[string]string `json:"other,omitempty"`
}

// VPC attributes.
type VPC struct {
	CidrBlock          string `json:"cidrBlock"`
	EnableDNSSupport   bool   `json:"enableDnsSupport"`
	EnableDNSHostnames bool   `json:"enableDnsHostnames"`
	InstanceTenancy    string `json:"instanceTenancy"`
}

// Subnet attributes.
type Subnet struct {
	VpcID               string `json:"vpcId"`
	CidrBlock           string `json:"cidrBlock"`
	AvailabilityZoneID  string `json:"availabilityZoneId"`
	MapPublicIPOnLaunch bool   `json:"mapPublicIpOnLaunch"`
}

// InternetGateway attributes.
type InternetGateway struct {
	VpcID string `json:"vpcId"`
}

// NATGateway attributes.
type NATGateway struct {
	VpcID            string `json:"vpcId"`
	SubnetID         string `json:"subnetId"`
	ConnectivityType string `json:"connectivityType"`
	AllocationID     string `json:"allocationId,omitempty"`
	PublicIP         string `json:"publicIp,omitempty"`
}

// EIP attributes.
type EIP struct {
	PublicIP           string `json:"publicIp"`
	Domain             string `json:"domain"`
	AssociationID      string `json:"associationId,omitempty"`
	NetworkInterfaceID string `json:"networkInterfaceId,omitempty"`
}

// Route is a route the customer created.
type Route struct {
	Destination  string `json:"destination"`
	GatewayID    string `json:"gatewayId,omitempty"`
	NATGatewayID string `json:"natGatewayId,omitempty"`
}

// RouteTable attributes.
type RouteTable struct {
	VpcID        string   `json:"vpcId"`
	Main         bool     `json:"main"`
	Routes       []Route  `json:"routes,omitempty"`
	Associations []string `json:"associations,omitempty"`
}

// SecurityGroup attributes.
type SecurityGroup struct {
	GroupName   string `json:"groupName"`
	Description string `json:"description"`
	VpcID       string `json:"vpcId"`
}

// SecurityRule attributes.
type SecurityRule struct {
	GroupID           string `json:"groupId"`
	Egress            bool   `json:"egress"`
	Protocol          string `json:"protocol"`
	FromPort          int32  `json:"fromPort"`
	ToPort            int32  `json:"toPort"`
	CidrIPv4          string `json:"cidrIpv4,omitempty"`
	CidrIPv6          string `json:"cidrIpv6,omitempty"`
	ReferencedGroupID string `json:"referencedGroupId,omitempty"`
	Description       string `json:"description,omitempty"`
}

// BlockDevice is one EBS mapping of an instance.
type BlockDevice struct {
	DeviceName          string `json:"deviceName"`
	VolumeID            string `json:"volumeId"`
	DeleteOnTermination bool   `json:"deleteOnTermination"`
}

// ConfigFile is a JSON file that the instance's user data writes, with the
// names of its keys. The values are never kept: they can hold secrets.
type ConfigFile struct {
	Path string   `json:"path"`
	Keys []string `json:"keys"`
}

// UserDataHints is what the generator needs from the user data.
type UserDataHints struct {
	Present     bool         `json:"present"`
	ConfigFiles []ConfigFile `json:"configFiles,omitempty"`
	Units       []string     `json:"units,omitempty"`
}

// Instance attributes.
type Instance struct {
	InstanceType       string        `json:"instanceType"`
	ImageID            string        `json:"imageId"`
	SubnetID           string        `json:"subnetId"`
	VpcID              string        `json:"vpcId"`
	KeyName            string        `json:"keyName,omitempty"`
	SecurityGroups     []string      `json:"securityGroups"`
	PrivateIP          string        `json:"privateIp"`
	PublicIP           string        `json:"publicIp,omitempty"`
	RootDeviceName     string        `json:"rootDeviceName"`
	InstanceProfileARN string        `json:"instanceProfileArn,omitempty"`
	HTTPTokens         string        `json:"httpTokens,omitempty"`
	HTTPHopLimit       int32         `json:"httpHopLimit,omitempty"`
	BlockDevices       []BlockDevice `json:"blockDevices"`
	Architecture       string        `json:"architecture"`
	BootMode           string        `json:"bootMode,omitempty"`
	PlatformDetails    string        `json:"platformDetails"`
	State              string        `json:"state"`
	UserData           UserDataHints `json:"userData"`
}

// Volume attributes.
type Volume struct {
	SizeGiB    int32  `json:"sizeGiB"`
	VolumeType string `json:"volumeType"`
	IOPS       int32  `json:"iops,omitempty"`
	Throughput int32  `json:"throughput,omitempty"`
	Encrypted  bool   `json:"encrypted"`
	KMSKeyID   string `json:"kmsKeyId,omitempty"`
	SnapshotID string `json:"snapshotId,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Device     string `json:"device,omitempty"`
	Root       bool   `json:"root"`
}

// KeyPair attributes.
type KeyPair struct {
	KeyName   string `json:"keyName"`
	KeyPairID string `json:"keyPairId"`
	KeyType   string `json:"keyType"`
	PublicKey string `json:"publicKey"`
}

// Image attributes.
type Image struct {
	ImageName       string `json:"imageName"`
	OwnerID         string `json:"ownerId"`
	PlatformDetails string `json:"platformDetails,omitempty"`
	BootMode        string `json:"bootMode,omitempty"`
}

// InstanceProfile attributes.
type InstanceProfile struct {
	ProfileName string   `json:"profileName"`
	Path        string   `json:"path"`
	Roles       []string `json:"roles"`
	// ReadErrors are the IAM reads of the profile's roles that failed.
	ReadErrors []string `json:"readErrors,omitempty"`
}

// Role attributes. Policy documents are JSON text.
type Role struct {
	RoleName           string `json:"roleName"`
	Path               string `json:"path"`
	AssumeRolePolicy   string `json:"assumeRolePolicy"`
	MaxSessionDuration int32  `json:"maxSessionDuration"`
	// PermissionsBoundary is the ARN of the role's permissions boundary, if any.
	PermissionsBoundary string `json:"permissionsBoundary,omitempty"`
	// ReadErrors are the reads of the role's policies that failed.
	ReadErrors []string `json:"readErrors,omitempty"`
}

// RolePolicy is an inline policy of a role.
type RolePolicy struct {
	PolicyName string `json:"policyName"`
	RoleName   string `json:"roleName"`
	Document   string `json:"document"`
}

// ManagedPolicy is a policy attached to a role.
type ManagedPolicy struct {
	PolicyName string `json:"policyName"`
	Path       string `json:"path"`
	AWSManaged bool   `json:"awsManaged"`
	Document   string `json:"document"`
}

// LoadBalancer attributes.
type LoadBalancer struct {
	LBName         string            `json:"lbName"`
	Type           string            `json:"type"`
	Scheme         string            `json:"scheme"`
	IPAddressType  string            `json:"ipAddressType"`
	DNSName        string            `json:"dnsName"`
	VpcID          string            `json:"vpcId"`
	Subnets        []string          `json:"subnets"`
	Zones          []string          `json:"zones"`
	SecurityGroups []string          `json:"securityGroups,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
}

// ListenerAction is the default action of a listener.
type ListenerAction struct {
	Type           string `json:"type"`
	TargetGroupARN string `json:"targetGroupArn,omitempty"`
}

// Listener attributes.
type Listener struct {
	LoadBalancerARN string           `json:"loadBalancerArn"`
	Port            int32            `json:"port"`
	Protocol        string           `json:"protocol"`
	DefaultActions  []ListenerAction `json:"defaultActions"`
	Certificates    int              `json:"certificates,omitempty"`
	ExtraRules      int              `json:"extraRules,omitempty"`
}

// HealthCheck of a target group.
type HealthCheck struct {
	Protocol           string `json:"protocol"`
	Port               string `json:"port"`
	Path               string `json:"path,omitempty"`
	Matcher            string `json:"matcher,omitempty"`
	IntervalSeconds    int32  `json:"intervalSeconds"`
	TimeoutSeconds     int32  `json:"timeoutSeconds"`
	HealthyThreshold   int32  `json:"healthyThreshold"`
	UnhealthyThreshold int32  `json:"unhealthyThreshold"`
}

// Target is a registered target of a target group.
type Target struct {
	ID     string `json:"id"`
	Port   int32  `json:"port"`
	Health string `json:"health,omitempty"`
}

// TargetGroup attributes.
type TargetGroup struct {
	TGName      string            `json:"tgName"`
	Port        int32             `json:"port"`
	Protocol    string            `json:"protocol"`
	VpcID       string            `json:"vpcId"`
	TargetType  string            `json:"targetType"`
	HealthCheck HealthCheck       `json:"healthCheck"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	Targets     []Target          `json:"targets,omitempty"`
}

// Bucket attributes.
type Bucket struct {
	BucketName        string `json:"bucketName"`
	Location          string `json:"location,omitempty"`
	Versioning        string `json:"versioning,omitempty"`
	EncryptionAlgo    string `json:"encryptionAlgo,omitempty"`
	KMSKey            bool   `json:"kmsKey,omitempty"`
	PublicAccessBlock string `json:"publicAccessBlock,omitempty"`
	AllPublicBlocked  bool   `json:"allPublicBlocked,omitempty"`
	ObjectOwnership   string `json:"objectOwnership,omitempty"`
	HasPolicy         bool   `json:"hasPolicy,omitempty"`
	HasLifecycle      bool   `json:"hasLifecycle,omitempty"`
	HasCORS           bool   `json:"hasCors,omitempty"`
	HasWebsite        bool   `json:"hasWebsite,omitempty"`
}

// ByID indexes resources by AWS ID.
func (m *Map) ByID() map[string]*Resource {
	out := make(map[string]*Resource, len(m.Resources))
	for i := range m.Resources {
		out[m.Resources[i].AwsID] = &m.Resources[i]
	}
	return out
}

// OfKind returns the resources of one kind, in map order.
func (m *Map) OfKind(kind string) []*Resource {
	var out []*Resource
	for i := range m.Resources {
		if m.Resources[i].Kind == kind {
			out = append(out, &m.Resources[i])
		}
	}
	return out
}

// Counts returns how many resources of each kind the map holds.
func (m *Map) Counts() map[string]int {
	out := map[string]int{}
	for _, r := range m.Resources {
		out[r.Kind]++
	}
	return out
}
