package spinifexui

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testOrigin = "https://console.example.test"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// testBroker returns a broker with one live session and the gateway requests
// it sends.
func testBroker(t *testing.T) (*hostedBroker, string, *[]*http.Request) {
	t.Helper()
	sent := &[]*http.Request{}
	gateway := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*sent = append(*sent, r)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	b, err := newHostedBroker(&HostedSignIn{
		Issuer: "https://issuer.example.test", ClientID: "client", RedirectURI: testOrigin + "/auth/oidc/callback",
		RoleARN: "arn:aws:iam::000000000001:role/reader", Subject: "subject", Origin: testOrigin,
		IssuerClient: http.DefaultClient, RecordEvents: true,
	}, "gateway.example.test:9999", "ap-southeast-2", gateway)
	require.NoError(t, err)
	b.sessions["sid"] = &hostedSession{
		creds:    &sts.Credentials{AccessKeyId: aws.String("ASIAHOSTEDSESSION001"), SecretAccessKey: aws.String("s"), SessionToken: aws.String("t")},
		identity: testRoleIdentity,
		arn:      "arn:aws:sts::000000000001:assumed-role/reader/s", account: "000000000001",
		expiry: time.Now().Add(time.Hour),
	}
	return b, "sid", sent
}

func sameOriginRequest(method, path, body, sid string) *http.Request {
	r := httptest.NewRequest(method, testOrigin+path, strings.NewReader(body))
	r.Header.Set("Origin", testOrigin)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if sid != "" {
		r.AddCookie(&http.Cookie{Name: hostedSessionCookie, Value: sid})
	}
	return r
}

// A request with both a hosted cookie and the browser's own SigV4 credentials
// is refused on both proxies. This is an access-key tab that is still open
// when another tab completes SSO sign-in.
func TestHostedProxies_RefuseBothCredentials(t *testing.T) {
	signals := map[string]func(*http.Request){
		"access-key tab after SSO sign-in": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIABROWSERKEY000001/20261211/ap-southeast-2/ec2/aws4_request, SignedHeaders=host, Signature=00")
		},
		"browser session token": func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "browser") },
		"presigned query":       func(r *http.Request) { r.URL.RawQuery = "X-Amz-Signature=00" },
	}
	requests := map[string]func(*hostedBroker, string) (http.Handler, *http.Request){
		"awsgw": func(b *hostedBroker, sid string) (http.Handler, *http.Request) {
			return b.proxy(http.NotFoundHandler()), hostedQuery("Action=DescribeRegions&Version=2016-11-15", sid)
		},
		"s3": func(b *hostedBroker, sid string) (http.Handler, *http.Request) {
			return b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443"),
				hostedS3(http.MethodPut, "/proxy/s3/bucket/key", strings.NewReader("x"), sid)
		},
	}
	for proxy, build := range requests {
		for name, sign := range signals {
			t.Run(proxy+" "+name, func(t *testing.T) {
				b, sid, sent := testBroker(t)
				h, r := build(b, sid)
				sign(r)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)

				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Empty(t, *sent, "nothing is forwarded under either principal")
				ev := b.cfg.Events()
				require.Len(t, ev, 1)
				assert.Equal(t, "browser signature with a hosted session", ev[0].Outcome)
			})
		}
	}
}

func TestHostedProxy_NoCookieKeepsKeyPath(t *testing.T) {
	b, _, sent := testBroker(t)
	keyProxyUsed := false
	h := b.proxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { keyProxyUsed = true }))

	h.ServeHTTP(httptest.NewRecorder(), sameOriginRequest(http.MethodPost, "/proxy/awsgw/", "Action=DescribeVpcs", ""))

	assert.True(t, keyProxyUsed)
	assert.Empty(t, *sent)
}

// The key path has no session and keeps the unnamed volume listing.
func TestHostedProxy_NoCookieKeepsVolumeListing(t *testing.T) {
	b, _, sent := testBroker(t)
	keyProxyUsed := false
	h := b.proxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { keyProxyUsed = true }))
	r := sameOriginRequest(http.MethodPost, "/proxy/awsgw/", "Action=DescribeVolumes&Version=2016-11-15", "")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")

	h.ServeHTTP(httptest.NewRecorder(), r)

	assert.True(t, keyProxyUsed)
	assert.Empty(t, *sent)
}

// A hosted volume read must name at least one volume at VolumeId.n. Other
// options pass on to the gateway with the IDs. A shape that the decoder does
// not read as explicit IDs could reach the account-wide listing and is refused.
func TestHostedProxy_VolumeReadsNeedExplicitIDs(t *testing.T) {
	const id = "vol-0123456789abcdef0"
	admitted := map[string]string{
		"one ID":              "&VolumeId.1=" + id,
		"several IDs":         "&VolumeId.1=" + id + "&VolumeId.2=vol-11111111",
		"filter with an ID":   "&VolumeId.1=" + id + "&Filter.1.Name=status&Filter.1.Value.1=available",
		"limit with an ID":    "&VolumeId.1=" + id + "&MaxResults=5",
		"dry run with an ID":  "&VolumeId.1=" + id + "&DryRun=true",
		"gap after the first": "&VolumeId.1=" + id + "&VolumeId.3=vol-11111111",
	}
	for name, extra := range admitted {
		t.Run("admitted/"+name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			body := "Action=DescribeVolumes&Version=2016-11-15" + extra
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, hostedQuery(body, sid))

			require.Equal(t, http.StatusOK, rec.Code)
			require.Len(t, *sent, 1)
			got, err := io.ReadAll((*sent)[0].Body)
			require.NoError(t, err)
			assert.Equal(t, body, string(got))
		})
	}
	refused := map[string]string{
		"no ID":                "",
		"limit alone":          "&MaxResults=5",
		"limit and page token": "&MaxResults=5&NextToken=t",
		"filter alone":         "&Filter.1.Name=status&Filter.1.Value.1=available",
		"dry run alone":        "&DryRun=true",
		"plural spelling":      "&VolumeIds.1=" + id,
		"member spelling":      "&VolumeId.member.1=" + id,
		"list name spelling":   "&VolumeId.VolumeId.1=" + id,
		"plural beside an ID":  "&VolumeId.1=" + id + "&VolumeIds.1=vol-11111111",
		"lower case spelling":  "&volumeId.1=" + id,
		"bare key":             "&VolumeId=" + id,
		"bare empty list":      "&VolumeId=",
		"empty value":          "&VolumeId.1=",
		"blank value":          "&VolumeId.1=%20",
		"one empty of two":     "&VolumeId.1=" + id + "&VolumeId.2=",
		"zero index":           "&VolumeId.0=" + id,
		"leading zero index":   "&VolumeId.01=" + id,
		"signed index":         "&VolumeId.%2B1=" + id,
		"negative index":       "&VolumeId.-1=" + id,
		"empty index":          "&VolumeId.=" + id,
		"letter index":         "&VolumeId.a=" + id,
		"nested index":         "&VolumeId.1.x=" + id,
		"gap before the first": "&VolumeId.2=" + id,
		"repeated index":       "&VolumeId.1=" + id + "&VolumeId.1=vol-11111111",
		"index past the limit": "&VolumeId.1025=" + id,
	}
	for name, extra := range refused {
		t.Run("refused/"+name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, hostedQuery("Action=DescribeVolumes&Version=2016-11-15"+extra, sid))

			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Empty(t, *sent)
		})
	}
}

