package elbv2

import (
	"maps"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/elbv2/healthrule"
)

const (
	// LoadBalancer types.
	LoadBalancerTypeApplication = "application"
	LoadBalancerTypeNetwork     = "network"
	LoadBalancerTypeGateway     = "gateway"

	// maxLBSecurityGroups is the AWS cap on security groups per load balancer.
	maxLBSecurityGroups = 5

	// LoadBalancer schemes.
	SchemeInternetFacing = "internet-facing"
	SchemeInternal       = "internal"

	// LoadBalancer states.
	StateProvisioning = "provisioning"
	StateActive       = "active"
	StateFailed       = "failed"
	// StateDeleting marks a load balancer that is gone to its owner while its
	// addresses and records are still cleaned up. It is never shown to a client.
	StateDeleting = "deleting"

	// Target group target types (v1 supports instance and ip).
	TargetTypeInstance = "instance"
	TargetTypeIP       = "ip"

	// Target health states.
	TargetHealthInitial   = healthrule.StateInitial
	TargetHealthHealthy   = healthrule.StateHealthy
	TargetHealthUnhealthy = healthrule.StateUnhealthy
	TargetHealthDraining  = "draining"
	TargetHealthUnused    = "unused"

	// Listener protocols (ALB).
	ProtocolHTTP  = "HTTP"
	ProtocolHTTPS = "HTTPS"

	// Listener protocols (NLB).
	ProtocolTCP    = "TCP"
	ProtocolUDP    = "UDP"
	ProtocolTLS    = "TLS"
	ProtocolTCPUDP = "TCP_UDP"

	// ProtocolGENEVE is the target-group protocol of a gateway load balancer.
	ProtocolGENEVE = "GENEVE"

	// Target-group application protocol versions (HTTP/HTTPS target groups only).
	// AWS defaults to HTTP1; the load balancer controller always sends a value
	// and compares it back, so it must round-trip.
	ProtocolVersionHTTP1 = "HTTP1"
	ProtocolVersionHTTP2 = "HTTP2"
	ProtocolVersionGRPC  = "GRPC"

	// Data-plane engines. ALBs (L7) run HAProxy; NLBs (L4) run nginx `stream`
	// because HAProxy cannot load-balance UDP. The agent learns which engine to
	// run from the GetLBConfig response.
	EngineHAProxy = "haproxy"
	EngineNginx   = "nginx"
	EngineGWLB    = "gwlb"

	// DefaultSslPolicy is applied to a secure listener when the caller does
	// not specify an SslPolicy.
	DefaultSslPolicy = "ELBSecurityPolicy-2016-08"

	// Listener action types.
	ActionTypeForward       = "forward"
	ActionTypeFixedResponse = "fixed-response"
	ActionTypeRedirect      = "redirect"

	// Rule condition fields.
	RuleFieldHostHeader        = "host-header"
	RuleFieldPathPattern       = "path-pattern"
	RuleFieldHTTPHeader        = "http-header"
	RuleFieldHTTPRequestMethod = "http-request-method"
	RuleFieldQueryString       = "query-string"
	RuleFieldSourceIP          = "source-ip"

	// Rule priority bounds (AWS-compatible).
	RuleMinPriority = 1
	RuleMaxPriority = 50000

	// Rule limits per listener.
	MaxRulesPerListener   = 100
	MaxConditionsPerRule  = 5
	MaxValuesPerCondition = 5
	MaxActionsPerRule     = 1 // single terminal action: forward, redirect, or fixed-response
	MaxConditionValueLen  = 128
	MaxHTTPHeaderNameLen  = 40

	// Default health check values (ALB).
	DefaultHealthCheckInterval           = 30
	DefaultHealthCheckTimeout            = 5
	DefaultHealthyThreshold              = healthrule.DefaultHealthyThreshold
	DefaultUnhealthyThreshold            = healthrule.DefaultUnhealthyThreshold
	DefaultHealthCheckPath               = "/"
	DefaultHealthCheckPort               = "traffic-port"
	DefaultHealthCheckProtocol           = ProtocolHTTP
	DefaultHealthCheckMatcher            = "200"
	DefaultTargetDeregistrationDelaySecs = 300

	// Default health check values (NLB).
	DefaultNLBHealthCheckInterval = 30
	DefaultNLBHealthCheckTimeout  = 10
	DefaultNLBHealthyThreshold    = 5
	DefaultNLBUnhealthyThreshold  = 2
	DefaultNLBHealthCheckProtocol = ProtocolTCP
	DefaultNLBHealthCheckPort     = "traffic-port"

	// IP address type.
	IPAddressTypeIPv4 = "ipv4"

	// GENEVEPort is the only port of a GENEVE target group and its targets.
	GENEVEPort = 6081
)

