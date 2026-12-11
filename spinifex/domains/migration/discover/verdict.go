package discover

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// Destination describes the Spinifex side that the verdict checks against.
type Destination struct {
	AccountID         string
	Region            string
	AvailabilityZones []string
	// CidrMap rewrites a source CIDR in a security group rule, for an admin
	// that reaches the target from another network.
	CidrMap map[string]string
}

// Summary is the overall verdict of a map.
type Summary struct {
	Verdict string            `json:"verdict"`
	Banner  string            `json:"banner"`
	Counts  map[string]int    `json:"counts"`
	AZMap   map[string]string `json:"azMap"`
}

// Verdicts other than a resource status.
const (
	VerdictReady            = "ready"
	VerdictReadyWithChanges = "ready-with-differences"
	VerdictBlocked          = "blocked"
)

var (
	nlbDefaults = map[string]string{"deletion_protection.enabled": "false", "load_balancing.cross_zone.enabled": "false",
		"access_logs.s3.enabled": "false", "dns_record.client_routing_policy": "any_availability_zone"}
	nlbTGDefaults = map[string]string{"deregistration_delay.timeout_seconds": "300", "preserve_client_ip.enabled": "true",
		"proxy_protocol_v2.enabled": "false", "stickiness.enabled": "false",
		"load_balancing.cross_zone.enabled":                   "use_load_balancer_configuration",
		"deregistration_delay.connection_termination.enabled": "false"}
	albDefaults = map[string]string{"idle_timeout.timeout_seconds": "60", "deletion_protection.enabled": "false",
		"routing.http2.enabled": "true", "load_balancing.cross_zone.enabled": "true", "access_logs.s3.enabled": "false"}
	tgDefaults = map[string]string{"deregistration_delay.timeout_seconds": "300", "stickiness.enabled": "false",
		"slow_start.duration_seconds": "0", "load_balancing.algorithm.type": "round_robin"}
)

func nonDefault(attrs, defaults map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range attrs {
		if d, ok := defaults[k]; ok && d != v {
			out[k] = v
		}
	}
	return out
}

func fmtAttrs(m map[string]string) string {
	keys := slices.Sorted(maps.Keys(m))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ", ")
}

// MapAZ returns the target AZ for a source AZ: the same name when the target
// has it, else the first target AZ.
func (t Destination) MapAZ(az string) (string, bool) {
	if len(t.AvailabilityZones) == 0 {
		return "", false
	}
	if slices.Contains(t.AvailabilityZones, az) {
		return az, true
	}
	return t.AvailabilityZones[0], false
}