func TestHostedSignout_DeletesSessionAndExpiresCookie(t *testing.T) {
	b, sid, _ := testBroker(t)
	rec := httptest.NewRecorder()
	b.signout(rec, sameOriginRequest(http.MethodPost, "/auth/signout", "", sid))

	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.NotContains(t, b.sessions, sid)
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, hostedSessionCookie, cookies[0].Name)
	assert.Empty(t, cookies[0].Value)
	assert.Negative(t, cookies[0].MaxAge)
	assert.True(t, cookies[0].Secure)
	assert.True(t, cookies[0].HttpOnly)

	// The old cookie value no longer reads identity or reaches the gateway.
	rec = httptest.NewRecorder()
	b.session(rec, sameOriginRequest(http.MethodGet, "/auth/session", "", sid))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	rec = httptest.NewRecorder()
	b.proxy(http.NotFoundHandler()).ServeHTTP(rec, hostedQuery("Action=DescribeRegions&Version=2016-11-15", sid))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

// Without a cookie the route still expires one, so a key sign-in can rely on it.
func TestHostedSignout_WithoutSessionSucceeds(t *testing.T) {
	b, _, _ := testBroker(t)
	rec := httptest.NewRecorder()
	b.signout(rec, sameOriginRequest(http.MethodPost, "/auth/signout", "", ""))

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Len(t, b.sessions, 1)
}

func TestHostedSignout_RefusesOtherOrigins(t *testing.T) {
	cases := map[string]func(*http.Request){
		"foreign origin":   func(r *http.Request) { r.Header.Set("Origin", "https://evil.example.test") },
		"no origin":        func(r *http.Request) { r.Header.Del("Origin") },
		"cross-site fetch": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b, sid, _ := testBroker(t)
			r := sameOriginRequest(http.MethodPost, "/auth/signout", "", sid)
			mutate(r)
			rec := httptest.NewRecorder()
			b.signout(rec, r)

			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, b.sessions, sid)
			assert.Empty(t, rec.Result().Cookies())
		})
	}
}

func TestHostedSignout_IsPostOnly(t *testing.T) {
	b, sid, _ := testBroker(t)
	mux := http.NewServeMux()
	b.register(mux, http.NotFoundHandler())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, sameOriginRequest(http.MethodGet, "/auth/signout", "", sid))

	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Contains(t, b.sessions, sid)
}

