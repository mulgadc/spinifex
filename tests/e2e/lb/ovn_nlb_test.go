//go:build e2e

package lb

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These cases need the cluster to run internal NLBs on the OVN realization.
// They skip unless SPINIFEX_E2E_NLB_REALIZATION=ovn.

//go:embed testdata/ovn-client-userdata.sh
var ovnClientUserData string

const (
	// linePort is the target port that answers each line with its host, the peer
	// address it saw and the line, and keeps the connection open.
	linePort = 9002
	// clientWait bounds the boot of a probe client and its first answer.
	clientWait = 5 * time.Minute
	// servingWait bounds the time from an active NLB to its first answer.
	servingWait = 3 * time.Minute
)

func skipUnlessOVNRealization(t *testing.T) {
	t.Helper()
	if !nlbOnOVN() {
		t.Skip("SPINIFEX_E2E_NLB_REALIZATION is not ovn")
	}
}

// ovnSetup loads the environment, builds the AWS client and makes the key pair
// the instances boot with.
func ovnSetup(t *testing.T) (*harness.AWSClient, string, string) {
	t.Helper()
	skipUnlessOVNRealization(t)
	env := harness.LoadEnv(t)
	skipIfDevNetworking(t, env)
	c := harness.NewAWSClient(t, env)
	artifacts := harness.ArtifactDir(t, env)
	label := strings.ReplaceAll(t.Name(), "/", "-")
	harness.OnFailure(t, func() { dumpDaemonLogs(t, artifacts, label) })
	ensureKeyPair(t, c)
	t.Cleanup(func() { deleteKeyPair(t, c) })
	return c, harness.PreferredAMI(t, c), harness.FirstNanoInstanceType(t, c)
}

func awsCode(err error) string {
	var aerr awserr.Error
	if errors.As(err, &aerr) {
		return aerr.Code()
	}
	return ""
}

// --- VPC fixture -----------------------------------------------------------

type ovnVPC struct {
	f       *sharedFixture
	subnets []string
}

// newOVNVPC makes a VPC with an internet gateway, a public route, one public
// subnet for each CIDR and a default group that admits the test ports.
func newOVNVPC(t *testing.T, c *harness.AWSClient, ami, itype, cidr string, subnetCIDRs ...string) *ovnVPC {
	t.Helper()
	f := &sharedFixture{AMIID: ami, InstanceType: itype}
	out, err := c.EC2.CreateVpc(&ec2.CreateVpcInput{CidrBlock: aws.String(cidr)})
	require.NoError(t, err, "create-vpc %s", cidr)
	f.VPCID = aws.StringValue(out.Vpc.VpcId)
	t.Cleanup(func() { deleteVPC(t, c, f) })
	createIGW(t, c, f)
	t.Cleanup(func() { deleteIGW(t, c, f) })

	v := &ovnVPC{f: f}
	for _, sc := range subnetCIDRs {
		sn, err := c.EC2.CreateSubnet(&ec2.CreateSubnetInput{VpcId: aws.String(f.VPCID), CidrBlock: aws.String(sc)})
		require.NoError(t, err, "create-subnet %s", sc)
		id := aws.StringValue(sn.Subnet.SubnetId)
		t.Cleanup(func() {
			if _, err := c.EC2.DeleteSubnet(&ec2.DeleteSubnetInput{SubnetId: aws.String(id)}); err != nil {
				t.Logf("delete subnet %s: %v", id, err)
			}
		})
		_, err = c.EC2.ModifySubnetAttribute(&ec2.ModifySubnetAttributeInput{
			SubnetId:            aws.String(id),
			MapPublicIpOnLaunch: &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
		})
		require.NoError(t, err, "map public ip on %s", id)
		v.subnets = append(v.subnets, id)
	}
	addPublicRoute(t, c, f)
	t.Cleanup(func() { deletePublicRoute(t, c, f) })
	configureDefaultSG(t, c, f)
	harness.AuthorizeTCPIngress(t, c, f.SecurityGroup, linePort)
	return v
}

type ovnInstance struct {
	id, privateIP, publicIP string
}

