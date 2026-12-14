package ebsmetadata_test

import (
	"errors"
	"fmt"
	"testing"

	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The AMI read reason survives a node's encoded reply and the gateway's
// wrapper. No other ServerInternal matches it.
func TestIsAMIReadError(t *testing.T) {
	_, message, ok := awserrors.ResolveErrorDetail(ebsmetadata.AMIReadError())
	require.True(t, ok)
	reply, err := awserrors.ValidateErrorPayload(awserrors.GenerateErrorPayloadWithMessage(awserrors.ErrorServerInternal, message))
	require.Error(t, err)
	decoded := awserrors.ResponseErrorToError(reply)

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "admission error", err: ebsmetadata.AMIReadError(), want: true},
		{name: "decoded node reply", err: fmt.Errorf("launch on node-1: %w", decoded), want: true},
		{name: "bare ServerInternal", err: errors.New(awserrors.ErrorServerInternal)},
		{name: "other ServerInternal message", err: awserrors.Errorf(awserrors.ErrorServerInternal, "The volume service did not answer.")},
		{name: "same message, other code", err: awserrors.Errorf(awserrors.ErrorServiceUnavailable, "%s", message)},
		{name: "uncoded", err: errors.New(message)},
		{name: "nil"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ebsmetadata.IsAMIReadError(tc.err))
		})
	}
}
