package awsapi

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// describeBody builds a request with n references in field and the given include.
func describeBody(t *testing.T, field string, n int, include ...string) []byte {
	t.Helper()
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf("r%d", i)
	}
	body := map[string]any{"cluster": "prod", field: items}
	if len(include) > 0 {
		body["include"] = include
	}
	b, err := json.Marshal(body)
	require.NoError(t, err)
	return b
}

// The list checks answer before dispatch and before the include check, with
// AWS's messages. A list at the limit reaches dispatch, which fails on a nil nc.
func TestDescribeItemLimits(t *testing.T) {
	cases := []struct {
		name     string
		handler  describeHandler
		field    string
		limit    int
		emptyMsg string
		overMsg  string
	}{
		{"DescribeServices", DescribeServices, "services", 10, "Services cannot be empty", "service names can have at most 10 items."},
		{"DescribeTasks", DescribeTasks, "tasks", 100, "Tasks cannot be empty.", "taskIds can have at most 100 items."},
		{"DescribeClusters", DescribeClusters, "clusters", 100, "", "Clusters cannot have more than 100 elements"},
	}
	refusal := func(t *testing.T, h describeHandler, body []byte) (string, string) {
		t.Helper()
		_, err := h(context.Background(), nil, "123456789012", body, nil)
		code, msg, ok := awserrors.ResolveErrorDetail(err)
		require.True(t, ok, "err = %v", err)
		return code, msg
	}
	reaches := func(t *testing.T, h describeHandler, body []byte) {
		t.Helper()
		_, err := h(context.Background(), nil, "123456789012", body, nil)
		assert.ErrorIs(t, err, natsmsg.ErrClusterUnavailable)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, include := range [][]string{nil, {"BOGUS"}} {
				code, msg := refusal(t, tc.handler, describeBody(t, tc.field, tc.limit+1, include...))
				assert.Equal(t, awserrors.ErrorECSInvalidParameter, code)
				assert.Equal(t, tc.overMsg, msg, "include %v", include)
			}
			reaches(t, tc.handler, describeBody(t, tc.field, tc.limit))

			if tc.emptyMsg == "" {
				reaches(t, tc.handler, describeBody(t, tc.field, 0, "TAGS"))
				_, msg := refusal(t, tc.handler, describeBody(t, tc.field, 0, "BOGUS"))
				assert.Contains(t, msg, "include should be one of")
				return
			}
			for _, include := range [][]string{nil, {"BOGUS"}} {
				code, msg := refusal(t, tc.handler, describeBody(t, tc.field, 0, include...))
				assert.Equal(t, awserrors.ErrorECSInvalidParameter, code)
				assert.Equal(t, tc.emptyMsg, msg, "include %v", include)
			}
		})
	}
}