// launch starts one instance. fixedIP and pg are optional.
func (v *ovnVPC) launch(t *testing.T, c *harness.AWSClient, subnetID, userData, fixedIP, pg string) *ovnInstance {
	t.Helper()
	in := &ec2.RunInstancesInput{
		ImageId:      aws.String(v.f.AMIID),
		InstanceType: aws.String(v.f.InstanceType),
		KeyName:      aws.String(lbKeyName),
		SubnetId:     aws.String(subnetID),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
		UserData:     aws.String(base64Encode(userData)),
	}
	if fixedIP != "" {
		in.PrivateIpAddress = aws.String(fixedIP)
	}
	if pg != "" {
		in.Placement = &ec2.Placement{GroupName: aws.String(pg)}
	}
	out, err := c.EC2.RunInstances(in)
	require.NoError(t, err, "run-instances in %s", subnetID)
	require.NotEmpty(t, out.Instances)
	id := aws.StringValue(out.Instances[0].InstanceId)
	t.Cleanup(func() { terminateInstances(t, c, []string{id}) })
	harness.WaitForInstanceRunning(t, c, id, 120*time.Second)
	eni := harness.InstanceENI(t, c, id)
	inst := &ovnInstance{id: id, privateIP: privateIP(eni), publicIP: publicIP(eni)}
	t.Logf("instance %s: private %s public %s", inst.id, inst.privateIP, inst.publicIP)
	return inst
}

func (v *ovnVPC) launchApp(t *testing.T, c *harness.AWSClient, subnetID, fixedIP string) *ovnInstance {
	t.Helper()
	return v.launch(t, c, subnetID, appUserData, fixedIP, "")
}

// launchClient starts a probe client and waits until its server answers.
func (v *ovnVPC) launchClient(t *testing.T, c *harness.AWSClient, subnetID, fixedIP, pg string) *ovnInstance {
	t.Helper()
	cl := v.launch(t, c, subnetID, ovnClientUserData, fixedIP, pg)
	require.NotEmpty(t, cl.publicIP, "probe client %s needs a public address", cl.id)
	harness.EventuallyErr(t, func() error {
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(cl.url())
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}, clientWait, 5*time.Second)
	return cl
}

// --- Probe client ----------------------------------------------------------

type ovnReply struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Reply   string `json:"reply"`
	Read    string `json:"read"`
	LocalIP string `json:"local_ip"`
	PeerIP  string `json:"peer_ip"`
	FromIP  string `json:"from_ip"`
	Entry   string `json:"entry"`
	RC      int    `json:"rc"`
	// LocalPort is the source port of an opened session.
	LocalPort int `json:"local_port"`
}

func (in *ovnInstance) url() string { return fmt.Sprintf("http://%s:%d/", in.publicIP, triggerPort) }

// call runs one action on the client and returns its answer.
func (in *ovnInstance) call(req map[string]any) (ovnReply, error) {
	var rep ovnReply
	body, err := json.Marshal(req)
	if err != nil {
		return rep, err
	}
	resp, err := (&http.Client{Timeout: 45 * time.Second}).Post(in.url(), "application/json", bytes.NewReader(body))
	if err != nil {
		return rep, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rep, fmt.Errorf("client %s answered HTTP %d", in.id, resp.StatusCode)
	}
	return rep, json.NewDecoder(resp.Body).Decode(&rep)
}

func (in *ovnInstance) mustCall(t *testing.T, req map[string]any) ovnReply {
	t.Helper()
	rep, err := in.call(req)
	require.NoError(t, err)
	return rep
}

func tcpReq(ip string, port int, send string) map[string]any {
	return map[string]any{"op": "tcp", "ip": ip, "port": port, "send": send, "timeout": 5}
}

func ncReq(ip string, port int) map[string]any {
	return map[string]any{"op": "nc", "ip": ip, "port": port}
}

func udpReq(ip string, port int) map[string]any {
	return map[string]any{"op": "udp", "ip": ip, "port": port, "send": "ping", "timeout": 5}
}

// guestHostname is the hostname the guest takes from its private address. The
// 9000 and 9001 echo servers answer with it.
func guestHostname(ip string) string {
	return "ip-" + strings.ReplaceAll(ip, ".", "-")
}

// lineReply splits an answer of the line server into host, peer address and line.
func lineReply(reply string) (host, peer, line string) {
	p := strings.SplitN(reply, " ", 3)
	for len(p) < 3 {
		p = append(p, "")
	}
	return p[0], p[1], p[2]
}

// waitLine waits until the client gets a full answer from the line server at
// ip and returns it.
func waitLine(t *testing.T, cl *ovnInstance, ip string, port int, want string) ovnReply {
	t.Helper()
	var got ovnReply
	harness.EventuallyErr(t, func() error {
		rep, err := cl.call(tcpReq(ip, port, "hello"))
		if err != nil {
			return err
		}
		host, _, _ := lineReply(rep.Reply)
		if rep.Status != "connected" || (want != "" && host != want) {
			return fmt.Errorf("client %s to %s:%d: status %q, answer %q (%s)", cl.id, ip, port, rep.Status, rep.Reply, rep.Error)
		}
		got = rep
		return nil
	}, servingWait, 5*time.Second)
	return got
}