// PublicAddress is the public address of one mapping: the Elastic IP the
// caller named, with its address, or the external pool that owns one for it.
type PublicAddress struct {
	AllocationID string `json:"allocation_id,omitempty"`
	PublicIP     string `json:"public_ip,omitempty"`
	Pool         string `json:"pool,omitempty"`
}

// LoadBalancerRecord represents a stored load balancer (ALB or NLB).
type LoadBalancerRecord struct {
	LoadBalancerArn string `json:"load_balancer_arn"`
	LoadBalancerID  string `json:"load_balancer_id"` // Short ID (hex suffix)
	DNSName         string `json:"dns_name"`
	Name            string `json:"name"`
	Scheme          string `json:"scheme"` // "internet-facing" or "internal"
	Type            string `json:"type"`   // Always "application"
	// Realization names how the data path of the load balancer is built. Empty
	// keeps the retained VM realization; the value is persisted as is.
	Realization string `json:"realization,omitempty"`
	State       string `json:"state"` // "provisioning", "active", "failed"
	// StateReason explains a failed state; surfaced as State.Reason so API
	// consumers see why provisioning gave up (e.g. sys.micro capacity exhausted).
	StateReason    string   `json:"state_reason,omitempty"`
	VpcId          string   `json:"vpc_id"`
	SecurityGroups []string `json:"security_groups"`
	// RequestedAddresses holds the private address a caller asked for in each
	// subnet of an OVN network load balancer, by subnet ID.
	RequestedAddresses map[string]string `json:"requested_addresses,omitempty"`
	// PublicAddresses holds the public address source of each subnet of an
	// internet-facing OVN network load balancer, by subnet ID.
	PublicAddresses map[string]PublicAddress `json:"public_addresses,omitempty"`
	// NLBManagedSGID is the managed SG minted for an NLB created without customer
	// SGs; attached to every LB ENI with listener-port ingress authorized on it.
	// A gateway load balancer holds its open managed SG here too.
	// Empty when the NLB was created with customer SGs (which replace it). Not
	// surfaced by DescribeLoadBalancers.
	NLBManagedSGID string `json:"nlb_managed_sg_id,omitempty"`
	// NLBIngressCIDRs overrides the scheme-based default client CIDRs that
	// listener ports are opened to on NLBManagedSGID. Empty ⇒ default
	// (internet-facing: 0.0.0.0/0; internal: the VPC CIDR).
	NLBIngressCIDRs []string        `json:"nlb_ingress_cidrs,omitempty"`
	Subnets         []string        `json:"subnets"`
	AvailZones      []AvailZoneInfo `json:"availability_zones"`
	ENIs            []string        `json:"enis,omitempty"` // ENI IDs created for this ALB (internal)
	// CrossAccountENIs are extra ENIs owned by a different account than the
	// primary LB ENIs (e.g. an EKS cluster NLB whose LB VM lives in the system
	// CP VPC but also fronts a customer-VPC Set A ENI so in-VPC clients reach the
	// control plane privately, inheriting CP-level HA from the NLB target group).
	// Threaded onto the LB VM at launch and re-attached on host-reboot recovery;
	// kept out of ENIs so same-account describe/recovery stays single-account.
	CrossAccountENIs []ExtraENIInput    `json:"cross_account_enis,omitempty"`
	InstanceID       string             `json:"instance_id,omitempty"`    // ALB VM instance ID (system-managed)
	VPCIP            string             `json:"vpc_ip,omitempty"`         // VPC private IP of the ALB VM
	ConfigText       string             `json:"config_text,omitempty"`    // Pre-computed HAProxy config
	ConfigHash       string             `json:"config_hash,omitempty"`    // SHA256 of ConfigText + cert material
	CertFiles        map[string]string  `json:"cert_files,omitempty"`     // Absolute path → combined PEM (cert+chain+key), delivered with config
	HealthTargets    []HealthTargetSpec `json:"health_targets,omitempty"` // NLB only: backends the nginx agent actively probes (HAProxy reports its own)
	LastHeartbeat    time.Time          `json:"last_heartbeat"`           // Last agent heartbeat timestamp
	HostPorts        map[int]int        `json:"host_ports,omitempty"`     // Dev mode: guest port → host port forwarding
	NodeID           string             `json:"node_id"`                  // Daemon node running this ALB
	IPAddressType    string             `json:"ip_address_type"`          // "ipv4"
	Attributes       map[string]string  `json:"attributes,omitempty"`
	Tags             map[string]string  `json:"tags,omitempty"`
	AccountID        string             `json:"account_id"`
	CreatedAt        time.Time          `json:"created_at"`
	ActiveSince      time.Time          `json:"active_since,omitzero"` // First heartbeat of the current VM generation
	// EndpointServiceID names the endpoint service that holds a gateway load
	// balancer. A service that no longer exists holds nothing.
	EndpointServiceID string `json:"endpoint_service_id,omitempty"`
	// EndpointServiceClaimedAt is when EndpointServiceID took the claim.
	EndpointServiceClaimedAt time.Time `json:"endpoint_service_claimed_at,omitzero"`
}