// Only a console with an active hosted profile advertises the SSO choice and
// serves the sign-out route; otherwise the SPA fallback answers it.
func TestHandler_AdvertisesHostedSignInOnlyWithProfile(t *testing.T) {
	contentFS, err := fs.Sub(distFS, "frontend/dist")
	require.NoError(t, err)
	b, sid, _ := testBroker(t)
	for _, tc := range []struct {
		name    string
		hosted  *hostedBroker
		config  string
		signout bool
	}{
		{"profile off", nil, `{"region":"us-west-1","ochreEnabled":false,"migrationEnabled":false}`, false},
		{"profile on", b, `{"region":"us-west-1","ochreEnabled":false,"migrationEnabled":false,"hostedSignIn":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{Config: &Config{Region: "us-west-1"}, hosted: tc.hosted}
			h := svc.newHandler(contentFS, filepath.Join(t.TempDir(), "ca.pem"), http.DefaultTransport)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
			assert.JSONEq(t, tc.config, rec.Body.String())

			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, sameOriginRequest(http.MethodPost, "/auth/signout", "", sid))
			assert.Equal(t, tc.signout, rec.Code == http.StatusNoContent)
			assert.Equal(t, tc.signout, rec.Header().Get("Set-Cookie") != "")
		})
	}
}

// hostedQuery is a console Query request on the hosted session.
func hostedQuery(body, sid string) *http.Request {
	r := sameOriginRequest(http.MethodPost, "/proxy/awsgw/", body, sid)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	return r
}

// hostedJSON is a console JSON request with its target.
func hostedJSON(target, body, sid string) *http.Request {
	r := sameOriginRequest(http.MethodPost, "/proxy/awsgw/", body, sid)
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Target", target)
	return r
}

// eksPrincipal is an access entry ID as the SDK escapes it in a path.
var eksPrincipal = url.PathEscape("arn:aws:iam::000000000001:role/node")

func TestHostedProxy_SignsTheClassifiedOperation(t *testing.T) {
	cases := []struct {
		name, scope, action string
		req                 func(sid string) *http.Request
		path, query         string
	}{
		{"ec2 query", "ap-southeast-2/ec2", "DescribeRegions", func(sid string) *http.Request {
			return hostedQuery("Action=DescribeRegions&Version=2016-11-15", sid)
		}, "/", ""},
		{"iam write", "ap-southeast-2/iam", "CreateUser", func(sid string) *http.Request {
			return hostedQuery("Action=CreateUser&UserName=u&Version=2010-05-08", sid)
		}, "/", ""},
		{"iam point read", "ap-southeast-2/iam", "GetUser", func(sid string) *http.Request {
			return hostedQuery("Action=GetUser&UserName=u&Version=2010-05-08", sid)
		}, "/", ""},
		{"iam role point read", "ap-southeast-2/iam", "GetRole", func(sid string) *http.Request {
			return hostedQuery("Action=GetRole&RoleName=r&Version=2010-05-08", sid)
		}, "/", ""},
		{"iam profile point read", "ap-southeast-2/iam", "GetInstanceProfile", func(sid string) *http.Request {
			return hostedQuery("Action=GetInstanceProfile&InstanceProfileName=p&Version=2010-05-08", sid)
		}, "/", ""},
		{"one named volume", "ap-southeast-2/ec2", "DescribeVolumes", func(sid string) *http.Request {
			return hostedQuery("Action=DescribeVolumes&Version=2016-11-15&VolumeId.1=vol-0123456789abcdef0", sid)
		}, "/", ""},
		{"several named volumes", "ap-southeast-2/ec2", "DescribeVolumes", func(sid string) *http.Request {
			return hostedQuery("Action=DescribeVolumes&Version=2016-11-15&VolumeId.1=vol-0123456789abcdef0"+
				"&VolumeId.2=vol-11111111&VolumeId.3=vol-0123456789abcdef1", sid)
		}, "/", ""},
		{"elbv2", "ap-southeast-2/elasticloadbalancing", "DescribeLoadBalancers", func(sid string) *http.Request {
			return hostedQuery("Action=DescribeLoadBalancers&Version=2015-12-01", sid)
		}, "/", ""},
		{"rds", "ap-southeast-2/rds", "DescribeDBInstances", func(sid string) *http.Request {
			return hostedQuery("Action=DescribeDBInstances&DBInstanceIdentifier=db1&Version=2014-10-31", sid)
		}, "/", ""},
		{"sts identity", "ap-southeast-2/sts", "GetCallerIdentity", func(sid string) *http.Request {
			return hostedQuery("Action=GetCallerIdentity&Version=2011-06-15", sid)
		}, "/", ""},
		{"operator read", "ap-southeast-2/spinifex", "GetStorageStatus", func(sid string) *http.Request {
			return hostedQuery("Action=GetStorageStatus", sid)
		}, "/", ""},
		{"acm json", "ap-southeast-2/acm", "ListCertificates", func(sid string) *http.Request {
			return hostedJSON("CertificateManager.ListCertificates", "{}", sid)
		}, "/", ""},
		{"ecs custom action", "ap-southeast-2/ecs", "ProvisionCapacity", func(sid string) *http.Request {
			return hostedJSON("AmazonEC2ContainerServiceV20141113.ProvisionCapacity", "{}", sid)
		}, "/", ""},
		{"eks escaped path", "ap-southeast-2/eks", "DescribeAccessEntry", func(sid string) *http.Request {
			return sameOriginRequest(http.MethodGet, "/proxy/awsgw/clusters/c1/access-entries/"+eksPrincipal, "", sid)
		}, "/clusters/c1/access-entries/" + eksPrincipal, ""},
		{"eks query", "ap-southeast-2/eks", "ListClusters", func(sid string) *http.Request {
			return sameOriginRequest(http.MethodGet, "/proxy/awsgw/clusters?maxResults=10", "", sid)
		}, "/clusters", "maxResults=10"},
		{"route53 global", "us-east-1/route53", "ListHostedZones", func(sid string) *http.Request {
			return sameOriginRequest(http.MethodGet, "/proxy/awsgw/2013-04-01/hostedzone", "", sid)
		}, "/2013-04-01/hostedzone", ""},
		{"admin branding", "ap-southeast-2/spinifex", "PutConsoleBranding", func(sid string) *http.Request {
			r := sameOriginRequest(http.MethodPost, "/proxy/awsgw/admin/PutConsoleBranding", `{"productName":"Lab"}`, sid)
			r.Header.Set("Content-Type", "application/json")
			return r
		}, "/admin/PutConsoleBranding", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			r := c.req(sid)
			want, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			r = c.req(sid)
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Len(t, *sent, 1)
			out := (*sent)[0]
			assert.Contains(t, out.Header.Get("Authorization"), "Credential=ASIAHOSTEDSESSION001/")
			assert.Contains(t, out.Header.Get("Authorization"), "/"+c.scope+"/aws4_request")
			assert.Equal(t, r.Method, out.Method)
			assert.Equal(t, "gateway.example.test:9999", out.URL.Host)
			assert.Equal(t, c.path, out.URL.EscapedPath(), "the escaped path is unchanged")
			assert.Equal(t, c.query, out.URL.RawQuery, "the query is unchanged")
			got, err := io.ReadAll(out.Body)
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got), "the decoded body is unchanged")
			assert.Equal(t, r.Header.Get("X-Amz-Target"), out.Header.Get("X-Amz-Target"))
			assert.Equal(t, r.Header.Get("Content-Type"), out.Header.Get("Content-Type"))
			assert.Empty(t, out.Header.Get("Cookie"), "the session cookie stays in the console")
			assert.Empty(t, out.Header.Get("Origin"))
			events := b.cfg.Events()
			require.NotEmpty(t, events)
			assert.Equal(t, c.action, events[len(events)-1].Action)
		})
	}
}

// The service is named by the request shape alone. A service header from the
// browser selects nothing and never reaches the gateway.
func TestHostedProxy_BrowserServiceHeaderSelectsNothing(t *testing.T) {
	b, sid, sent := testBroker(t)
	r := hostedQuery("Action=GetRole&RoleName=r&Version=2010-05-08", sid)
	r.Header.Set("X-Spx-Service", "ec2")
	rec := httptest.NewRecorder()
	b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0].Header.Get("Authorization"), "/ap-southeast-2/iam/aws4_request")
	assert.Empty(t, (*sent)[0].Header.Values("X-Spx-Service"))
}

func TestHostedProxy_RefusesRequestsOutsideTheTable(t *testing.T) {
	query := func(body string) func(string) *http.Request {
		return func(sid string) *http.Request { return hostedQuery(body, sid) }
	}
	rest := func(method, path string) func(string) *http.Request {
		return func(sid string) *http.Request { return sameOriginRequest(method, path, "", sid) }
	}
	cases := map[string]struct {
		req  func(string) *http.Request
		want int
	}{
		"CLI-only operator action":     {query("Action=EnableSQS"), http.StatusForbidden},
		"ochre action with Ochre off":  {query("Action=ListModelAccess"), http.StatusForbidden},
		"unlisted ec2 action":          {query("Action=ImportImage&Version=2016-11-15"), http.StatusForbidden},
		"iam action on ec2 version":    {query("Action=GetRole&RoleName=r&Version=2016-11-15"), http.StatusForbidden},
		"unknown version":              {query("Action=GetRole&RoleName=r&Version=2099-01-01"), http.StatusForbidden},
		"two versions":                 {query("Action=GetRole&RoleName=r&Version=2010-05-08&Version=2016-11-15"), http.StatusForbidden},
		"two actions":                  {query("Action=GetRole&RoleName=r&Action=DeleteUser&Version=2010-05-08"), http.StatusForbidden},
		"no action":                    {query("Version=2010-05-08"), http.StatusForbidden},
		"user-only session token":      {query("Action=GetSessionToken&Version=2011-06-15"), http.StatusForbidden},
		"network test history":         {query("Action=DescribeNetworkTests"), http.StatusForbidden},
		"user listing":                 {query("Action=ListUsers&Version=2010-05-08"), http.StatusForbidden},
		"user listing with a limit":    {query("Action=ListUsers&MaxItems=1&Version=2010-05-08"), http.StatusForbidden},
		"role listing":                 {query("Action=ListRoles&Version=2010-05-08"), http.StatusForbidden},
		"role listing with a limit":    {query("Action=ListRoles&MaxItems=1&Version=2010-05-08"), http.StatusForbidden},
		"group listing":                {query("Action=ListGroups&Version=2010-05-08"), http.StatusForbidden},
		"group listing with a limit":   {query("Action=ListGroups&MaxItems=1&Version=2010-05-08"), http.StatusForbidden},
		"policy listing":               {query("Action=ListPolicies&Version=2010-05-08"), http.StatusForbidden},
		"policy listing with a limit":  {query("Action=ListPolicies&MaxItems=1&Scope=Local&Version=2010-05-08"), http.StatusForbidden},
		"group read":                   {query("Action=GetGroup&GroupName=g&Version=2010-05-08"), http.StatusForbidden},
		"group read with a limit":      {query("Action=GetGroup&GroupName=g&MaxItems=1&Version=2010-05-08"), http.StatusForbidden},
		"group delete":                 {query("Action=DeleteGroup&GroupName=g&Version=2010-05-08"), http.StatusForbidden},
		"policy read":                  {query("Action=GetPolicy&PolicyArn=arn%3Aaws%3Aiam%3A%3A000000000001%3Apolicy%2Fp&Version=2010-05-08"), http.StatusForbidden},
		"policy delete":                {query("Action=DeletePolicy&PolicyArn=arn%3Aaws%3Aiam%3A%3A000000000001%3Apolicy%2Fp&Version=2010-05-08"), http.StatusForbidden},
		"profile listing":              {query("Action=ListInstanceProfiles&Version=2010-05-08"), http.StatusForbidden},
		"profile listing with a limit": {query("Action=ListInstanceProfiles&MaxItems=1&Version=2010-05-08"), http.StatusForbidden},
		"profiles for a role":          {query("Action=ListInstanceProfilesForRole&RoleName=r&Version=2010-05-08"), http.StatusForbidden},
		"profiles for a role with a limit": {query("Action=ListInstanceProfilesForRole&RoleName=r&MaxItems=1&Version=2010-05-08"),
			http.StatusForbidden},
		"role delete":                {query("Action=DeleteRole&RoleName=r&Version=2010-05-08"), http.StatusForbidden},
		"unnamed instance read":      {query("Action=DescribeDBInstances&Version=2014-10-31"), http.StatusForbidden},
		"instance read with a limit": {query("Action=DescribeDBInstances&MaxRecords=20&Version=2014-10-31"), http.StatusForbidden},
		"empty instance identifier":  {query("Action=DescribeDBInstances&DBInstanceIdentifier=&Version=2014-10-31"), http.StatusForbidden},
		"two instance identifiers": {query("Action=DescribeDBInstances&DBInstanceIdentifier=a&DBInstanceIdentifier=b&Version=2014-10-31"),
			http.StatusForbidden},
		"network test empty ID": {query("Action=DescribeNetworkTests&TestId="), http.StatusForbidden},
		"network test two IDs":  {query("Action=DescribeNetworkTests&TestId=a&TestId=b"), http.StatusForbidden},
		"action in lower case":  {query("Action=getnodes"), http.StatusForbidden},
		"query string on a query call": {func(sid string) *http.Request {
			r := hostedQuery("Action=GetRole&RoleName=r&Version=2010-05-08", sid)
			r.URL.RawQuery = "Action=DeleteUser"
			return r
		}, http.StatusForbidden},
		"query body not a form": {func(sid string) *http.Request {
			return sameOriginRequest(http.MethodPost, "/proxy/awsgw/", "Action=GetRole&RoleName=r&Version=2010-05-08", sid)
		}, http.StatusForbidden},
		"unknown target": {func(sid string) *http.Request {
			return hostedJSON("CertificateManager.DeleteCertificate", "{}", sid)
		}, http.StatusForbidden},
		"two targets": {func(sid string) *http.Request {
			r := hostedJSON("CertificateManager.ListCertificates", "{}", sid)
			r.Header.Add("X-Amz-Target", "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories")
			return r
		}, http.StatusForbidden},
		"target on a REST path": {func(sid string) *http.Request {
			r := sameOriginRequest(http.MethodPost, "/proxy/awsgw/clusters", "{}", sid)
			r.Header.Set("X-Amz-Target", "CertificateManager.ListCertificates")
			return r
		}, http.StatusForbidden},
		"unknown REST path":           {rest(http.MethodGet, "/proxy/awsgw/clusters/c1/updates"), http.StatusForbidden},
		"REST verb outside the table": {rest(http.MethodPut, "/proxy/awsgw/clusters"), http.StatusForbidden},
		"HEAD on a GET route":         {rest(http.MethodHead, "/proxy/awsgw/clusters"), http.StatusForbidden},
		"dot segments":                {rest(http.MethodPost, "/proxy/awsgw/clusters/../admin/ListAccounts"), http.StatusForbidden},
		"trailing slash":              {rest(http.MethodGet, "/proxy/awsgw/clusters/"), http.StatusForbidden},
		"other admin method":          {rest(http.MethodPost, "/proxy/awsgw/admin/ListAccounts"), http.StatusForbidden},
		"presigned query":             {rest(http.MethodGet, "/proxy/awsgw/clusters?X-Amz-Signature=00"), http.StatusBadRequest},
		"aws-chunked body": {func(sid string) *http.Request {
			r := hostedQuery("Action=GetRole&RoleName=r&Version=2010-05-08", sid)
			r.Header.Set("Content-Encoding", "aws-chunked")
			return r
		}, http.StatusBadRequest},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, c.req(sid))

			assert.Equal(t, c.want, rec.Code)
			assert.Empty(t, *sent)
		})
	}
}

// The browser signing headers, cookie and hop-by-hop headers never reach the
// gateway; the modeled service headers do.
func TestHostedProxy_StripsBrowserHeaders(t *testing.T) {
	b, sid, sent := testBroker(t)
	r := hostedJSON("AmazonEC2ContainerRegistry_V20150921.DescribeRepositories", "{}", sid)
	r.Header.Set("X-Amz-Date", "20000101T000000Z")
	r.Header.Set("X-Amz-Content-Sha256", "browser")
	r.Header.Set("Connection", "X-Private")
	r.Header.Set("X-Private", "1")
	r.Header.Set("Proxy-Authorization", "Basic x")
	r.Header.Set("X-Amz-User-Agent", "aws-sdk-js")
	rec := httptest.NewRecorder()
	b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, *sent, 1)
	out := (*sent)[0].Header
	assert.Equal(t, "t", out.Get("X-Amz-Security-Token"), "the session token is the role's")
	assert.NotEqual(t, "20000101T000000Z", out.Get("X-Amz-Date"))
	assert.NotEqual(t, "browser", out.Get("X-Amz-Content-Sha256"))
	for _, h := range []string{"Cookie", "Connection", "X-Private", "Proxy-Authorization", "Sec-Fetch-Site"} {
		assert.Empty(t, out.Get(h), h)
	}
	assert.Equal(t, "aws-sdk-js", out.Get("X-Amz-User-Agent"))
}

// hostedS3 is a console S3 request on the hosted session.
func hostedS3(method, path string, body io.Reader, sid string) *http.Request {
	r := httptest.NewRequest(method, testOrigin+path, body)
	r.Header.Set("Origin", testOrigin)
	if sid != "" {
		r.AddCookie(&http.Cookie{Name: hostedSessionCookie, Value: sid})
	}
	return r
}

func TestHostedS3_SignsUnsignedPayloadAndStreams(t *testing.T) {
	b, sid, sent := testBroker(t)
	body := strings.Repeat("x", 4096)
	r := hostedS3(http.MethodPut, "/proxy/s3/bucket/dir/a%20b.txt?x-id=PutObject", strings.NewReader(body), sid)
	r.Header.Set("Content-Type", "text/plain")
	r.Header.Set("X-Amz-Meta-Owner", "lab")
	rec := httptest.NewRecorder()
	b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443").ServeHTTP(rec, r)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, *sent, 1)
	out := (*sent)[0]
	assert.Contains(t, out.Header.Get("Authorization"), "Credential=ASIAHOSTEDSESSION001/")
	assert.Contains(t, out.Header.Get("Authorization"), "/ap-southeast-2/s3/aws4_request")
	assert.Equal(t, "UNSIGNED-PAYLOAD", out.Header.Get("X-Amz-Content-Sha256"))
	assert.Equal(t, "t", out.Header.Get("X-Amz-Security-Token"))
	assert.Equal(t, "store.example.test:8443", out.URL.Host)
	assert.Equal(t, "/bucket/dir/a%20b.txt", out.URL.EscapedPath())
	assert.Equal(t, "x-id=PutObject", out.URL.RawQuery)
	assert.Equal(t, int64(len(body)), out.ContentLength)
	assert.Equal(t, "lab", out.Header.Get("X-Amz-Meta-Owner"))
	got, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(got), "the browser body streams to the store")
}

func TestHostedS3_RefusesOutsideTheConsoleOperations(t *testing.T) {
	cases := map[string]struct {
		method, path string
		header       map[string]string
		want         int
	}{
		"bucket listing":       {http.MethodGet, "/proxy/s3/", nil, http.StatusForbidden},
		"bucket policy":        {http.MethodGet, "/proxy/s3/bucket?policy", nil, http.StatusForbidden},
		"object ACL":           {http.MethodPut, "/proxy/s3/bucket/key?acl", nil, http.StatusForbidden},
		"list v1":              {http.MethodGet, "/proxy/s3/bucket", nil, http.StatusForbidden},
		"delimiter listing":    {http.MethodGet, "/proxy/s3/bucket?list-type=2&delimiter=%2F", nil, http.StatusForbidden},
		"delimiter with limit": {http.MethodGet, "/proxy/s3/bucket?list-type=2&prefix=a%2F&delimiter=%2F&max-keys=1", nil, http.StatusForbidden},
		"empty then delimiter": {http.MethodGet, "/proxy/s3/bucket?list-type=2&delimiter=&delimiter=%2F", nil, http.StatusForbidden},
		"delimiter then empty": {http.MethodGet, "/proxy/s3/bucket?list-type=2&delimiter=%2F&delimiter=", nil, http.StatusForbidden},
		"aws-chunked upload":   {http.MethodPut, "/proxy/s3/bucket/key", map[string]string{"Content-Encoding": "aws-chunked"}, http.StatusBadRequest},
		"streaming signature":  {http.MethodPut, "/proxy/s3/bucket/key", map[string]string{"X-Amz-Content-Sha256": "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"}, http.StatusBadRequest},
		"trailer checksum":     {http.MethodPut, "/proxy/s3/bucket/key", map[string]string{"X-Amz-Trailer": "x-amz-checksum-crc32"}, http.StatusBadRequest},
		"presigned URL":        {http.MethodGet, "/proxy/s3/bucket/key?X-Amz-Signature=00", nil, http.StatusBadRequest},
		"foreign origin":       {http.MethodGet, "/proxy/s3/bucket/key", map[string]string{"Origin": "https://evil.example.test"}, http.StatusForbidden},
		"multipart initiation": {http.MethodPost, "/proxy/s3/bucket/key?uploads", nil, http.StatusForbidden},
		"multipart part write": {http.MethodPut, "/proxy/s3/bucket/key?partNumber=1&uploadId=u", nil, http.StatusForbidden},
		"multipart completion": {http.MethodPost, "/proxy/s3/bucket/key?uploadId=u", nil, http.StatusForbidden},
		"multipart abort":      {http.MethodDelete, "/proxy/s3/bucket/key?uploadId=u", nil, http.StatusForbidden},
		"object copy":          {http.MethodPut, "/proxy/s3/bucket/key", map[string]string{"X-Amz-Copy-Source": "/bucket/other"}, http.StatusForbidden},
		"part copy": {http.MethodPut, "/proxy/s3/bucket/key?partNumber=1&uploadId=u",
			map[string]string{"X-Amz-Copy-Source": "/bucket/other", "X-Amz-Copy-Source-Range": "bytes=0-9"}, http.StatusForbidden},
		"copy source range only": {http.MethodPut, "/proxy/s3/bucket/key", map[string]string{"X-Amz-Copy-Source-Range": "bytes=0-9"}, http.StatusForbidden},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			r := hostedS3(c.method, c.path, http.NoBody, sid)
			for k, v := range c.header {
				r.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443").ServeHTTP(rec, r)

			assert.Equal(t, c.want, rec.Code)
			assert.Empty(t, *sent)
		})
	}
}

// A listing with no delimiter value is admitted and reaches the store unchanged.
func TestHostedS3_ListingWithoutDelimiterIsSigned(t *testing.T) {
	for _, q := range []string{"list-type=2&prefix=a%2F&max-keys=10", "list-type=2&delimiter="} {
		t.Run(q, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			rec := httptest.NewRecorder()
			b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443").ServeHTTP(rec,
				hostedS3(http.MethodGet, "/proxy/s3/bucket?"+q, http.NoBody, sid))

			require.Equal(t, http.StatusOK, rec.Code)
			require.Len(t, *sent, 1)
			assert.Contains(t, (*sent)[0].Header.Get("Authorization"), "/ap-southeast-2/s3/aws4_request")
			want, err := url.ParseQuery(q)
			require.NoError(t, err)
			assert.Equal(t, want, (*sent)[0].URL.Query())
		})
	}
}

// The key path has no session and keeps delimiter listings.
func TestHostedS3_NoCookieKeepsDelimiterListing(t *testing.T) {
	b, _, sent := testBroker(t)
	keyProxyUsed := false
	h := b.s3Proxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { keyProxyUsed = true }), "store.example.test:8443")
	h.ServeHTTP(httptest.NewRecorder(), hostedS3(http.MethodGet, "/proxy/s3/bucket?list-type=2&delimiter=%2F", http.NoBody, ""))
	assert.True(t, keyProxyUsed)
	assert.Empty(t, *sent)
}

func TestHostedS3_NoCookieKeepsKeyPath(t *testing.T) {
	b, _, sent := testBroker(t)
	keyProxyUsed := false
	h := b.s3Proxy(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { keyProxyUsed = true }), "store.example.test:8443")
	h.ServeHTTP(httptest.NewRecorder(), hostedS3(http.MethodGet, "/proxy/s3/", http.NoBody, ""))

	assert.True(t, keyProxyUsed)
	assert.Empty(t, *sent)
}

// The table names every console operation once; a repeated route is refused.
func TestHostedTable_RefusesConflictingSelectors(t *testing.T) {
	_, err := newHostedTable()
	require.NoError(t, err)

	mux := http.NewServeMux()
	require.NoError(t, registerRoute(mux, "GET /clusters/{name}"))
	assert.Error(t, registerRoute(mux, "GET /clusters/{clusterName}"), "two patterns for one route")
}

// flushRecorder counts flushes and the body written before each one.
type flushRecorder struct {
	*httptest.ResponseRecorder

	flushed []string
}

func (f *flushRecorder) Flush() {
	f.flushed = append(f.flushed, f.Body.String())
	f.ResponseRecorder.Flush()
}

func TestHostedProxy_StreamsMetricsEvents(t *testing.T) {
	b, sid, _ := testBroker(t)
	events, send := io.Pipe()
	b.transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no")
		h.Set("Set-Cookie", "upstream=1")
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: events}, nil
	})
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.proxy(http.NotFoundHandler()).ServeHTTP(rec, hostedQuery("Action=GetNodeMetrics&NodeId=n1", sid))
	}()
	first := "id: 1\nevent: sample\ndata: {}\n\n"
	_, err := send.Write([]byte(first))
	require.NoError(t, err)
	_, err = send.Write([]byte("id: 2\nevent: sample\ndata: {}\n\n"))
	require.NoError(t, err)
	require.NoError(t, send.Close())
	<-done

	require.GreaterOrEqual(t, len(rec.flushed), 2)
	assert.Equal(t, first, rec.flushed[0], "the first event is flushed before the second arrives")
	assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no", rec.Header().Get("X-Accel-Buffering"))
	assert.Empty(t, rec.Header().Get("Set-Cookie"))
}

// plainWriter is a ResponseWriter with no Flush support.
type plainWriter struct {
	header http.Header
	status int
	body   strings.Builder
}

func (p *plainWriter) Header() http.Header         { return p.header }
func (p *plainWriter) WriteHeader(status int)      { p.status = status }
func (p *plainWriter) Write(b []byte) (int, error) { return p.body.Write(b) }

func TestHostedProxy_OrdinaryReplyNeedsNoFlush(t *testing.T) {
	b, sid, _ := testBroker(t)
	chunks := []string{`{"tests":[`, `{"testId":"nt-1",`, `"status":"complete"}]}`}
	b.transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		h.Set("Cache-Control", "max-age=60")
		readers := make([]io.Reader, 0, len(chunks))
		for _, c := range chunks {
			readers = append(readers, strings.NewReader(c))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(io.MultiReader(readers...))}, nil
	})
	w := &plainWriter{header: http.Header{}}
	b.proxy(http.NotFoundHandler()).ServeHTTP(w, hostedQuery("Action=DescribeNetworkTests&TestId=nt-1", sid))

	assert.Equal(t, http.StatusOK, w.status)
	assert.Equal(t, strings.Join(chunks, ""), w.body.String(), "every chunk arrives without a flush")
	assert.Equal(t, "application/json", w.header.Get("Content-Type"))
	assert.Equal(t, "no-store", w.header.Get("Cache-Control"), "a hosted reply is never cached")
}

func TestHostedProxy_MetricsStreamFollowsTheBrowser(t *testing.T) {
	b, sid, _ := testBroker(t)
	upstream := make(chan context.Context, 1)
	b.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstream <- r.Context()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	req := hostedQuery("Action=GetNodeMetrics&NodeId=n1", sid).WithContext(ctx)
	b.proxy(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), req)

	got := <-upstream
	require.NoError(t, got.Err())
	cancel()
	assert.ErrorIs(t, got.Err(), context.Canceled, "leaving the browser request cancels the gateway request")
}

func TestHostedProxy_BodyLimitIsExact(t *testing.T) {
	at := "Action=DescribeRegions&Version=2016-11-15&Pad="
	at += strings.Repeat("a", hostedBodyLimit-len(at))
	for name, c := range map[string]struct {
		body, service string
		want          int
	}{
		"at the limit":   {at, "ec2", http.StatusOK},
		"one byte over":  {at + "a", "ec2", http.StatusRequestEntityTooLarge},
		"far over (iam)": {"Action=CreateUser&UserName=u&Pad=" + strings.Repeat("a", 2*hostedBodyLimit), "iam", http.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, hostedQuery(c.body, sid))

			assert.Equal(t, c.want, rec.Code)
			if c.want == http.StatusOK {
				assert.Len(t, *sent, 1)
			} else {
				assert.Empty(t, *sent, "an oversized body is never forwarded, even in part")
			}
		})
	}
}

func TestHostedProxy_IAMRefusesStaleOrCrossOriginRequests(t *testing.T) {
	cases := map[string]struct {
		mutate func(*hostedBroker, *http.Request)
		want   int
	}{
		"foreign origin": {
			mutate: func(_ *hostedBroker, r *http.Request) { r.Header.Set("Origin", "https://evil.example.test") },
			want:   http.StatusForbidden,
		},
		"cross-site fetch": {
			mutate: func(_ *hostedBroker, r *http.Request) {
				r.Header.Del("Origin")
				r.Header.Set("Sec-Fetch-Site", "cross-site")
			},
			want: http.StatusForbidden,
		},
		"expired session": {
			mutate: func(b *hostedBroker, _ *http.Request) { b.sessions["sid"].expiry = time.Now().Add(-time.Second) },
			want:   http.StatusUnauthorized,
		},
		"unknown session": {
			mutate: func(_ *hostedBroker, r *http.Request) {
				r.Header.Del("Cookie")
				r.AddCookie(&http.Cookie{Name: hostedSessionCookie, Value: "other"})
			},
			want: http.StatusUnauthorized,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			r := hostedQuery("Action=CreateUser&UserName=u&Version=2010-05-08", sid)
			c.mutate(b, r)
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

			assert.Equal(t, c.want, rec.Code)
			assert.Empty(t, *sent)
		})
	}
}

// Every sample classifies back to its own operation, so the samples cover
// exactly the table the proxy enforces.
func TestHostedSamples_ClassifyToThemselves(t *testing.T) {
	table, err := newHostedTable()
	require.NoError(t, err)
	samples, err := HostedSamples()
	require.NoError(t, err)
	want := len(hostedRoutes) + len(hostedOperatorQuery)
	for _, actions := range hostedQueryActions {
		want += len(actions)
	}
	for _, spec := range hostedTargets {
		want += len(spec.actions)
	}
	require.Len(t, samples, want)
	for _, s := range samples {
		body, err := io.ReadAll(s.Request.Body)
		require.NoError(t, err)
		op, err := table.classify(s.Request.Method, s.Request.URL, s.Request.Header, body)
		require.NoError(t, err, "%s %s", s.Service, s.Action)
		assert.Equal(t, s.Service, op.Service, s.Action)
		assert.Equal(t, s.Action, op.Action, s.Service)
	}
}

// A service reply keeps the console policy headers, is never cached and runs
// sandboxed when opened as a page. The body bytes are unchanged.
func TestHostedProxy_ReplyKeepsConsolePolicy(t *testing.T) {
	const page = `<!doctype html><script>document.title="ran"</script>`
	cases := map[string]func(b *hostedBroker, sid string) (http.Handler, *http.Request){
		"s3 object": func(b *hostedBroker, sid string) (http.Handler, *http.Request) {
			return b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443"),
				hostedS3(http.MethodGet, "/proxy/s3/bucket/page.html", http.NoBody, sid)
		},
		"gateway reply": func(b *hostedBroker, sid string) (http.Handler, *http.Request) {
			return b.proxy(http.NotFoundHandler()), hostedQuery("Action=GetRole&RoleName=r&Version=2010-05-08", sid)
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			b, sid, _ := testBroker(t)
			b.transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				h := http.Header{}
				h.Set("Content-Type", "text/html")
				h.Set("Content-Security-Policy", "default-src *")
				h.Set("X-Content-Type-Options", "sniff")
				h.Set("Referrer-Policy", "unsafe-url")
				h.Set("X-Frame-Options", "ALLOWALL")
				h.Set("Cache-Control", "public, max-age=3600")
				h.Set("Expires", "Thu, 01 Jan 2099 00:00:00 GMT")
				h.Set("Set-Cookie", "x=1")
				h.Set("Access-Control-Allow-Origin", "*")
				h.Set("ETag", `"abc"`)
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(page))}, nil
			})
			handler, r := build(b, sid)
			rec := httptest.NewRecorder()
			securityHeadersMiddleware(handler).ServeHTTP(rec, r)

			require.Equal(t, http.StatusOK, rec.Code)
			got := rec.Header()
			assert.Equal(t, []string{csp, proxyContentPolicy}, got.Values("Content-Security-Policy"))
			assert.Equal(t, "nosniff", got.Get("X-Content-Type-Options"))
			assert.Equal(t, "strict-origin-when-cross-origin", got.Get("Referrer-Policy"))
			assert.Equal(t, "no-store", got.Get("Cache-Control"))
			for _, h := range []string{"Expires", "X-Frame-Options", "Set-Cookie", "Access-Control-Allow-Origin"} {
				assert.Empty(t, got.Values(h), h)
			}
			assert.Equal(t, `"abc"`, got.Get("ETag"), "service headers still pass")
			assert.Equal(t, "text/html", got.Get("Content-Type"))
			assert.Equal(t, page, rec.Body.String(), "the content bytes are unchanged")
		})
	}
}

// A successful object HEAD carries the stored Cache-Control for display only;
// the reply itself stays uncached, and no other reply carries it.
func TestHostedS3_HeadShowsStoredCacheControl(t *testing.T) {
	cases := []struct {
		name, method, stored string
		status               int
		want                 string
	}{
		{"head with a stored value", http.MethodHead, "max-age=60", http.StatusOK, "max-age=60"},
		{"head without a stored value", http.MethodHead, "", http.StatusOK, ""},
		{"failed head", http.MethodHead, "max-age=60", http.StatusNotFound, ""},
		{"object read", http.MethodGet, "max-age=60", http.StatusOK, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, sid, _ := testBroker(t)
			b.transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				h := http.Header{}
				if c.stored != "" {
					h.Set("Cache-Control", c.stored)
				}
				h.Set(objectCacheControlHeader, "forged")
				return &http.Response{StatusCode: c.status, Header: h, Body: http.NoBody}, nil
			})
			rec := httptest.NewRecorder()
			b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443").ServeHTTP(rec,
				hostedS3(c.method, "/proxy/s3/bucket/key", http.NoBody, sid))

			require.Equal(t, c.status, rec.Code)
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Equal(t, c.want, rec.Header().Get(objectCacheControlHeader))
		})
	}
}

// A selector that Connection names is dropped before the request is sent, so
// it cannot choose the operation either.
func TestHostedProxy_ConnectionNamedSelectorCannotClassify(t *testing.T) {
	b, sid, sent := testBroker(t)
	r := hostedJSON("AmazonEC2ContainerRegistry_V20150921.DescribeRepositories", "{}", sid)
	r.Header.Set("Connection", "X-Amz-Target")
	rec := httptest.NewRecorder()
	b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, *sent)
}

func TestHostedProxy_RefusesMalformedQuery(t *testing.T) {
	for _, path := range []string{
		"/proxy/awsgw/clusters?maxResults=10;x=1",
		"/proxy/awsgw/clusters?nextToken=%zz",
	} {
		t.Run(path, func(t *testing.T) {
			b, sid, sent := testBroker(t)
			r := sameOriginRequest(http.MethodGet, "/", "", sid)
			r.URL.Path, r.URL.RawPath = "/proxy/awsgw/clusters", ""
			r.URL.RawQuery = strings.SplitN(path, "?", 2)[1]
			rec := httptest.NewRecorder()
			b.proxy(http.NotFoundHandler()).ServeHTTP(rec, r)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Empty(t, *sent)
		})
	}
	b, sid, sent := testBroker(t)
	r := hostedS3(http.MethodGet, "/proxy/s3/bucket", http.NoBody, sid)
	r.URL.RawQuery = "list-type=2&prefix=%zz"
	rec := httptest.NewRecorder()
	b.s3Proxy(http.NotFoundHandler(), "store.example.test:8443").ServeHTTP(rec, r)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, *sent)
}

// Each sign-in asks STS for its own session name: a non-secret audit ID, so
// two sign-ins to the same role have different verified actors.
func TestHostedAssumeRole_FreshSessionNamePerSignIn(t *testing.T) {
	b, _, sent := testBroker(t)
	for range 2 {
		_, err := b.assumeRole(context.Background(), "token")
		require.Error(t, err, "the stub gateway returns no credentials")
	}
	require.Len(t, *sent, 2)
	var names []string
	for _, r := range *sent {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		form, err := url.ParseQuery(string(body))
		require.NoError(t, err)
		assert.Regexp(t, `^hosted-console-[0-9a-f]{16}$`, form.Get("RoleSessionName"))
		names = append(names, form.Get("RoleSessionName"))
	}
	assert.NotEqual(t, names[0], names[1])
}

// A deployed console keeps no request record unless a fixture turns it on.
func TestHostedEvents_OffByDefault(t *testing.T) {
	b, sid, _ := testBroker(t)
	b.cfg.RecordEvents = false
	b.proxy(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), hostedQuery("Action=DescribeRegions&Version=2016-11-15", sid))
	b.proxy(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), hostedQuery("Action=ImportImage&Version=2016-11-15", sid))

	assert.Empty(t, b.cfg.Events())
	assert.Empty(t, b.events)
}
