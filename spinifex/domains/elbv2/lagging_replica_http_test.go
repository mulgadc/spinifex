package elbv2_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit/gwtest"
	elbv2domain "github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	elbv2awsapi "github.com/mulgadc/spinifex/spinifex/domains/elbv2/awsapi"
	"github.com/stretchr/testify/require"
)

// queryELBv2 sends one Query-protocol request through the gateway's ELBv2
// registration (parse, authorize, dispatch) and returns the XML reply.
func queryELBv2(t *testing.T, deps elbv2awsapi.Deps, form url.Values) (string, error) {
	t.Helper()
	form.Set("Version", "2015-12-01")
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	gw := gwtest.AllowAll()
	// The backend of the test builds its ARNs for this region.
	gw.Region = "us-east-1"
	err := gw.Dispatch(elbv2awsapi.NewRegistration(deps), elbv2awsapi.ServiceName, w, req)
	return w.Body.String(), err
}

func xmlValue(t *testing.T, body, element string) string {
	t.Helper()
	m := regexp.MustCompile("<" + element + ">([^<]+)</" + element + ">").FindStringSubmatch(body)
	require.Len(t, m, 2, "no <%s> in %s", element, body)
	return m[1]
}

// The nightly failure through the AWS Query API of the gateway: CreateListener
// follows CreateLoadBalancer while the replica that answers a direct get has
// not applied the create.
func TestCreateListenerOverQueryAPI_LoadBalancerVisibleBehindLaggingReplica(t *testing.T) {
	nc, lag := elbv2domain.StartBackendBehindReplica(t)
	deps := elbv2awsapi.Deps{NATS: nc}

	body, err := queryELBv2(t, deps, url.Values{"Action": {"CreateTargetGroup"}, "Name": {"lag-tg"}})
	require.NoError(t, err)
	tgArn := xmlValue(t, body, "TargetGroupArn")
	body, err = queryELBv2(t, deps, url.Values{"Action": {"CreateLoadBalancer"}, "Name": {"lag-lb"}})
	require.NoError(t, err)
	lbArn := xmlValue(t, body, "LoadBalancerArn")

	lag(elbv2domain.KeyPrefixLB + lbArn[strings.LastIndex(lbArn, "/")+1:])
	body, err = queryELBv2(t, deps, url.Values{
		"Action":                                 {"CreateListener"},
		"LoadBalancerArn":                        {lbArn},
		"Protocol":                               {"HTTP"},
		"Port":                                   {"80"},
		"DefaultActions.member.1.Type":           {"forward"},
		"DefaultActions.member.1.TargetGroupArn": {tgArn},
	})
	require.NoError(t, err)
	require.Contains(t, xmlValue(t, body, "ListenerArn"), "listener/app/lag-lb/")
}