// --- Load balancer helpers --------------------------------------------------

// targetGroup creates a TCP or UDP group in the VPC and registers the targets.
func (v *ovnVPC) targetGroup(t *testing.T, c *harness.AWSClient, name, proto string, port int64, ids ...string) string {
	t.Helper()
	var arn string
	if proto == "UDP" {
		arn = createUDPTargetGroup(t, c, v.f, name)
	} else {
		arn = createTargetGroup(t, c, v.f, name, proto, port, "")
	}
	t.Cleanup(func() { deleteTargetGroup(t, c, arn) })
	if len(ids) > 0 {
		registerTargets(t, c, arn, ids)
		t.Cleanup(func() { deregisterTargets(t, c, arn, ids) })
	}
	return arn
}

func mapping(subnetID, addr string) *elbv2.SubnetMapping {
	m := &elbv2.SubnetMapping{SubnetId: aws.String(subnetID)}
	if addr != "" {
		m.PrivateIPv4Address = aws.String(addr)
	}
	return m
}

func tryCreateOVNLB(c *harness.AWSClient, name string, mappings []*elbv2.SubnetMapping, sgIDs []string) (lbInfo, error) {
	in := &elbv2.CreateLoadBalancerInput{
		Name:           aws.String(name),
		Type:           aws.String("network"),
		Scheme:         aws.String("internal"),
		SubnetMappings: mappings,
	}
	if len(sgIDs) > 0 {
		in.SecurityGroups = aws.StringSlice(sgIDs)
	}
	out, err := c.ELBv2.CreateLoadBalancer(in)
	if err != nil {
		return lbInfo{}, err
	}
	if len(out.LoadBalancers) == 0 {
		return lbInfo{}, errors.New("create-load-balancer returned no load balancer")
	}
	lb := out.LoadBalancers[0]
	arn := aws.StringValue(lb.LoadBalancerArn)
	parts := strings.Split(arn, "/")
	return lbInfo{
		ARN:     arn,
		ID:      parts[len(parts)-1],
		Scheme:  aws.StringValue(lb.Scheme),
		Type:    aws.StringValue(lb.Type),
		DNSName: aws.StringValue(lb.DNSName),
	}, nil
}

// createOVNLB creates the NLB and registers its delete.
func createOVNLB(t *testing.T, c *harness.AWSClient, name string, mappings []*elbv2.SubnetMapping, sgIDs []string) lbInfo {
	t.Helper()
	lb, err := tryCreateOVNLB(c, name, mappings, sgIDs)
	require.NoErrorf(t, err, "create-load-balancer %s", name)
	t.Cleanup(func() { deleteLB(t, c, lb) })
	t.Logf("NLB %s: %s", name, lb.ARN)
	return lb
}

// listen adds a listener and registers its delete.
func listen(t *testing.T, c *harness.AWSClient, lb lbInfo, proto string, port int64, tgArn string) {
	t.Helper()
	l := createListener(t, c, lb.ARN, proto, port, tgArn)
	t.Cleanup(func() { deleteListener(t, c, l) })
}

// activeVIP waits for the NLB to be active and returns its only VIP. It also
// checks that the NLB has no system VM.
func activeVIP(t *testing.T, c *harness.AWSClient, lb lbInfo, label string) string {
	t.Helper()
	harness.WaitForLBActive(t, c, lb.ARN, label, 5*time.Minute)
	assertNoLBSystemVM(t, c, lb, label)
	vips, _ := lbPrivateVIP(t, c, lb.ARN)
	require.Lenf(t, vips, 1, "%s: want one private VIP", label)
	return vips[0]
}

// nlbGroup makes a group that admits one TCP port from one source range.
func nlbGroup(t *testing.T, c *harness.AWSClient, v *ovnVPC, name, cidr string, port int64) string {
	t.Helper()
	out, err := c.EC2.CreateSecurityGroup(&ec2.CreateSecurityGroupInput{
		VpcId:       aws.String(v.f.VPCID),
		GroupName:   aws.String(name),
		Description: aws.String("ovn nlb e2e load balancer group"),
	})
	require.NoError(t, err, "create-security-group %s", name)
	id := aws.StringValue(out.GroupId)
	t.Cleanup(func() { deleteSecurityGroup(t, c, id) })
	setGroupSource(t, c, id, cidr, port, true)
	return id
}

