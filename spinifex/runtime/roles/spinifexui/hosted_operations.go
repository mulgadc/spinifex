package spinifexui

import (
	"fmt"
	"net/http"
	"net/url"
	pathpkg "path"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/query"
)

// hostedOperation is one console request shape that the hosted proxy signs:
// the SigV4 scope service, the gateway action and the signing region.
type hostedOperation struct {
	Service string
	Action  string
	// Region overrides the console region for a global service.
	Region string
}

// hostedQueryVersions maps each Query API version the console sends to its
// signing service. An operator action carries no version.
var hostedQueryVersions = map[string]string{
	"2016-11-15": "ec2",
	"2010-05-08": "iam",
	"2015-12-01": "elasticloadbalancing",
	"2014-10-31": "rds",
	"2011-06-15": "sts",
}

// hostedQueryActions are the Query actions the console calls, per service.
var hostedQueryActions = map[string][]string{
	"ec2": {
		"AcceptVpcPeeringConnection", "AllocateAddress", "AssociateAddress", "AssociateIamInstanceProfile",
		"AssociateRouteTable", "AttachInternetGateway", "AttachVolume", "AuthorizeSecurityGroupEgress",
		"AuthorizeSecurityGroupIngress", "CopySnapshot", "CreateImage", "CreateInternetGateway", "CreateKeyPair",
		"CreateLaunchTemplate", "CreateLaunchTemplateVersion", "CreateNatGateway", "CreatePlacementGroup",
		"CreateRoute", "CreateRouteTable", "CreateSecurityGroup", "CreateSnapshot", "CreateSubnet", "CreateTags",
		"CreateTransitGateway", "CreateTransitGatewayVpcAttachment", "CreateVolume", "CreateVpc",
		"CreateVpcEndpoint", "CreateVpcPeeringConnection", "DeleteInternetGateway", "DeleteKeyPair",
		"DeleteLaunchTemplate", "DeleteLaunchTemplateVersions", "DeleteNatGateway", "DeletePlacementGroup",
		"DeleteRoute", "DeleteRouteTable", "DeleteSecurityGroup", "DeleteSnapshot", "DeleteSubnet", "DeleteTags",
		"DeleteTransitGateway", "DeleteTransitGatewayVpcAttachment", "DeleteVolume", "DeleteVpc",
		"DeleteVpcEndpoints", "DeleteVpcPeeringConnection", "DeregisterImage", "DescribeAddresses",
		"DescribeAvailabilityZones", "DescribeIamInstanceProfileAssociations", "DescribeImages",
		"DescribeInstanceTypes", "DescribeInstances", "DescribeInternetGateways", "DescribeKeyPairs",
		"DescribeLaunchTemplateVersions", "DescribeLaunchTemplates", "DescribeNatGateways",
		"DescribePlacementGroups", "DescribePrefixLists", "DescribeRegions", "DescribeRouteTables",
		"DescribeSecurityGroups", "DescribeSnapshots", "DescribeSubnets", "DescribeTransitGatewayVpcAttachments",
		"DescribeTransitGateways", "DescribeVolumes", "DescribeVpcEndpointServices", "DescribeVpcEndpoints",
		"DescribeVpcPeeringConnections", "DescribeVpcs", "DetachInternetGateway", "DetachVolume",
		"DisassociateAddress", "DisassociateIamInstanceProfile", "DisassociateRouteTable", "GetConsoleOutput",
		"ImportKeyPair", "ModifyInstanceAttribute", "ModifyLaunchTemplate", "ModifySubnetAttribute",
		"ModifyVolume", "ModifyVpcEndpoint", "RebootInstances", "RegisterImage", "RejectVpcPeeringConnection",
		"ReleaseAddress", "RevokeSecurityGroupEgress", "RevokeSecurityGroupIngress", "RunInstances",
		"StartInstances", "StopInstances", "TerminateInstances",
	},
	// Absent IAM reads and deletes scan every user, role, group, policy
	// attachment or instance profile in the account before they answer.
	"iam": {
		"AddRoleToInstanceProfile", "AddUserToGroup", "AttachGroupPolicy", "AttachRolePolicy", "AttachUserPolicy",
		"CreateAccessKey", "CreateGroup", "CreateInstanceProfile", "CreatePolicy", "CreateRole", "CreateUser",
		"DeleteAccessKey", "DeleteGroupPolicy", "DeleteInstanceProfile", "DeleteRolePolicy", "DeleteUser",
		"DeleteUserPolicy", "DetachGroupPolicy", "DetachRolePolicy", "DetachUserPolicy", "GetGroupPolicy",
		"GetInstanceProfile", "GetPolicyVersion", "GetRole", "GetRolePolicy", "GetUser", "GetUserPolicy",
		"ListAccessKeys", "ListAttachedGroupPolicies", "ListAttachedRolePolicies", "ListAttachedUserPolicies",
		"ListGroupPolicies", "ListGroupsForUser", "ListRolePolicies", "ListUserPolicies", "PutGroupPolicy",
		"PutRolePolicy", "PutUserPolicy", "RemoveRoleFromInstanceProfile", "RemoveUserFromGroup",
		"TagInstanceProfile", "TagPolicy", "TagRole", "TagUser", "UntagInstanceProfile", "UntagPolicy", "UntagRole",
		"UntagUser", "UpdateAccessKey",
	},
	"elasticloadbalancing": {
		"AddTags", "CreateListener", "CreateLoadBalancer", "CreateRule", "CreateTargetGroup", "DeleteListener",
		"DeleteLoadBalancer", "DeleteRule", "DeleteTargetGroup", "DeregisterTargets", "DescribeListeners",
		"DescribeLoadBalancerAttributes", "DescribeLoadBalancers", "DescribeRules", "DescribeSSLPolicies",
		"DescribeTags", "DescribeTargetGroupAttributes", "DescribeTargetGroups", "DescribeTargetHealth",
		"ModifyListener", "ModifyLoadBalancerAttributes", "ModifyRule", "ModifyTargetGroupAttributes",
		"RegisterTargets", "RemoveTags", "SetSecurityGroups", "SetSubnets",
	},
	"rds": {
		"AddTagsToResource", "CreateDBInstance", "CreateDBParameterGroup", "CreateDBSnapshot",
		"CreateDBSubnetGroup", "DeleteDBInstance", "DeleteDBParameterGroup", "DeleteDBSnapshot",
		"DeleteDBSubnetGroup", "DescribeDBEngineVersions", "DescribeDBInstanceAutomatedBackups",
		"DescribeDBInstances", "DescribeDBParameterGroups", "DescribeDBParameters", "DescribeDBSnapshots",
		"DescribeDBSubnetGroups", "DescribeEvents", "DescribeOrderableDBInstanceOptions", "ListTagsForResource",
		"ModifyDBInstance", "ModifyDBParameterGroup", "RebootDBInstance", "RemoveTagsFromResource",
		"RestoreDBInstanceFromDBSnapshot", "StartDBInstance", "StopDBInstance",
	},
	// GetSessionToken is for IAM users only, so a role session never sends it.
	"sts": {"GetCallerIdentity"},
}

