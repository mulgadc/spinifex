package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/s3"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingListStore answers every listing with listErr, as predastore does when
// it cannot prove the expected bucket owner.
type refusingListStore struct {
	*objectstore.MemoryObjectStore

	listErr error
}

func (s *refusingListStore) ListObjectsV2(context.Context, *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	return nil, s.listErr
}

// backupReply sends payload on subject to handler over the shared NATS server,
// as the operator CLI does, and decodes the error envelope of the reply.
func backupReply(t *testing.T, subject string, handler natsHandler, payload any) map[string]any {
	t.Helper()
	nc, err := nats.Connect(sharedNATSURL)
	require.NoError(t, err)
	defer nc.Close()

	sub, err := nc.Subscribe(subject, asMsgHandler(handler))
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	data, err := json.Marshal(payload)
	require.NoError(t, err)
	reply, err := nc.Request(subject, data, 5*time.Second)
	require.NoError(t, err)

	var envelope map[string]any
	require.NoError(t, json.Unmarshal(reply.Data, &envelope))
	return envelope
}

// The operator sees why a backup or restore was refused, not a bare code: the
// reason must survive the NATS reply, not only the daemon log.
func TestOchreBackup_OwnerRefusalReachesOperatorReply(t *testing.T) {
	t.Parallel()
	const account = "222222222222"

	cases := []struct {
		name        string
		listErr     error
		wantCode    string
		wantMessage []string
	}{
		{
			name:        "owner_is_another_account",
			listErr:     awserr.New("AccessDenied", "Access Denied", nil),
			wantCode:    awserrors.ErrorAccessDenied,
			wantMessage: []string{"ochre-vector-backups", "is not owned by account " + awsidentifiers.GlobalAccountID},
		},
		{
			name:        "owner_cannot_be_confirmed",
			listErr:     awserr.New("NoSuchBucket", "The specified bucket does not exist", nil),
			wantCode:    awserrors.ErrorServerInternal,
			wantMessage: []string{"cannot confirm the owner of backup bucket ochre-vector-backups", "NoSuchBucket"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &refusingListStore{MemoryObjectStore: objectstore.NewMemoryObjectStore(), listErr: tc.listErr}
			// The refusal comes before the appliance DSN is resolved, so no
			// appliance is needed.
			svc := ochrevector.NewBackupService((*ochrevector.Appliance)(nil), nil, store, ochrevector.ExecPgDumper{})

			replies := map[string]map[string]any{
				"backup": backupReply(t, "test.ochre.backup."+tc.name, handleNATSRequest("test-node", svc.Backup),
					ochrevector.BackupAccountRequest{AccountID: account}),
				"restore": backupReply(t, "test.ochre.restore."+tc.name, handleNATSRequest("test-node", svc.Restore),
					ochrevector.RestoreAccountRequest{AccountID: account, ObjectKey: account + "/" + account + "-x.sql.gz"}),
			}
			for op, envelope := range replies {
				assert.Equal(t, tc.wantCode, envelope["Code"], op)
				message, _ := envelope["Message"].(string)
				for _, want := range tc.wantMessage {
					assert.Contains(t, message, want, op)
				}
			}
		})
	}
}
