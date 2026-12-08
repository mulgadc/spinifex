package instance

import (
	"context"
	"encoding/json"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/idempotency"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shrinkPasswordDataTimeout replaces the NATS request timeout with a small
// value for the duration of the test, so the ErrTimeout path doesn't burn a
// real 5 seconds.
func shrinkPasswordDataTimeout(t *testing.T) {
	t.Helper()
	prev := getPasswordDataTimeout
	getPasswordDataTimeout = 20 * time.Millisecond
	t.Cleanup(func() { getPasswordDataTimeout = prev })
}

func TestValidateGetPasswordDataInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   *ec2.GetPasswordDataInput
		wantErr string
	}{
		{
			name:    "nil input",
			input:   nil,
			wantErr: awserrors.ErrorInvalidParameterValue,
		},
		{
			name:    "nil InstanceId",
			input:   &ec2.GetPasswordDataInput{},
			wantErr: awserrors.ErrorMissingParameter,
		},
		{
			name:    "empty string InstanceId",
			input:   &ec2.GetPasswordDataInput{InstanceId: aws.String("")},
			wantErr: awserrors.ErrorMissingParameter,
		},
		{
			name:  "valid input",
			input: &ec2.GetPasswordDataInput{InstanceId: aws.String("i-0123456789abcdef0")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateGetPasswordDataInput(tt.input)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}
}

func TestGetPasswordData_Success(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	instanceID := "i-0123456789abcdef0"
	wantPasswordData := "ZW5jcnlwdGVkLXBheWxvYWQ="

	var gotSubject string
	var gotAccountID string
	sub, err := nc.Subscribe("ec2."+instanceID+".GetPasswordData", func(msg *nats.Msg) {
		gotSubject = msg.Subject
		gotAccountID = msg.Header.Get(natsmsg.AccountIDHeader)

		var receivedInput ec2.GetPasswordDataInput
		require.NoError(t, json.Unmarshal(msg.Data, &receivedInput))
		assert.Equal(t, instanceID, *receivedInput.InstanceId)

		output := ec2.GetPasswordDataOutput{
			InstanceId:   aws.String(instanceID),
			PasswordData: aws.String(wantPasswordData),
			Timestamp:    aws.Time(time.Unix(1700000000, 0)),
		}
		data, marshalErr := json.Marshal(output)
		require.NoError(t, marshalErr)
		require.NoError(t, msg.Respond(data))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetPasswordDataInput{InstanceId: aws.String(instanceID)}
	output, err := GetPasswordData(context.Background(), input, nc, "123456789012")

	require.NoError(t, err)
	require.NotNil(t, output)
	assert.Equal(t, instanceID, *output.InstanceId)
	require.NotNil(t, output.PasswordData)
	assert.Equal(t, wantPasswordData, *output.PasswordData)
	assert.NotNil(t, output.Timestamp)

	assert.Equal(t, "ec2."+instanceID+".GetPasswordData", gotSubject)
	assert.Equal(t, "123456789012", gotAccountID)
}

func TestGetPasswordData_NoResponders(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	// No subscriber on the topic: an unknown/stopped/terminated instance.
	input := &ec2.GetPasswordDataInput{InstanceId: aws.String("i-nosubscriber")}
	output, err := GetPasswordData(context.Background(), input, nc, "123456789012")

	require.Error(t, err)
	assert.Nil(t, output)
	assert.EqualError(t, err, "The instance ID 'i-nosubscriber' does not exist: "+awserrors.ErrorInvalidInstanceIDNotFound)
}

func TestGetPasswordData_Timeout(t *testing.T) {
	shrinkPasswordDataTimeout(t)
	_, nc := startTestNATSServer(t)

	instanceID := "i-slow"

	// A live subscriber that never replies forces a real ErrTimeout rather
	// than the immediate ErrNoResponders a missing subscriber would give.
	sub, err := nc.Subscribe("ec2."+instanceID+".GetPasswordData", func(msg *nats.Msg) {})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetPasswordDataInput{InstanceId: aws.String(instanceID)}
	output, err := GetPasswordData(context.Background(), input, nc, "123456789012")

	require.Error(t, err)
	assert.Nil(t, output)
	assert.EqualError(t, err, awserrors.ErrorServerInternal, "a timeout says nothing about whether the instance exists")
}

func TestGetPasswordData_DaemonError(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	instanceID := "i-error"
	sub, err := nc.Subscribe("ec2."+instanceID+".GetPasswordData", func(msg *nats.Msg) {
		require.NoError(t, msg.Respond(awserrors.GenerateErrorPayload(awserrors.ErrorInvalidInstanceIDNotFound)))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetPasswordDataInput{InstanceId: aws.String(instanceID)}
	output, err := GetPasswordData(context.Background(), input, nc, "123456789012")

	require.Error(t, err)
	assert.Nil(t, output)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, err.Error())
}

func TestGetPasswordData_MalformedResponse(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	instanceID := "i-malformed"
	sub, err := nc.Subscribe("ec2."+instanceID+".GetPasswordData", func(msg *nats.Msg) {
		require.NoError(t, msg.Respond([]byte("not json")))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	input := &ec2.GetPasswordDataInput{InstanceId: aws.String(instanceID)}
	output, err := GetPasswordData(context.Background(), input, nc, "123456789012")

	require.Error(t, err)
	assert.Nil(t, output)
	assert.Contains(t, err.Error(), "failed to unmarshal response")
}

// TestDaemonErrorKeepsMessage asserts that both per-instance reads return the
// daemon's error message with its code, not the code's default text.
func TestDaemonErrorKeepsMessage(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	const msg = "instance i-msg is not a Windows instance"
	for _, action := range []string{"GetPasswordData", "GetConsoleOutput"} {
		sub, err := nc.Subscribe("ec2.i-msg."+action, func(m *nats.Msg) {
			require.NoError(t, m.Respond(awserrors.GenerateErrorPayloadWithMessage(awserrors.ErrorOperationNotPermitted, msg)))
		})
		require.NoError(t, err)
		defer sub.Unsubscribe()
	}

	_, pwErr := GetPasswordData(context.Background(), &ec2.GetPasswordDataInput{InstanceId: aws.String("i-msg")}, nc, "123456789012")
	_, coErr := GetConsoleOutput(context.Background(), &ec2.GetConsoleOutputInput{InstanceId: aws.String("i-msg")}, nc, "123456789012")

	for _, err := range []error{pwErr, coErr} {
		code, message, ok := awserrors.ResolveErrorDetail(err)
		require.True(t, ok, "error %v carries no AWS code", err)
		assert.Equal(t, awserrors.ErrorOperationNotPermitted, code)
		assert.Equal(t, msg, message)
	}
}

// TestGetPasswordData_ForwardsIdempotencyKey asserts the caller's retry token
// reaches the daemon as a request header.
func TestGetPasswordData_ForwardsIdempotencyKey(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)

	got := make(chan string, 1)
	sub, err := nc.Subscribe("ec2.i-key.GetPasswordData", func(m *nats.Msg) {
		got <- m.Header.Get(idempotency.KeyHeader)
		require.NoError(t, m.Respond([]byte(`{}`)))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	ctx := idempotency.WithKey(context.Background(), "retry-token-1")
	_, err = GetPasswordData(ctx, &ec2.GetPasswordDataInput{InstanceId: aws.String("i-key")}, nc, "123456789012")
	require.NoError(t, err)
	assert.Equal(t, "retry-token-1", <-got)
}

// TestGetConsoleOutput_StoppedInstanceAsksStoppedSubject asserts that with no
// node running the instance, the output comes from the stopped-instance
// subject, and that NotFound stays when nothing answers that either.
func TestGetConsoleOutput_StoppedInstanceAsksStoppedSubject(t *testing.T) {
	t.Parallel()
	_, nc := startTestNATSServer(t)
	input := &ec2.GetConsoleOutputInput{InstanceId: aws.String("i-stopped")}

	_, err := GetConsoleOutput(context.Background(), input, nc, "123456789012")
	code, _, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "error %v carries no AWS code", err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, code)

	sub, err := nc.Subscribe(StoppedConsoleOutputSubject, func(m *nats.Msg) {
		require.NoError(t, m.Respond([]byte(`{"InstanceId":"i-stopped","Output":"ZG9uZQ=="}`)))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()

	out, err := GetConsoleOutput(context.Background(), input, nc, "123456789012")
	require.NoError(t, err)
	assert.Equal(t, "ZG9uZQ==", aws.StringValue(out.Output))
}