// hostedOperatorQuery are the operator Query actions the console calls with
// no version. They sign as spinifex.
var hostedOperatorQuery = []string{
	"DescribeNetworkTests", "GetInstanceMetrics", "GetInstanceTypeCapacity", "GetNodeFacts", "GetNodeMetrics",
	"GetNodes", "GetStorageStatus", "GetVMs", "GetVersion", "PromoteImage", "StartNetworkTest",
}

// hostedStreamActions answer with an event stream that the proxy flushes as
// it arrives.
var hostedStreamActions = map[string]bool{"GetNodeMetrics": true, "GetInstanceMetrics": true}

// hostedPollActions are the reads that console pages refetch on a timer.
// They are not user activity, so they do not refresh the idle time.
var hostedPollActions = map[string]bool{
	// EC2 lists and the network map.
	"DescribeInstances": true, "DescribeIamInstanceProfileAssociations": true, "DescribeSnapshots": true,
	"DescribeInternetGateways": true, "DescribeRouteTables": true, "DescribeAddresses": true,
	"DescribeNatGateways": true, "DescribeVpcPeeringConnections": true, "DescribeTransitGateways": true,
	"DescribeTransitGatewayVpcAttachments": true, "DescribeVpcEndpoints": true, "DescribeLaunchTemplates": true,
	"DescribeLaunchTemplateVersions": true, "DescribeVolumes": true, "DescribeSubnets": true,
	"DescribeSecurityGroups": true,
	// ELBv2, RDS, Route 53 and EKS status polls.
	"DescribeLoadBalancers": true, "DescribeTargetHealth": true, "DescribeDBInstances": true,
	"DescribeEvents": true, "DescribeDBSnapshots": true, "GetHostedZoneActivation": true, "DescribeAddon": true,
	// Admin node, VM, storage and network test polls.
	"GetNodes": true, "GetVMs": true, "GetStorageStatus": true, "DescribeNetworkTests": true,
}