// HealthTargetSpec is a backend the nginx agent actively health-checks, computed
// at NLB config store time and delivered via GetLBConfig. ServerName matches
// the health checker's key (targetServerName, per instance and port).
type HealthTargetSpec struct {
	ServerName string `json:"server_name"`
	Address    string `json:"address"`  // ip:port to probe
	Protocol   string `json:"protocol"` // TCP | HTTP | HTTPS
	Path       string `json:"path,omitempty"`
	Matcher    string `json:"matcher,omitempty"`
}

// AvailZoneInfo tracks subnet-to-AZ mapping for a load balancer.
type AvailZoneInfo struct {
	ZoneName string `json:"zone_name"`
	SubnetId string `json:"subnet_id"`
	PublicIP string `json:"public_ip,omitempty"` // Set for internet-facing ALBs
}

// TargetGroupRecord represents a stored Target Group.
type TargetGroupRecord struct {
	TargetGroupArn  string            `json:"target_group_arn"`
	TargetGroupID   string            `json:"target_group_id"` // Short ID (hex suffix)
	Name            string            `json:"name"`
	Protocol        string            `json:"protocol"`                   // "HTTP" or "HTTPS"
	ProtocolVersion string            `json:"protocol_version,omitempty"` // HTTP1/HTTP2/GRPC (HTTP[S] TGs only)
	Port            int64             `json:"port"`                       // Default target port
	VpcId           string            `json:"vpc_id"`
	TargetType      string            `json:"target_type"` // TargetTypeInstance or TargetTypeIP
	HealthCheck     HealthCheckConfig `json:"health_check"`
	Targets         []Target          `json:"targets"`
	Attributes      map[string]string `json:"attributes,omitempty"`
	Tags            map[string]string `json:"tags,omitempty"`
	AccountID       string            `json:"account_id"`
	CreatedAt       time.Time         `json:"created_at"`
}

// HealthCheckConfig defines health check parameters for a target group.
type HealthCheckConfig struct {
	Enabled            bool   `json:"enabled"`
	Protocol           string `json:"protocol"`
	Port               string `json:"port"` // Port number or "traffic-port"
	Path               string `json:"path"`
	IntervalSeconds    int64  `json:"interval_seconds"`
	TimeoutSeconds     int64  `json:"timeout_seconds"`
	HealthyThreshold   int64  `json:"healthy_threshold"`
	UnhealthyThreshold int64  `json:"unhealthy_threshold"`
	Matcher            string `json:"matcher"` // HTTP codes e.g. "200" or "200-299"
}

// DefaultHealthCheck returns a HealthCheckConfig with ALB default values.
func DefaultHealthCheck() HealthCheckConfig {
	return HealthCheckConfig{
		Enabled:            true,
		Protocol:           DefaultHealthCheckProtocol,
		Port:               DefaultHealthCheckPort,
		Path:               DefaultHealthCheckPath,
		IntervalSeconds:    DefaultHealthCheckInterval,
		TimeoutSeconds:     DefaultHealthCheckTimeout,
		HealthyThreshold:   DefaultHealthyThreshold,
		UnhealthyThreshold: DefaultUnhealthyThreshold,
		Matcher:            DefaultHealthCheckMatcher,
	}
}