func groupPermission(cidr string, port int64) []*ec2.IpPermission {
	return []*ec2.IpPermission{{
		IpProtocol: aws.String("tcp"),
		FromPort:   aws.Int64(port),
		ToPort:     aws.Int64(port),
		IpRanges:   []*ec2.IpRange{{CidrIp: aws.String(cidr)}},
	}}
}

// setGroupSource adds or removes the inbound rule for one TCP port and source.
func setGroupSource(t *testing.T, c *harness.AWSClient, sgID, cidr string, port int64, allow bool) {
	t.Helper()
	if allow {
		_, err := c.EC2.AuthorizeSecurityGroupIngress(&ec2.AuthorizeSecurityGroupIngressInput{
			GroupId: aws.String(sgID), IpPermissions: groupPermission(cidr, port),
		})
		require.NoError(t, err, "authorize %s tcp/%d on %s", cidr, port, sgID)
		return
	}
	_, err := c.EC2.RevokeSecurityGroupIngress(&ec2.RevokeSecurityGroupIngressInput{
		GroupId: aws.String(sgID), IpPermissions: groupPermission(cidr, port),
	})
	require.NoError(t, err, "revoke %s tcp/%d on %s", cidr, port, sgID)
}

// --- Cases -------------------------------------------------------------------

// TestADR0020S7_TargetSeesTheClientAddress shows that the target sees the client private address and not an address of the NLB.
// Verifies: ADR-0020:S7
func TestADR0020S7_TargetSeesTheClientAddress(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.220.0.0/16", "10.220.1.0/24")
	app := v.launchApp(t, c, v.subnets[0], "")
	client := v.launchClient(t, c, v.subnets[0], "", "")

	tg := v.targetGroup(t, c, "ovn-peer-tg", "TCP", linePort, app.id)
	lb := createOVNLB(t, c, "ovn-peer", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, nil)
	listen(t, c, lb, "TCP", linePort, tg)
	vip := activeVIP(t, c, lb, "peer address")

	rep := waitLine(t, client, vip, linePort, app.id)
	_, peer, _ := lineReply(rep.Reply)
	assert.Equal(t, client.privateIP, peer, "the target must see the client private address")
	assert.Equal(t, vip, rep.PeerIP, "the client must see the VIP as the peer of its connection")
}

// TestADR0020S7_SameSubnetAndRoutedClientsReachTheVIP shows that a client in the subnet of the VIP and a client in another subnet of the VPC both reach it over TCP and UDP.
// Verifies: ADR-0020:S7
func TestADR0020S7_SameSubnetAndRoutedClientsReachTheVIP(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.221.0.0/16", "10.221.1.0/24", "10.221.2.0/24")
	app := v.launchApp(t, c, v.subnets[0], "")
	same := v.launchClient(t, c, v.subnets[0], "", "")
	routed := v.launchClient(t, c, v.subnets[1], "", "")

	tcpTG := v.targetGroup(t, c, "ovn-reach-tcp", "TCP", linePort, app.id)
	udpTG := v.targetGroup(t, c, "ovn-reach-udp", "UDP", udpPort, app.id)
	lb := createOVNLB(t, c, "ovn-reach", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, nil)
	listen(t, c, lb, "TCP", linePort, tcpTG)
	listen(t, c, lb, "UDP", udpPort, udpTG)
	vip := activeVIP(t, c, lb, "same subnet and routed")

	for name, cl := range map[string]*ovnInstance{"same subnet": same, "routed": routed} {
		rep := waitLine(t, cl, vip, linePort, app.id)
		assert.Equalf(t, vip, rep.PeerIP, "%s client: TCP replies must come from the VIP", name)

		harness.EventuallyErr(t, func() error {
			u, err := cl.call(udpReq(vip, udpPort))
			if err != nil {
				return err
			}
			if u.Status != "reply" || u.Reply != guestHostname(app.privateIP) {
				return fmt.Errorf("%s client: UDP status %q, answer %q (%s)", name, u.Status, u.Reply, u.Error)
			}
			assert.Equalf(t, vip, u.FromIP, "%s client: UDP replies must come from the VIP", name)
			return nil
		}, servingWait, 5*time.Second)
	}
}