// renewsIdle reports whether an admitted action is user activity. Polls and
// metrics streams are not.
func renewsIdle(action string) bool {
	return !hostedPollActions[action] && !hostedStreamActions[action]
}

// hostedTargets maps each JSON target prefix to its signing service and the
// actions the console calls.
var hostedTargets = map[string]struct {
	service string
	actions []string
}{
	"CertificateManager": {"acm", []string{"ImportCertificate", "ListCertificates"}},
	"AmazonEC2ContainerRegistry_V20150921": {"ecr", []string{
		"BatchDeleteImage", "CreateRepository", "DeleteLifecyclePolicy", "DeleteRepository",
		"DeleteRepositoryPolicy", "DescribeImages", "DescribeRepositories", "GetLifecyclePolicy",
		"GetLifecyclePolicyPreview", "GetRepositoryPolicy", "PutImageTagMutability", "PutLifecyclePolicy",
		"SetRepositoryPolicy",
	}},
	"AmazonEC2ContainerServiceV20141113": {"ecs", []string{
		"CreateCluster", "CreateService", "DeleteCluster", "DeregisterContainerInstance",
		"DeregisterTaskDefinition", "DescribeClusters", "DescribeContainerInstances", "DescribeServices",
		"DescribeTaskDefinition", "DescribeTasks", "ListClusters", "ListContainerInstances", "ListServices",
		"ListTaskDefinitions", "ListTasks", "ProvisionCapacity", "RegisterTaskDefinition", "RunTask",
		"StopTask", "TagResource", "UntagResource", "UpdateContainerInstancesState",
	}},
}

// hostedRoute is one REST operation: the method and the modeled path as a
// ServeMux pattern.
type hostedRoute struct {
	Method, Pattern string
	Op              hostedOperation
}