// DefaultNLBHealthCheck returns a HealthCheckConfig with NLB default values.
// NLB uses TCP health checks by default (no path or matcher).
func DefaultNLBHealthCheck() HealthCheckConfig {
	return HealthCheckConfig{
		Enabled:            true,
		Protocol:           DefaultNLBHealthCheckProtocol,
		Port:               DefaultNLBHealthCheckPort,
		IntervalSeconds:    DefaultNLBHealthCheckInterval,
		TimeoutSeconds:     DefaultNLBHealthCheckTimeout,
		HealthyThreshold:   DefaultNLBHealthyThreshold,
		UnhealthyThreshold: DefaultNLBUnhealthyThreshold,
	}
}

// DefaultGENEVEHealthCheck returns the values AWS gives a GENEVE target group:
// TCP to port 80, because the traffic port carries GENEVE over UDP.
func DefaultGENEVEHealthCheck() HealthCheckConfig {
	return HealthCheckConfig{
		Enabled:            true,
		Protocol:           ProtocolTCP,
		Port:               "80",
		IntervalSeconds:    10,
		TimeoutSeconds:     5,
		HealthyThreshold:   5,
		UnhealthyThreshold: 2,
	}
}

// Target represents a registered target in a target group.
type Target struct {
	Id          string `json:"id"`           // Instance ID (i-xxxxx) or IP for ip-type TGs
	Port        int64  `json:"port"`         // Override port (0 = use TG default)
	HealthState string `json:"health_state"` // "initial", "healthy", "unhealthy", "draining"
	HealthDesc  string `json:"health_desc"`  // Reason for current state
	PrivateIP   string `json:"private_ip"`   // Instance ENI IP, or the target IP for ip-type TGs

	// RegisteredAt is when the target was added or registered again after
	// draining. A status observed before it does not describe this registration.
	RegisteredAt time.Time `json:"registered_at,omitzero"`

	// DeregisteredAt is when a draining gateway target was deregistered.
	DeregisteredAt time.Time `json:"deregistered_at,omitzero"`
}

// ListenerRecord represents a stored Listener.
type ListenerRecord struct {
	ListenerArn     string           `json:"listener_arn"`
	ListenerID      string           `json:"listener_id"` // Short ID (hex suffix)
	LoadBalancerArn string           `json:"load_balancer_arn"`
	Protocol        string           `json:"protocol"` // "HTTP" or "HTTPS"
	Port            int64            `json:"port"`
	DefaultActions  []ListenerAction `json:"default_actions"`
	AccountID       string           `json:"account_id"`
	CreatedAt       time.Time        `json:"created_at"`

	// Certificates holds TLS certs for HTTPS/TLS listeners; the first IsDefault
	// entry is the default cert, the rest are SNI certs. Empty for non-secure
	// listeners. SslPolicy is the negotiated policy name.
	Certificates []ListenerCertificate `json:"certificates,omitempty"`
	SslPolicy    string                `json:"ssl_policy,omitempty"`

	// Attributes holds the listener attributes set by ModifyListenerAttributes.
	Attributes map[string]string `json:"attributes,omitempty"`

	Tags map[string]string `json:"tags,omitempty"`
}

// ListenerCertificate is a TLS certificate reference attached to a listener.
type ListenerCertificate struct {
	CertificateArn string `json:"certificate_arn"`
	IsDefault      bool   `json:"is_default"`
}

// ListenerAction defines a listener default action or a rule action.
type ListenerAction struct {
	Type           string `json:"type"` // "forward", "redirect", or "fixed-response"
	TargetGroupArn string `json:"target_group_arn"`
	// FixedResponse is populated when Type == "fixed-response" (no target group).
	FixedResponse *FixedResponseAction `json:"fixed_response,omitempty"`
	// Redirect is populated when Type == "redirect".
	Redirect *RedirectAction `json:"redirect,omitempty"`
}

// FixedResponseAction holds the canned reply for a "fixed-response" action.
type FixedResponseAction struct {
	StatusCode  string `json:"status_code"`
	ContentType string `json:"content_type,omitempty"`
	MessageBody string `json:"message_body,omitempty"`
}