// TestADR0020S7_NLBGroupRulesFilterTheVIPBeforeTranslation shows that the NLB group refuses a client it does not admit although the target group admits that client.
// Verifies: ADR-0020:S7
func TestADR0020S7_NLBGroupRulesFilterTheVIPBeforeTranslation(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.222.0.0/16", "10.222.1.0/24")
	app := v.launchApp(t, c, v.subnets[0], "")
	admitted := v.launchClient(t, c, v.subnets[0], "", "")
	other := v.launchClient(t, c, v.subnets[0], "", "")

	sg := nlbGroup(t, c, v, "ovn-filter-sg", admitted.privateIP+"/32", linePort)
	tg := v.targetGroup(t, c, "ovn-filter-tg", "TCP", linePort, app.id)
	lb := createOVNLB(t, c, "ovn-filter", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, []string{sg})
	listen(t, c, lb, "TCP", linePort, tg)
	vip := activeVIP(t, c, lb, "NLB group filter")

	waitLine(t, admitted, vip, linePort, app.id)
	harness.EventuallyErr(t, func() error {
		rep, err := other.call(tcpReq(vip, linePort, "hello"))
		if err != nil {
			return err
		}
		if rep.Status == "connected" {
			return fmt.Errorf("the client that the NLB group does not admit connected to %s", vip)
		}
		t.Logf("client outside the NLB group: %s (%s)", rep.Status, rep.Error)
		return nil
	}, time.Minute, 5*time.Second)

	direct := other.mustCall(t, tcpReq(app.privateIP, linePort, "hello"))
	host, _, _ := lineReply(direct.Reply)
	assert.Equal(t, app.id, host, "the target group must admit the client the NLB group refuses")
}

// TestADR0020S7_OpenFlowSurvivesNLBGroupRuleChange shows that an open flow keeps working in both directions when the rule that admitted it is removed, while a new connection is refused until the rule returns.
// Verifies: ADR-0020:S7
func TestADR0020S7_OpenFlowSurvivesNLBGroupRuleChange(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.223.0.0/16", "10.223.1.0/24")
	app := v.launchApp(t, c, v.subnets[0], "")
	client := v.launchClient(t, c, v.subnets[0], "", "")

	cidr := client.privateIP + "/32"
	sg := nlbGroup(t, c, v, "ovn-flow-sg", cidr, linePort)
	tg := v.targetGroup(t, c, "ovn-flow-tg", "TCP", linePort, app.id)
	lb := createOVNLB(t, c, "ovn-flow", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, []string{sg})
	listen(t, c, lb, "TCP", linePort, tg)
	vip := activeVIP(t, c, lb, "open flow")
	waitLine(t, client, vip, linePort, app.id)

	open := client.mustCall(t, map[string]any{"op": "open", "id": "flow", "ip": vip, "port": linePort, "timeout": 5})
	require.Equal(t, "connected", open.Status, "open the long flow: %s", open.Error)
	t.Cleanup(func() { _, _ = client.call(map[string]any{"op": "close", "id": "flow"}) })
	exchange := func(word string) {
		t.Helper()
		rep := client.mustCall(t, map[string]any{"op": "xchg", "id": "flow", "send": word, "timeout": 10})
		host, _, line := lineReply(rep.Reply)
		assert.Equalf(t, "ok", rep.Status, "open flow, %q: %s", word, rep.Error)
		assert.Equalf(t, app.id, host, "open flow, %q: answer %q", word, rep.Reply)
		assert.Equalf(t, word, line, "open flow, %q: answer %q", word, rep.Reply)
		assert.Equalf(t, vip, rep.PeerIP, "open flow, %q: the reply must come from the VIP", word)
	}
	exchange("before")

	setGroupSource(t, c, sg, cidr, linePort, false)
	harness.EventuallyErr(t, func() error {
		rep, err := client.call(tcpReq(vip, linePort, "new"))
		if err != nil {
			return err
		}
		if rep.Status == "connected" {
			return errors.New("a new connection still reaches the VIP after the rule was removed")
		}
		return nil
	}, 2*time.Minute, 5*time.Second)
	exchange("rule-removed")

	setGroupSource(t, c, sg, cidr, linePort, true)
	waitLine(t, client, vip, linePort, app.id)
	exchange("rule-restored")
}