// hostedRoutes are the REST operations the console calls. The path is the
// gateway path, after the console proxy prefix.
var hostedRoutes = func() []hostedRoute {
	eks := func(method, pattern, action string) hostedRoute {
		return hostedRoute{method, pattern, hostedOperation{Service: "eks", Action: action}}
	}
	r53 := func(method, pattern, action string) hostedRoute {
		return hostedRoute{method, "/2013-04-01" + pattern, hostedOperation{Service: "route53", Action: action, Region: "us-east-1"}}
	}
	admin := func(method string) hostedRoute {
		return hostedRoute{http.MethodPost, "/admin/" + method, hostedOperation{Service: "spinifex", Action: method}}
	}
	return []hostedRoute{
		eks("POST", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies", "AssociateAccessPolicy"),
		eks("POST", "/clusters/{clusterName}/access-entries", "CreateAccessEntry"),
		eks("POST", "/clusters/{clusterName}/addons", "CreateAddon"),
		eks("POST", "/clusters", "CreateCluster"),
		eks("POST", "/clusters/{clusterName}/node-groups", "CreateNodegroup"),
		eks("DELETE", "/clusters/{clusterName}/access-entries/{principalArn}", "DeleteAccessEntry"),
		eks("DELETE", "/clusters/{clusterName}/addons/{addonName}", "DeleteAddon"),
		eks("DELETE", "/clusters/{name}", "DeleteCluster"),
		eks("DELETE", "/clusters/{clusterName}/node-groups/{nodegroupName}", "DeleteNodegroup"),
		eks("GET", "/clusters/{clusterName}/access-entries/{principalArn}", "DescribeAccessEntry"),
		eks("GET", "/clusters/{clusterName}/addons/{addonName}", "DescribeAddon"),
		eks("GET", "/addons/supported-versions", "DescribeAddonVersions"),
		eks("GET", "/clusters/{name}", "DescribeCluster"),
		eks("GET", "/clusters/{clusterName}/node-groups/{nodegroupName}", "DescribeNodegroup"),
		eks("DELETE", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies/{policyArn}", "DisassociateAccessPolicy"),
		eks("GET", "/clusters/{clusterName}/access-entries", "ListAccessEntries"),
		eks("GET", "/clusters/{clusterName}/addons", "ListAddons"),
		eks("GET", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies", "ListAssociatedAccessPolicies"),
		eks("GET", "/clusters", "ListClusters"),
		eks("GET", "/clusters/{clusterName}/node-groups", "ListNodegroups"),
		eks("POST", "/tags/{resourceArn}", "TagResource"),
		eks("DELETE", "/tags/{resourceArn}", "UntagResource"),
		eks("POST", "/clusters/{clusterName}/addons/{addonName}/update", "UpdateAddon"),
		eks("POST", "/clusters/{clusterName}/node-groups/{nodegroupName}/update-config", "UpdateNodegroupConfig"),
		r53("POST", "/hostedzone/{HostedZoneId}/rrset", "ChangeResourceRecordSets"),
		r53("POST", "/hostedzone", "CreateHostedZone"),
		r53("DELETE", "/hostedzone/{Id}", "DeleteHostedZone"),
		r53("GET", "/hostedzone/{Id}", "GetHostedZone"),
		r53("GET", "/hostedzone", "ListHostedZones"),
		r53("GET", "/hostedzone/{HostedZoneId}/rrset", "ListResourceRecordSets"),
		r53("GET", "/hostedzone/{Id}/activation", "GetHostedZoneActivation"),
		r53("POST", "/hostedzone/{Id}/activation", "VerifyHostedZoneDelegation"),
		admin("GetConsoleBranding"),
		admin("PutConsoleBranding"),
	}
}()

// hostedTable is the fixed classifier built from the lists above.
type hostedTable struct {
	query  map[string]map[string]bool
	target map[string]hostedOperation
	rest   *http.ServeMux
	ops    map[string]hostedOperation
}

// newHostedTable builds the classifier. A repeated or overlapping selector is
// an error, so no request can match two operations.
func newHostedTable() (*hostedTable, error) {
	t := &hostedTable{query: map[string]map[string]bool{}, target: map[string]hostedOperation{}, rest: http.NewServeMux(),
		ops: map[string]hostedOperation{}}
	for service, actions := range hostedQueryActions {
		t.query[service] = map[string]bool{}
		for _, a := range actions {
			if t.query[service][a] {
				return nil, fmt.Errorf("query action %s:%s is listed twice", service, a)
			}
			t.query[service][a] = true
		}
	}
	t.query["spinifex"] = map[string]bool{}
	for _, a := range hostedOperatorQuery {
		t.query["spinifex"][a] = true
	}
	for prefix, spec := range hostedTargets {
		for _, a := range spec.actions {
			key := prefix + "." + a
			if _, dup := t.target[key]; dup {
				return nil, fmt.Errorf("target %s is listed twice", key)
			}
			t.target[key] = hostedOperation{Service: spec.service, Action: a}
		}
	}
	for _, r := range hostedRoutes {
		pattern := r.Method + " " + r.Pattern
		if err := registerRoute(t.rest, pattern); err != nil {
			return nil, err
		}
		t.ops[pattern] = r.Op
	}
	return t, nil
}

func registerRoute(mux *http.ServeMux, pattern string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("route %s conflicts: %v", pattern, p)
		}
	}()
	mux.Handle(pattern, http.NotFoundHandler())
	return nil
}

// hostedRefusedError is a request outside the table. The reason is a fixed
// class for the event record.
type hostedRefusedError string

func (e hostedRefusedError) Error() string { return string(e) }

// classify names the operation of a hosted request. u is the gateway URL and
// body the decoded body. A request that names no single operation, or names
// one with conflicting selectors, is refused.
func (t *hostedTable) classify(method string, u *url.URL, h http.Header, body []byte) (hostedOperation, error) {
	targets := h.Values("X-Amz-Target")
	switch {
	case len(targets) > 1:
		return hostedOperation{}, hostedRefusedError("several targets")
	case len(targets) == 1:
		if method != http.MethodPost || u.Path != "/" || u.RawQuery != "" {
			return hostedOperation{}, hostedRefusedError("target with a path or query")
		}
		op, ok := t.target[targets[0]]
		if !ok {
			return hostedOperation{}, hostedRefusedError("target outside the table")
		}
		return op, nil
	case u.Path == "/":
		return t.classifyQuery(method, u, h, body)
	}
	if strings.HasSuffix(u.Path, "/") || pathpkg.Clean(u.Path) != u.Path {
		return hostedOperation{}, hostedRefusedError("path not in canonical form")
	}
	req := &http.Request{Method: method, URL: &url.URL{Path: u.Path, RawPath: u.RawPath}, Host: "gateway"}
	_, pattern := t.rest.Handler(req)
	op, ok := t.ops[pattern]
	if !ok || !strings.HasPrefix(pattern, method+" ") {
		return hostedOperation{}, hostedRefusedError("route outside the table")
	}
	return op, nil
}

func (t *hostedTable) classifyQuery(method string, u *url.URL, h http.Header, body []byte) (hostedOperation, error) {
	if method != http.MethodPost || u.RawQuery != "" {
		return hostedOperation{}, hostedRefusedError("query request not a form POST")
	}
	if !strings.HasPrefix(h.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return hostedOperation{}, hostedRefusedError("query request not a form POST")
	}
	form, err := url.ParseQuery(string(body))
	if err != nil || len(form["Action"]) != 1 || len(form["Version"]) > 1 {
		return hostedOperation{}, hostedRefusedError("query request without one action")
	}
	action := form.Get("Action")
	service := "spinifex"
	if len(form["Version"]) == 1 {
		var ok bool
		if service, ok = hostedQueryVersions[form.Get("Version")]; !ok {
			return hostedOperation{}, hostedRefusedError("query version outside the table")
		}
	}
	if !t.query[service][action] {
		return hostedOperation{}, hostedRefusedError("action outside the table")
	}
	if action == "DescribeNetworkTests" && (len(form["TestId"]) != 1 || form.Get("TestId") == "") {
		return hostedOperation{}, hostedRefusedError("network test read without one test ID")
	}
	// An unnamed read lists every instance; one named instance is a point read.
	if action == "DescribeDBInstances" && (len(form["DBInstanceIdentifier"]) != 1 || form.Get("DBInstanceIdentifier") == "") {
		return hostedOperation{}, hostedRefusedError("instance read without one instance identifier")
	}
	// An unnamed volume read lists every volume; named IDs are point reads.
	if action == "DescribeVolumes" && service == "ec2" && !volumeIDsOnly(form) {
		return hostedOperation{}, hostedRefusedError("volume read without explicit volume IDs")
	}
	return hostedOperation{Service: service, Action: action}, nil
}

// volumeIDsOnly reports whether the gateway decoder reads at least one volume
// ID, each at its own VolumeId.n field and not blank. A read without one would
// list every volume in the account. A repeated field is refused as ambiguous.
func volumeIDsOnly(form url.Values) bool {
	params := make(map[string]string, len(form))
	for key, values := range form {
		if len(values) != 1 {
			return false
		}
		params[key] = values[0]
	}
	var in ec2.DescribeVolumesInput
	if err := query.QueryParamsToStruct(params, &in); err != nil || len(in.VolumeIds) == 0 {
		return false
	}
	for i, id := range in.VolumeIds {
		v, ok := params["VolumeId."+strconv.Itoa(i+1)]
		if id == nil || !ok || *id != v || strings.TrimSpace(v) == "" {
			return false
		}
	}
	return true
}