// RedirectAction holds the target for a "redirect" action. Fields mirror the
// AWS RedirectActionConfig and may contain the `#{protocol}`, `#{host}`,
// `#{port}`, `#{path}`, and `#{query}` placeholders.
type RedirectAction struct {
	Protocol   string `json:"protocol,omitempty"`
	Host       string `json:"host,omitempty"`
	Port       string `json:"port,omitempty"`
	Path       string `json:"path,omitempty"`
	Query      string `json:"query,omitempty"`
	StatusCode string `json:"status_code"` // "HTTP_301" or "HTTP_302"
}

// RuleRecord represents a stored listener rule.
type RuleRecord struct {
	RuleArn     string           `json:"rule_arn"`
	RuleID      string           `json:"rule_id"`
	ListenerArn string           `json:"listener_arn"`
	Priority    int              `json:"priority"`
	Conditions  []RuleCondition  `json:"conditions"`
	Actions     []ListenerAction `json:"actions"`
	AccountID   string           `json:"account_id"`
	CreatedAt   time.Time        `json:"created_at"`

	Tags map[string]string `json:"tags,omitempty"`
}

// RuleCondition is one routing predicate on a rule. Only the field block
// matching Field is populated.
type RuleCondition struct {
	Field          string              `json:"field"`
	Values         []string            `json:"values,omitempty"`
	HTTPHeaderName string              `json:"http_header_name,omitempty"`
	QueryStringKVs []RuleQueryStringKV `json:"query_string_kvs,omitempty"`
}

// RuleQueryStringKV is one query-string key/value pair for a query-string
// condition. Key is optional (empty Key matches any key with the given Value).
type RuleQueryStringKV struct {
	Key   string `json:"key,omitempty"`
	Value string `json:"value"`
}

// AttrDeletionProtection is the load balancer attribute that makes
// DeleteLoadBalancer refuse.
const AttrDeletionProtection = "deletion_protection.enabled"

// DefaultLoadBalancerAttributes returns the default attribute map for a load balancer.
// ALBs cross-zone default is "true"; NLBs/unknown default to "false". Key set covers
// every attribute Terraform's AWS provider sends on post-create Modify calls.
func DefaultLoadBalancerAttributes(lbType string) map[string]string {
	switch lbType {
	case LoadBalancerTypeApplication:
		return maps.Clone(albAttributeDefaults)
	case LoadBalancerTypeNetwork:
		return maps.Clone(nlbAttributeDefaults)
	default:
		return maps.Clone(lbBaseAttributeDefaults)
	}
}

// DefaultTargetGroupAttributes returns the attributes AWS reports for a new
// target group of this protocol and target type. HTTPS uses the HTTP set and
// every other protocol the TCP set.
func DefaultTargetGroupAttributes(protocol, targetType string) map[string]string {
	if protocol == ProtocolGENEVE {
		return maps.Clone(geneveTargetGroupAttributeDefaults)
	}
	if protocol == ProtocolHTTP || protocol == ProtocolHTTPS {
		return maps.Clone(httpTargetGroupAttributeDefaults)
	}
	attrs := maps.Clone(tcpTargetGroupAttributeDefaults)
	if targetType == TargetTypeInstance {
		attrs["preserve_client_ip.enabled"] = "true"
	}
	return attrs
}

