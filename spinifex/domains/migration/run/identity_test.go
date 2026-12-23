package run

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

type signatures struct {
	mu  sync.Mutex
	all []string
}

func (s *signatures) add(a string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, a)
}

func (s *signatures) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.all)
}

// identityServer answers the IAM and EC2 identity reads of one object of
// each kind, and "not found" for any other name.
func identityServer(t *testing.T, signed *signatures) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		signed.add(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/xml")
		iamNotFound := `<ErrorResponse><Error><Type>Sender</Type><Code>NoSuchEntity</Code><Message>no</Message></Error><RequestId>1</RequestId></ErrorResponse>`
		switch r.Form.Get("Action") {
		case "GetRole":
			if r.Form.Get("RoleName") != "web" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(iamNotFound))
				return
			}
			_, _ = w.Write([]byte(`<GetRoleResponse><GetRoleResult><Role><RoleId>AROAWEB</RoleId><RoleName>web</RoleName>` +
				`<Arn>arn:aws:iam::123456789012:role/web</Arn><Path>/</Path><CreateDate>2026-01-01T00:00:00Z</CreateDate></Role></GetRoleResult></GetRoleResponse>`))
		case "GetInstanceProfile":
			_, _ = w.Write([]byte(`<GetInstanceProfileResponse><GetInstanceProfileResult><InstanceProfile><InstanceProfileId>AIPAWEB</InstanceProfileId>` +
				`<InstanceProfileName>web</InstanceProfileName><Arn>arn:aws:iam::123456789012:instance-profile/web</Arn><Path>/</Path>` +
				`<CreateDate>2026-01-01T00:00:00Z</CreateDate><Roles/></InstanceProfile></GetInstanceProfileResult></GetInstanceProfileResponse>`))
		case "GetPolicy":
			_, _ = w.Write([]byte(`<GetPolicyResponse><GetPolicyResult><Policy><PolicyId>ANPAWEB</PolicyId><PolicyName>p</PolicyName>` +
				`</Policy></GetPolicyResult></GetPolicyResponse>`))
		case "DescribeKeyPairs":
			if r.Form.Get("KeyName.1") != "k" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`<Response><Errors><Error><Code>InvalidKeyPair.NotFound</Code><Message>no</Message></Error></Errors><RequestID>1</RequestID></Response>`))
				return
			}
			_, _ = w.Write([]byte(`<DescribeKeyPairsResponse><keySet><item><keyPairId>key-0123</keyPairId><keyName>k</keyName></item></keySet></DescribeKeyPairsResponse>`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The signed reader gives the immutable ID of each kind, "" for an object
// that does not exist, and signs each read with the passed-role session.
func TestSignedIdentitiesReadEachKindAsThePassedRole(t *testing.T) {
	signed := &signatures{}
	srv := identityServer(t, signed)
	probe := SignedIdentities{Config: Config{Region: "ap-southeast-2", HTTP: srv.Client(),
		Endpoints: generate.Endpoints{IAM: srv.URL, EC2: srv.URL}}}
	creds := aws.Credentials{AccessKeyID: "ASIAROLE1", SecretAccessKey: "s", SessionToken: "t"}
	cases := []struct{ kind, id, want string }{
		{"aws_iam_role", "web", "AROAWEB"},
		{"aws_iam_role", "gone", ""},
		{"aws_iam_instance_profile", "web", "AIPAWEB"},
		{"aws_iam_policy", "arn:aws:iam::123456789012:policy/p", "ANPAWEB"},
		{"aws_key_pair", "k", "key-0123"},
		{"aws_key_pair", "gone", ""},
	}
	for _, c := range cases {
		got, err := probe.Identity(t.Context(), creds, c.kind, c.id)
		require.NoError(t, err, "%s %s", c.kind, c.id)
		assert.Equal(t, c.want, got, "%s %s", c.kind, c.id)
	}
	signedBy := signed.list()
	require.Len(t, signedBy, len(cases))
	for _, a := range signedBy {
		assert.Contains(t, a, "Credential=ASIAROLE1/")
	}
	_, err := probe.Identity(t.Context(), creds, "aws_vpc", "vpc-1")
	require.Error(t, err)
}

// Only the kinds whose provider ID is a reusable name need a proven
// identity, and each needs its immutable ID in the state.
func TestTrustedIdentitiesComeFromTheState(t *testing.T) {
	insts, err := stateInstances(tofuState(1, resVPC, resRole,
		tofuRes{kind: "aws_key_pair", name: "k", attrs: map[string]any{"id": "k", "key_pair_id": "key-1"}},
		tofuRes{kind: "aws_iam_policy", name: "p", attrs: map[string]any{"id": "arn:p", "policy_id": "ANPA1"}}))
	require.NoError(t, err)
	got, err := trustedIdentities(insts)
	require.NoError(t, err)
	assert.Equal(t, []trustedIdentity{
		{addr: "aws_iam_role.r", kind: "aws_iam_role", providerID: "migrated-role", id: "AROAORIGINAL"},
		{addr: "aws_key_pair.k", kind: "aws_key_pair", providerID: "k", id: "key-1"},
		{addr: "aws_iam_policy.p", kind: "aws_iam_policy", providerID: "arn:p", id: "ANPA1"},
	}, got)

	insts, err = stateInstances(tofuState(1, tofuRes{kind: "aws_iam_instance_profile", name: "ip", attrs: map[string]any{"id": "ip"}}))
	require.NoError(t, err)
	_, err = trustedIdentities(insts)
	require.ErrorContains(t, err, "unique_id of aws_iam_instance_profile.ip")
}

// The state addresses keep the module, the data mode and the index key.
func TestStateInstancesNameEachAddress(t *testing.T) {
	raw := `{"resources":[` +
		`{"module":"module.m","mode":"managed","type":"aws_vpc","name":"a","instances":[{"attributes":{}}]},` +
		`{"mode":"data","type":"aws_ami","name":"x","instances":[{"attributes":{}}]},` +
		`{"mode":"managed","type":"aws_subnet","name":"s","instances":[{"index_key":0,"attributes":{}},{"index_key":"b","attributes":{}}]}]}`
	insts, err := stateInstances([]byte(raw))
	require.NoError(t, err)
	var addrs []string
	for _, in := range insts {
		addrs = append(addrs, in.addr)
	}
	assert.Equal(t, []string{"module.m.aws_vpc.a", "data.aws_ami.x", `aws_subnet.s[0]`, `aws_subnet.s["b"]`}, addrs)
	_, err = stateInstances([]byte(`{"resources":[{"type":"aws_vpc","name":"a","instances":[{"index_key":true}]}]}`))
	require.Error(t, err)
	_, err = stateInstances([]byte(strings.Repeat("x", 3)))
	require.Error(t, err)
}