// TestOVNNLB_ZeroTargetsBehaviour shows that an NLB with a listener and no registered target answers ARP for its VIP and silently drops the connection, and a port with no listener too, so the client times out as it does on AWS.
func TestOVNNLB_ZeroTargetsBehaviour(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.225.0.0/16", "10.225.1.0/24")
	client := v.launchClient(t, c, v.subnets[0], "", "")

	tg := v.targetGroup(t, c, "ovn-zero-tg", "TCP", linePort)
	lb := createOVNLB(t, c, "ovn-zero", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, nil)
	listen(t, c, lb, "TCP", linePort, tg)

	var state, vip string
	harness.EventuallyErr(t, func() error {
		out, err := c.ELBv2.DescribeLoadBalancers(&elbv2.DescribeLoadBalancersInput{LoadBalancerArns: []*string{aws.String(lb.ARN)}})
		if err != nil {
			return err
		}
		if len(out.LoadBalancers) == 0 {
			return errors.New("load balancer not described")
		}
		state = aws.StringValue(out.LoadBalancers[0].State.Code)
		if state != "active" && state != "provisioning" {
			return nil
		}
		vips, _ := lbPrivateVIP(t, c, lb.ARN)
		if len(vips) > 0 {
			vip = vips[0]
		}
		if state == "active" {
			return nil
		}
		return fmt.Errorf("state %s", state)
	}, 3*time.Minute, 5*time.Second)
	t.Logf("OBSERVATION zero targets: NLB state %q, VIP %q", state, vip)
	if vip == "" {
		vips, _ := lbPrivateVIP(t, c, lb.ARN)
		require.NotEmpty(t, vips, "the NLB has no private VIP to probe")
		vip = vips[0]
	}

	var rep, neigh ovnReply
	harness.EventuallyErr(t, func() error {
		var err error
		if rep, err = client.call(tcpReq(vip, linePort, "hello")); err != nil {
			return err
		}
		if neigh, err = client.call(map[string]any{"op": "neigh", "ip": vip}); err != nil {
			return err
		}
		if rep.Status != "timeout" || !strings.Contains(neigh.Entry, "lladdr") {
			return fmt.Errorf("connect %q (error %q), ARP entry %q", rep.Status, rep.Error, neigh.Entry)
		}
		return nil
	}, time.Minute, 5*time.Second)
	t.Logf("OBSERVATION zero targets: TCP connect to the VIP gave %q (error %q)", rep.Status, rep.Error)
	t.Logf("OBSERVATION zero targets: client ARP entry for the VIP after the connect: %q", neigh.Entry)

	const unlistenedPort = 22
	other := client.mustCall(t, tcpReq(vip, unlistenedPort, "hello"))
	t.Logf("OBSERVATION zero targets: TCP connect to unlistened port %d gave %q (error %q)", unlistenedPort, other.Status, other.Error)
	assert.Equal(t, "timeout", other.Status, "a port with no listener must drop silently")
}

// TestOVNNLB_RequestedAddressErrors records the error code and message of each refused VIP request. AWS does not document these codes, so it asserts only the codes that the code under test sets.
func TestOVNNLB_RequestedAddressErrors(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.224.0.0/16", "10.224.1.0/24", "10.224.2.0/28")
	app := v.launchApp(t, c, v.subnets[0], "")

	refused := func(t *testing.T, name string, m *elbv2.SubnetMapping, wantCode string) {
		t.Helper()
		lb, err := tryCreateOVNLB(c, name, []*elbv2.SubnetMapping{m}, nil)
		if err == nil {
			t.Cleanup(func() { deleteLB(t, c, lb) })
			t.Fatalf("create-load-balancer %s was accepted", name)
		}
		var aerr awserr.Error
		require.ErrorAs(t, err, &aerr)
		t.Logf("OBSERVATION %s: code %q, message %q", name, aerr.Code(), aerr.Message())
		assert.Equal(t, wantCode, aerr.Code(), "%s: error code", name)
	}

	t.Run("AddressInUse", func(t *testing.T) {
		refused(t, "ovn-addr-inuse", mapping(v.subnets[0], app.privateIP), "InvalidConfigurationRequest")
	})
	t.Run("AddressOutsideTheSubnet", func(t *testing.T) {
		refused(t, "ovn-addr-outside", mapping(v.subnets[0], "10.224.9.9"), "InvalidConfigurationRequest")
	})
	t.Run("FullSubnet", func(t *testing.T) {
		// A /28 has fewer usable addresses than maxFill, so the fill stops at
		// the first refused interface whatever code the refusal carries.
		const maxFill = 20
		created, full := 0, false
		for i := 0; i < maxFill; i++ {
			out, err := c.EC2.CreateNetworkInterface(&ec2.CreateNetworkInterfaceInput{
				SubnetId:    aws.String(v.subnets[1]),
				Description: aws.String("ovn nlb e2e fill"),
			})
			if err != nil {
				code := ""
				var aerr awserr.Error
				if errors.As(err, &aerr) {
					code = aerr.Code()
				}
				t.Logf("OBSERVATION ovn-fill: network interface %d refused with code %q (%v)", i+1, code, err)
				full = true
				break
			}
			created++
			eniID := aws.StringValue(out.NetworkInterface.NetworkInterfaceId)
			t.Cleanup(func() {
				if _, err := c.EC2.DeleteNetworkInterface(&ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(eniID)}); err != nil {
					t.Logf("delete network interface %s: %v", eniID, err)
				}
			})
		}
		require.Positive(t, created, "no network interface fit in the small subnet")
		if !full {
			t.Skipf("the small subnet still had free addresses after %d network interfaces", maxFill)
		}
		refused(t, "ovn-addr-full", mapping(v.subnets[1], ""), "InvalidSubnet")
	})
}

