package spotinstance

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getErrKV answers err for every read of key and passes the rest through.
type getErrKV struct {
	jetstream.KeyValue

	key string
	err error
}

func (k *getErrKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if key == k.key {
		return nil, k.err
	}
	return k.KeyValue.Get(ctx, key)
}

// Describe reports a requested ID as not found only when the store says its
// record is absent; any other read failure is an internal error.
func TestDescribeSpotInstanceRequestsAnswersNotFoundOnlyForAnAbsentKey(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code string
	}{
		{"absent key", jetstream.ErrKeyNotFound, awserrors.ErrorInvalidSpotInstanceRequestIDNotFound},
		{"failed read", errors.New("injected read failure"), awserrors.ErrorServerInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := setupTestService(t)
			putSIRs(t, svc, makeSIR("sir-aaa", "i-aaa"))
			svc.activeKV = &getErrKV{KeyValue: svc.activeKV, key: kvstore.AccountKey(testAccountID, "sir-aaa"), err: tc.err}

			_, err := svc.DescribeSpotInstanceRequests(context.Background(), &ec2.DescribeSpotInstanceRequestsInput{
				SpotInstanceRequestIds: []*string{aws.String("sir-aaa")},
			}, testAccountID)
			require.Error(t, err)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, tc.code, code)
		})
	}
}