// Assess sets the status and differences of every resource in m and returns
// the overall verdict.
func Assess(m *Map, t Destination) Summary {
	byID := m.ByID()
	azMap := map[string]string{}
	az := func(r *Resource, src string) (ok bool) {
		dst, same := t.MapAZ(src)
		if dst == "" {
			r.Status = StatusNotSupported
			r.Differences = append(r.Differences, fmt.Sprintf("AZ %s has no target AZ", src))
			return false
		}
		azMap[src] = dst
		if !same {
			r.Differences = append(r.Differences, fmt.Sprintf("AZ %s mapped to %s: the target offers %s", src, dst, strings.Join(t.AvailabilityZones, ", ")))
		}
		return true
	}
	set := func(r *Resource, status string, notes ...string) {
		r.Status = status
		r.Differences = append(r.Differences, notes...)
	}
	accountNote := func(r *Resource, docs ...string) []string {
		for _, d := range docs {
			if m.Source.AwsAccountID != "" && strings.Contains(d, m.Source.AwsAccountID) {
				return []string{fmt.Sprintf("account %s in ARNs rewritten to %s", m.Source.AwsAccountID, t.AccountID)}
			}
		}
		return nil
	}
	// policy sets r to not-supported when a document can grant a Spinifex-only action.
	policy := func(r *Resource, docs ...string) bool {
		for _, d := range docs {
			note, err := spinifexOnlyAllow(d)
			if err != nil {
				note = err.Error()
			}
			if note != "" {
				set(r, StatusNotSupported, note)
				return false
			}
		}
		return true
	}
	// trustNamesPrincipal sets r to not-supported when its trust policy lets an IAM identity or another account assume it.
	trustNamesPrincipal := func(r *Resource) bool {
		p, err := namedTrust(r.Role.AssumeRolePolicy, m.Source.AwsAccountID)
		switch {
		case err != nil:
			set(r, StatusNotSupported, err.Error())
		case p != "":
			set(r, StatusNotSupported, fmt.Sprintf("trust policy of role %s allows the IAM principal %s; only service principals and the source account are migrated, because Spinifex would match the principal by name", r.Role.RoleName, p))
		default:
			return false
		}
		return true
	}
	// usesDefaultSG names the first VPC default group in ids. The bundle does not
	// generate that group, so a reference to it cannot resolve.
	usesDefaultSG := func(ids []string) string {
		for _, id := range ids {
			if sg := byID[id]; sg != nil && sg.SecurityGroup != nil && sg.SecurityGroup.GroupName == "default" {
				return id
			}
		}
		return ""
	}
	withNotes := func(r *Resource) string {
		if len(r.Differences) > 0 {
			return StatusWithDifferences
		}
		return StatusSupported
	}

	for i := range m.Resources {
		r := &m.Resources[i]
		r.Status, r.Differences = "", nil
		switch r.Kind {
		case KindVPC, KindInternetGateway:
			set(r, StatusSupported)
		case KindSubnet:
			if az(r, r.AvailabilityZone) {
				r.Status = withNotes(r)
			}
		case KindEIP:
			set(r, StatusWithDifferences, fmt.Sprintf("public IP %s cannot move; Spinifex allocates one from its external pool", r.EIP.PublicIP))
		case KindNATGateway:
			if r.NATGateway.ConnectivityType == "private" {
				set(r, StatusNotSupported, "private NAT gateway")
			} else {
				set(r, StatusSupported)
			}
		case KindRouteTable:
			if r.RouteTable.Main && len(r.RouteTable.Routes) == 0 {
				set(r, StatusWithDifferences, "main table with only the local route: not generated, the Spinifex VPC creates its own")
			} else {
				set(r, StatusSupported)
			}
		case KindSecurityGroup:
			if r.SecurityGroup.GroupName == "default" {
				set(r, StatusWithDifferences, "VPC default group: not generated, the Spinifex VPC creates its own")
			} else {
				set(r, StatusSupported)
			}
		case KindSecurityRule:
			sg := byID[r.SecurityRule.GroupID]
			if sg != nil && sg.SecurityGroup.GroupName == "default" {
				set(r, StatusWithDifferences, "rule of the default group: the Spinifex default group has its own")
				continue
			}
			if id := usesDefaultSG([]string{r.SecurityRule.ReferencedGroupID}); id != "" {
				set(r, StatusNotSupported, "references the VPC default group "+id+", which is not migrated")
				continue
			}
			if dst, ok := t.CidrMap[r.SecurityRule.CidrIPv4]; ok {
				set(r, StatusWithDifferences, fmt.Sprintf("source CIDR %s rewritten to %s", r.SecurityRule.CidrIPv4, dst))
				continue
			}
			set(r, StatusSupported)
		case KindConnectEndpoint:
			set(r, StatusNotSupported, "EC2 Instance Connect Endpoint: Spinifex does not serve it")
		case KindAutoScalingGroup:
			set(r, StatusNotSupported, "Auto Scaling group: Spinifex does not serve Auto Scaling")
		case KindInstance:
			in := r.Instance
			if in.PlatformDetails != "" && in.PlatformDetails != "Linux/UNIX" {
				set(r, StatusNotSupported, fmt.Sprintf("platform %s: the licence cannot move", in.PlatformDetails))
				continue
			}
			if in.Architecture != "" && in.Architecture != "x86_64" {
				set(r, StatusNotSupported, fmt.Sprintf("architecture %s is not offered", in.Architecture))
				continue
			}
			if id := usesDefaultSG(in.SecurityGroups); id != "" {
				set(r, StatusNotSupported, "uses the VPC default group "+id+", which is not migrated")
				continue
			}
			if !az(r, r.AvailabilityZone) {
				continue
			}
			set(r, StatusWithDifferences,
				"root volume copied block for block and registered as a per-instance AMI",
				fmt.Sprintf("private IP %s kept", in.PrivateIP))
			if in.UserData.Present {
				r.Differences = append(r.Differences, "user data replaced: the copied root is already set up; Spinifex user data points the app at the Spinifex endpoints and restarts it")
			}
			if in.PublicIP != "" {
				r.Differences = append(r.Differences, fmt.Sprintf("public IP %s cannot move", in.PublicIP))
			}
		case KindVolume:
			v := r.Volume
			if v.Encrypted && v.KMSKeyID != "" && !strings.Contains(v.KMSKeyID, "alias/aws/ebs") {
				// A customer key needs kms:Decrypt for the data role; the copy reads
				// through the EBS direct APIs, which decrypt for the caller.
				r.Differences = append(r.Differences, "encrypted with a KMS key: the data role must be allowed to use the key")
			}
			if v.IOPS > 0 || v.Throughput > 0 {
				r.Differences = append(r.Differences, fmt.Sprintf("%s %d IOPS / %d MiB/s: same size and type; performance comes from Spinifex local storage", v.VolumeType, v.IOPS, v.Throughput))
			}
			if v.Root {
				r.Differences = append(r.Differences, "root volume: becomes the instance's AMI")
			} else {
				r.Differences = append(r.Differences, fmt.Sprintf("data volume: copied first, then adopted with an import block and attached at %s", v.Device))
			}
			if az(r, r.AvailabilityZone) {
				r.Status = StatusWithDifferences
			}
		case KindKeyPair:
			set(r, StatusSupported, "public key only")
		case KindImage:
			set(r, StatusWithDifferences, "not generated: each instance boots its copied root")
		case KindInstanceProfile:
			if errs := r.InstanceProfile.ReadErrors; len(errs) > 0 {
				set(r, StatusNotSupported, "IAM read failed, so the map can miss a role: "+strings.Join(errs, "; "))
			} else {
				r.Status = StatusSupported
			}
		case KindRole:
			switch {
			case r.Role.PermissionsBoundary != "":
				// The generated role has no boundary, so it could allow more than the source.
				set(r, StatusNotSupported, "permissions boundary "+r.Role.PermissionsBoundary+" is not migrated")
			case len(r.Role.ReadErrors) > 0:
				// A policy that was not read can hold a Deny that the migrated role would lose.
				set(r, StatusNotSupported, "IAM read failed, so the map can miss a policy: "+strings.Join(r.Role.ReadErrors, "; "))
			case trustNamesPrincipal(r):
			case policy(r, r.Role.AssumeRolePolicy):
				set(r, StatusSupported, accountNote(r, r.Role.AssumeRolePolicy)...)
				r.Status = withNotes(r)
			}
		case KindRolePolicy:
			if policy(r, r.RolePolicy.Document) {
				set(r, StatusSupported, accountNote(r, r.RolePolicy.Document)...)
				r.Status = withNotes(r)
			}
		case KindManagedPolicy:
			if policy(r, r.ManagedPolicy.Document) {
				notes := accountNote(r, r.ManagedPolicy.Document)
				if r.ManagedPolicy.AWSManaged {
					notes = append(notes, "AWS managed policy: generated as a customer managed copy")
				}
				set(r, StatusSupported, notes...)
				r.Status = withNotes(r)
			}
		case KindLoadBalancer:
			if id := usesDefaultSG(r.LoadBalancer.SecurityGroups); id != "" {
				set(r, StatusNotSupported, "uses the VPC default group "+id+", which is not migrated")
				continue
			}
			assessLB(r, t, az)
		case KindListener:
			l := r.Listener
			switch {
			case l.Certificates > 0:
				set(r, StatusNotSupported, "TLS listener: certificates are not migrated")
			case l.ExtraRules > 0:
				set(r, StatusNotSupported, fmt.Sprintf("%d listener rules are not migrated", l.ExtraRules))
			case len(l.DefaultActions) != 1 || l.DefaultActions[0].Type != "forward":
				set(r, StatusNotSupported, "only one forward default action is migrated")
			default:
				set(r, StatusSupported)
			}
		case KindTargetGroup:
			tg := r.TargetGroup
			defaults := tgDefaults
			if tg.Protocol == "TCP" || tg.Protocol == "UDP" || tg.Protocol == "TCP_UDP" {
				defaults = nlbTGDefaults
			}
			if nd := nonDefault(tg.Attributes, defaults); len(nd) > 0 {
				r.Differences = append(r.Differences, "non-default attributes generated: "+fmtAttrs(nd))
			}
			if tg.Attributes["preserve_client_ip.enabled"] == "true" {
				r.Differences = append(r.Differences, "preserve_client_ip is accepted, but the Spinifex NLB proxies TCP: targets see the load balancer's private address")
			}
			r.Status = withNotes(r)
		case KindBucket:
			assessBucket(r)
		default:
			set(r, StatusNotSupported, "no rule for kind "+r.Kind)
		}
	}

	counts := map[string]int{}
	for _, r := range m.Resources {
		counts[r.Status]++
	}
	s := Summary{Counts: counts, AZMap: azMap}
	blocked := counts[StatusNotSupported]
	creatable := counts[StatusSupported] + counts[StatusWithDifferences]
	switch {
	case blocked > 0:
		s.Verdict = VerdictBlocked
		s.Banner = fmt.Sprintf("%d of %d resources can be created; %d blocking.", creatable, len(m.Resources), blocked)
	case counts[StatusWithDifferences] > 0:
		s.Verdict = VerdictReadyWithChanges
		s.Banner = fmt.Sprintf("%d of %d resources can be created. Ready to migrate.", creatable, len(m.Resources))
	default:
		s.Verdict = VerdictReady
		s.Banner = fmt.Sprintf("%d of %d resources can be created. Ready to migrate.", creatable, len(m.Resources))
	}
	return s
}