// TestADR0020S10_OverlappingVPCsKeepTheirOwnFlows shows that two VPCs with identical addresses and ports keep their flows apart when their clients run on one chassis.
// Verifies: ADR-0020:S10
func TestADR0020S10_OverlappingVPCsKeepTheirOwnFlows(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	const (
		cidr     = "10.230.0.0/16"
		subnet   = "10.230.1.0/24"
		clientIP = "10.230.1.10"
		targetIP = "10.230.1.20"
		vipIP    = "10.230.1.30"
	)

	pg := fmt.Sprintf("ovn-overlap-%d", time.Now().Unix())
	_, err := c.EC2.CreatePlacementGroup(&ec2.CreatePlacementGroupInput{
		GroupName: aws.String(pg),
		Strategy:  aws.String("cluster"),
	})
	require.NoError(t, err, "create the cluster placement group that keeps both clients on one node")
	t.Cleanup(func() {
		if _, err := c.EC2.DeletePlacementGroup(&ec2.DeletePlacementGroupInput{GroupName: aws.String(pg)}); err != nil {
			t.Logf("delete placement group %s: %v", pg, err)
		}
	})

	type side struct {
		client, target *ovnInstance
		vip            string
	}
	sides := make([]side, 2)
	for i := range sides {
		v := newOVNVPC(t, c, ami, itype, cidr, subnet)
		s := &sides[i]
		s.target = v.launchApp(t, c, v.subnets[0], targetIP)
		s.client = v.launchClient(t, c, v.subnets[0], clientIP, pg)
		tg := v.targetGroup(t, c, fmt.Sprintf("ovn-overlap-tg-%d", i), "TCP", linePort, s.target.id)
		lb := createOVNLB(t, c, fmt.Sprintf("ovn-overlap-%d", i), []*elbv2.SubnetMapping{mapping(v.subnets[0], vipIP)}, nil)
		listen(t, c, lb, "TCP", linePort, tg)
		s.vip = activeVIP(t, c, lb, fmt.Sprintf("overlap VPC %d", i))
		assert.Equal(t, vipIP, s.vip, "VPC %d: the requested VIP", i)
		assert.Equal(t, clientIP, s.client.privateIP, "VPC %d: client address", i)
	}
	require.NotEqual(t, sides[0].target.id, sides[1].target.id)

	cluster, err := harness.ClusterFromEnv()
	require.NoError(t, err, "the overlap gate needs the chassis of both clients")
	n0 := harness.InstanceHostingNode(t, cluster, sides[0].client.id)
	n1 := harness.InstanceHostingNode(t, cluster, sides[1].client.id)
	require.Truef(t, n0 != nil && n1 != nil, "chassis of the two clients not found (node 0 %v, node 1 %v)", n0, n1)
	t.Logf("client chassis: %s and %s", n0.Name, n1.Name)
	require.Equal(t, n0.Name, n1.Name, "both clients must run on one chassis")

	for i := range sides {
		waitLine(t, sides[i].client, sides[i].vip, linePort, sides[i].target.id)
	}
	// Both clients hold one open flow from the same source port, so the two
	// flows have identical five-tuples on one chassis at the same time.
	const sport = 47001
	for i, s := range sides {
		rep := s.client.mustCall(t, map[string]any{"op": "open", "id": "overlap", "ip": s.vip, "port": linePort, "sport": sport, "timeout": 5})
		require.Equalf(t, "connected", rep.Status, "VPC %d: open the flow: %s", i, rep.Error)
		require.Equalf(t, sport, rep.LocalPort, "VPC %d: source port", i)
		cl := s.client
		t.Cleanup(func() { _, _ = cl.call(map[string]any{"op": "close", "id": "overlap"}) })
	}
	const rounds = 5
	for r := 0; r < rounds; r++ {
		for i, s := range sides {
			rep := s.client.mustCall(t, map[string]any{"op": "xchg", "id": "overlap", "send": fmt.Sprintf("round-%d", r), "timeout": 10})
			host, peer, _ := lineReply(rep.Reply)
			assert.Equalf(t, s.target.id, host, "VPC %d round %d: the client must reach only its own target", i, r)
			assert.Equalf(t, clientIP, peer, "VPC %d round %d: the target must see its own client", i, r)
		}
	}
}