// Default attribute sets are package-level vars; callers receive a clone so
// mutation never leaks back. Empty-string log keys match real AWS defaults
// and must be present as known keys for Terraform compatibility.
var (
	// lbBaseAttributeDefaults is common to all LB types and the fallback for unknown types.
	lbBaseAttributeDefaults = map[string]string{
		"deletion_protection.enabled":       "false",
		"load_balancing.cross_zone.enabled": "false",
	}

	albAttributeDefaults = map[string]string{
		"deletion_protection.enabled":                              "false",
		"load_balancing.cross_zone.enabled":                        "true",
		"access_logs.s3.enabled":                                   "false",
		"access_logs.s3.bucket":                                    "",
		"access_logs.s3.prefix":                                    "",
		"connection_logs.s3.enabled":                               "false",
		"connection_logs.s3.bucket":                                "",
		"connection_logs.s3.prefix":                                "",
		"health_check_logs.s3.enabled":                             "false",
		"health_check_logs.s3.bucket":                              "",
		"health_check_logs.s3.prefix":                              "",
		"idle_timeout.timeout_seconds":                             "60",
		"client_keep_alive.seconds":                                "3600",
		"routing.http.desync_mitigation_mode":                      "defensive",
		"routing.http.drop_invalid_header_fields.enabled":          "false",
		"routing.http.preserve_host_header.enabled":                "false",
		"routing.http.x_amzn_tls_version_and_cipher_suite.enabled": "false",
		"routing.http.xff_client_port.enabled":                     "false",
		"routing.http.xff_header_processing.mode":                  "append",
		"routing.http2.enabled":                                    "true",
		"waf.fail_open.enabled":                                    "false",
		"zonal_shift.config.enabled":                               "false",
	}

	nlbAttributeDefaults = map[string]string{
		"deletion_protection.enabled":            "false",
		"load_balancing.cross_zone.enabled":      "false",
		"access_logs.s3.enabled":                 "false",
		"access_logs.s3.bucket":                  "",
		"access_logs.s3.prefix":                  "",
		"dns_record.client_routing_policy":       "any_availability_zone",
		"zonal_shift.config.enabled":             "false",
		"secondary_ips.auto_assigned.per_subnet": "0",
	}

	// HTTP and HTTPS target groups, as AWS reports them for instance and ip targets.
	httpTargetGroupAttributeDefaults = map[string]string{
		"deregistration_delay.timeout_seconds":                                           "300",
		"load_balancing.algorithm.anomaly_mitigation":                                    "off",
		"load_balancing.algorithm.type":                                                  "round_robin",
		"load_balancing.cross_zone.enabled":                                              "use_load_balancer_configuration",
		"slow_start.duration_seconds":                                                    "0",
		"stickiness.app_cookie.cookie_name":                                              "",
		"stickiness.app_cookie.duration_seconds":                                         "86400",
		"stickiness.enabled":                                                             "false",
		"stickiness.lb_cookie.duration_seconds":                                          "86400",
		"stickiness.type":                                                                "lb_cookie",
		"target_group_health.dns_failover.minimum_healthy_targets.count":                 "1",
		"target_group_health.dns_failover.minimum_healthy_targets.percentage":            "off",
		"target_group_health.unhealthy_state_routing.minimum_healthy_targets.count":      "1",
		"target_group_health.unhealthy_state_routing.minimum_healthy_targets.percentage": "off",
	}

	// TCP-family target groups; preserve_client_ip.enabled is set by target type.
	tcpTargetGroupAttributeDefaults = map[string]string{
		"deregistration_delay.connection_termination.enabled":                            "false",
		"deregistration_delay.timeout_seconds":                                           "300",
		"load_balancing.cross_zone.enabled":                                              "use_load_balancer_configuration",
		"preserve_client_ip.enabled":                                                     "false",
		"proxy_protocol_v2.enabled":                                                      "false",
		"stickiness.enabled":                                                             "false",
		"stickiness.type":                                                                "source_ip",
		"target_group_health.dns_failover.minimum_healthy_targets.count":                 "1",
		"target_group_health.dns_failover.minimum_healthy_targets.percentage":            "off",
		"target_group_health.unhealthy_state_routing.minimum_healthy_targets.count":      "1",
		"target_group_health.unhealthy_state_routing.minimum_healthy_targets.percentage": "off",
		"target_health_state.unhealthy.connection_termination.enabled":                   "true",
		"target_health_state.unhealthy.draining_interval_seconds":                        "0",
	}

	// GENEVE target groups, as AWS reports them. ModifyTargetGroupAttributes
	// accepts only these keys on such a group.
	geneveTargetGroupAttributeDefaults = map[string]string{
		"deregistration_delay.timeout_seconds": "300",
		AttrStickinessEnabled:                  "false",
		AttrStickinessType:                     StickinessSourceIPDestIPProto,
		AttrFailoverOnDeregistration:           FailoverNoRebalance,
		AttrFailoverOnUnhealthy:                FailoverNoRebalance,
		AttrResetOnDeregistration:              "false",
		AttrResetOnUnhealthy:                   "false",
	}

	// Keys ModifyTargetGroupAttributes accepts on any target group. The load
	// balancer controller writes the NLB keys on every NLB group, so this is the
	// union of the protocol sets plus the lambda and GWLB keys.
	targetGroupAttributeKeys = func() map[string]bool {
		keys := map[string]bool{
			"lambda.multi_value_headers.enabled": true,
			"target_failover.on_deregistration":  true,
			"target_failover.on_unhealthy":       true,
		}
		for k := range httpTargetGroupAttributeDefaults {
			keys[k] = true
		}
		for k := range tcpTargetGroupAttributeDefaults {
			keys[k] = true
		}
		return keys
	}()
)
