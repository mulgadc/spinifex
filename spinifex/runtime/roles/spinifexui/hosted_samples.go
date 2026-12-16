package spinifexui

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// HostedSample is one gateway request in the hosted proxy table, with the
// signing service and the action the gateway must resolve it to.
type HostedSample struct {
	Service, Action string
	Request         *http.Request
}

// hostedSampleSegment fills each path wildcard with an escaped ARN.
var hostedSampleSegment = regexp.MustCompile(`\{[^}]+\}`)

// HostedSamples returns one request per operation in the hosted proxy table,
// so that a test can check the table against the gateway registration.
func HostedSamples() ([]HostedSample, error) {
	var out []HostedSample
	var err error
	add := func(service, action, method, path string, body io.Reader, header ...string) {
		r, e := http.NewRequest(method, "https://gateway.invalid"+path, body)
		if e != nil {
			err = e
			return
		}
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		out = append(out, HostedSample{service, action, r})
	}
	form := func(service, action, version string) {
		v := url.Values{"Action": {action}}
		if version != "" {
			v.Set("Version", version)
		}
		switch action {
		case "DescribeNetworkTests":
			v.Set("TestId", "nt-sample")
		case "DescribeDBInstances":
			v.Set("DBInstanceIdentifier", "sample-db")
		case "DescribeVolumes":
			v.Set("VolumeId.1", "vol-0123456789abcdef0")
		}
		add(service, action, http.MethodPost, "/", strings.NewReader(v.Encode()),
			"Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	}
	versions := map[string]string{}
	for version, service := range hostedQueryVersions {
		versions[service] = version
	}
	for service, actions := range hostedQueryActions {
		for _, a := range actions {
			form(service, a, versions[service])
		}
	}
	for _, a := range hostedOperatorQuery {
		form("spinifex", a, "")
	}
	for prefix, spec := range hostedTargets {
		for _, a := range spec.actions {
			add(spec.service, a, http.MethodPost, "/", strings.NewReader("{}"),
				"Content-Type", "application/x-amz-json-1.1", "X-Amz-Target", prefix+"."+a)
		}
	}
	arn := url.PathEscape("arn:aws:iam::000000000000:role/sample")
	for _, route := range hostedRoutes {
		add(route.Op.Service, route.Op.Action, route.Method, hostedSampleSegment.ReplaceAllString(route.Pattern, arn), http.NoBody)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Service+"/"+out[i].Action < out[j].Service+"/"+out[j].Action
	})
	return out, err
}