func assessLB(r *Resource, t Destination, az func(*Resource, string) bool) {
	lb := r.LoadBalancer
	if lb.Type != "application" && lb.Type != "network" {
		r.Status = StatusNotSupported
		r.Differences = append(r.Differences, "load balancer type "+lb.Type)
		return
	}
	zones := map[string]bool{}
	for _, z := range lb.Zones {
		if !az(r, z) {
			return
		}
		dst, _ := t.MapAZ(z)
		zones[dst] = true
	}
	defaults := albDefaults
	if lb.Type == "network" {
		defaults = nlbDefaults
		if len(zones) < len(lb.Zones) {
			r.Status = StatusNotSupported
			r.Differences = append(r.Differences, fmt.Sprintf("NLB subnets in %s collapse into one Spinifex AZ", strings.Join(lb.Zones, ", ")))
			return
		}
	} else if len(zones) < len(lb.Zones) {
		r.Differences = append(r.Differences, "subnets in several AZs map to one Spinifex AZ: no zone redundancy")
	}
	if nd := nonDefault(lb.Attributes, defaults); len(nd) > 0 {
		r.Differences = append(r.Differences, "non-default attributes generated: "+fmtAttrs(nd))
	}
	r.Differences = append(r.Differences, "DNS name changes; point the public record at the Spinifex address")
	r.Status = StatusWithDifferences
}