// closePort is the target port that answers and closes without reading.
const closePort = 9003

// tcpShots makes single-shot TCP connects that each send one line, and counts
// the outcomes: a reply, an empty read with its state, or a failed connect.
func tcpShots(t *testing.T, cl *ovnInstance, ip string, port, shots int) map[string]int {
	t.Helper()
	out := make(map[string]int)
	for i := 0; i < shots; i++ {
		rep, err := cl.call(tcpReq(ip, port, "hello"))
		switch {
		case err != nil:
			out["call-error"]++
		case rep.Status != "connected":
			out["connect-"+rep.Status]++
		case rep.Reply != "":
			out["reply"]++
		default:
			out["empty-"+rep.Read]++
		}
	}
	return out
}

// ncShots runs the legacy nc probe shots times and counts the outcomes like
// tcpShots, with nc's exit code on an empty answer.
func ncShots(t *testing.T, cl *ovnInstance, ip string, port, shots int) map[string]int {
	t.Helper()
	out := make(map[string]int)
	for i := 0; i < shots; i++ {
		rep, err := cl.call(ncReq(ip, port))
		switch {
		case err != nil:
			out["call-error"]++
		case rep.Reply != "":
			out["reply"]++
		case rep.Status == "empty":
			out[fmt.Sprintf("empty-rc%d", rep.RC)]++
		default:
			out[rep.Status]++
		}
	}
	return out
}

// TestOVNNLB_ServerCloseWithUnreadDataResetsTheClient compares a server that reads the line before it answers with one that closes with the line unread, through the VIP and directly, from a same-subnet and a routed client. An NLB passes TCP through, so on AWS too the second server resets its client; only the first is asserted.
func TestOVNNLB_ServerCloseWithUnreadDataResetsTheClient(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.226.0.0/16", "10.226.1.0/24", "10.226.2.0/24")
	harness.AuthorizeTCPIngress(t, c, v.f.SecurityGroup, closePort)
	apps := []*ovnInstance{v.launchApp(t, c, v.subnets[0], ""), v.launchApp(t, c, v.subnets[0], "")}
	clients := []struct {
		name string
		cl   *ovnInstance
	}{
		{"same subnet", v.launchClient(t, c, v.subnets[0], "", "")},
		{"routed", v.launchClient(t, c, v.subnets[1], "", "")},
	}
	ids := []string{apps[0].id, apps[1].id}
	lb := createOVNLB(t, c, "ovn-rst", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, nil)
	for _, port := range []int64{linePort, tcpPort, closePort} {
		listen(t, c, lb, "TCP", port, v.targetGroup(t, c, fmt.Sprintf("ovn-rst-%d", port), "TCP", port, ids...))
	}
	vip := activeVIP(t, c, lb, "unread data reset")
	harness.OnFailure(t, func() {
		dumpNLBDataPath(t, c, nlbPath{vpcID: v.f.VPCID, clientID: clients[0].cl.id, vip: vip, port: linePort,
			backends: []string{apps[0].privateIP, apps[1].privateIP}})
	})
	for _, k := range clients {
		waitLine(t, k.cl, vip, linePort, "")
	}

	const shots = 20
	for _, k := range clients {
		paths := []struct {
			name, ip string
			port     int
			nc       bool
		}{
			{"VIP:9002 read-first", vip, linePort, false},
			{"VIP:9000 answer-shutdown-drain", vip, tcpPort, false},
			{"VIP:9003 close-unread", vip, closePort, false},
			{"direct:9003 close-unread", apps[0].privateIP, closePort, false},
			{"nc VIP:9003 close-unread", vip, closePort, true},
			{"nc direct:9003 close-unread", apps[0].privateIP, closePort, true},
		}
		for _, p := range paths {
			var got map[string]int
			if p.nc {
				got = ncShots(t, k.cl, p.ip, p.port, shots)
			} else {
				got = tcpShots(t, k.cl, p.ip, p.port, shots)
			}
			t.Logf("OBSERVATION unread-reset: %s client, %s: %v", k.name, p.name, got)
			if p.port == linePort {
				assert.Equalf(t, map[string]int{"reply": shots}, got, "%s client: every connect through the VIP to the read-first server must get its reply", k.name)
			}
		}
	}
}