// Spinifex answers NotImplemented to these bucket settings; each is kept only
// when the source uses the AWS default, so dropping it keeps the behaviour.
func assessBucket(r *Resource) {
	b := r.Bucket
	var block, notes []string
	if b.EncryptionAlgo != "" {
		if b.EncryptionAlgo == "AES256" && !b.KMSKey {
			notes = append(notes, "default encryption AES256 not set: Spinifex refuses PutBucketEncryption; AES256 is the AWS default")
		} else {
			block = append(block, "default encryption "+b.EncryptionAlgo+" with a KMS key: Spinifex refuses PutBucketEncryption")
		}
	}
	if b.PublicAccessBlock != "" {
		if b.AllPublicBlocked {
			notes = append(notes, "public access block not set: Spinifex refuses PutPublicAccessBlock; all four on is the AWS default")
		} else {
			block = append(block, "public access block allows public access: Spinifex refuses PutPublicAccessBlock")
		}
	}
	if b.ObjectOwnership != "" {
		if b.ObjectOwnership == "BucketOwnerEnforced" {
			notes = append(notes, "ownership controls not set: Spinifex refuses PutBucketOwnershipControls; BucketOwnerEnforced is the AWS default")
		} else {
			block = append(block, "object ownership "+b.ObjectOwnership+": Spinifex refuses PutBucketOwnershipControls")
		}
	}
	if b.Versioning == "Enabled" {
		block = append(block, "versioning enabled: only the current version of each object is copied")
	}
	if b.HasPolicy {
		block = append(block, "bucket policy: Spinifex has no bucket policies")
	}
	if b.HasWebsite {
		block = append(block, "static website hosting is not offered")
	}
	if b.HasLifecycle {
		notes = append(notes, "lifecycle rules are not migrated")
	}
	if b.HasCORS {
		notes = append(notes, "CORS rules are not migrated")
	}
	notes = append(notes, "objects copied in one pass by the migration, then the bucket is adopted with an import block",
		"object tags copied when Spinifex accepts them; otherwise recorded")
	sort.Strings(block)
	r.Differences = append(block, notes...)
	if len(block) > 0 {
		r.Status = StatusNotSupported
	} else {
		r.Status = StatusWithDifferences
	}
}
