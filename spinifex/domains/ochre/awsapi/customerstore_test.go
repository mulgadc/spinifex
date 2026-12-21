package awsapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCustomerStore records the schema checks it is asked for and answers with err.
type fakeCustomerStore struct {
	err   error
	calls []rdsinstance.KnowledgeBaseSchemaRequest
	where []string
}

var _ KnowledgeBaseStore = (*fakeCustomerStore)(nil)

func (f *fakeCustomerStore) CheckKnowledgeBaseSchema(_ context.Context, accountID, db string, req rdsinstance.KnowledgeBaseSchemaRequest) error {
	f.calls = append(f.calls, req)
	f.where = append(f.where, accountID+"/"+db)
	return f.err
}

func createKBWith(t *testing.T, store KnowledgeBaseStore, body string) (*fakeBedrockAgentVectorService, error) {
	t.Helper()
	vector := &fakeBedrockAgentVectorService{}
	gw := newBedrockAgentRequestGateway(t, vector)
	gw.CustomerStore = store
	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", body)
	return vector, gw.BedrockAgent_Request(httptest.NewRecorder(), req)
}

func allowEveryStoreAction(context.Context, string, string, string, string) error { return nil }

func TestCreateKnowledgeBase_ChecksTheRolePolicyBeforeTheTable(t *testing.T) {
	denyExecute := func(_ context.Context, _, _, action, _ string) error {
		if action == ochrevector.ActionExecuteStatement {
			return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "denied")
		}
		return nil
	}
	for name, authorize := range map[string]ochrevector.Authorizer{"no rds-data:ExecuteStatement": denyExecute, "no authorizer": nil} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCustomerStore{}
			vector := &fakeBedrockAgentVectorService{}
			gw := newBedrockAgentRequestGateway(t, vector)
			gw.CustomerStore = store
			gw.StoreAuthorizer = authorize
			req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseBodyWithStorage(validRDSStorage()))

			err := gw.BedrockAgent_Request(httptest.NewRecorder(), req)

			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
			assert.Empty(t, store.calls, "the instance's agent is never asked")
			assert.Nil(t, vector.createIndexReq, "nothing is created")
		})
	}
}

func TestCreateKnowledgeBase_AuthorizesTheExecutionRoleOnTheInstance(t *testing.T) {
	var asked []string
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	gw.CustomerStore = &fakeCustomerStore{}
	gw.StoreAuthorizer = func(_ context.Context, accountID, roleArn, action, resource string) error {
		asked = append(asked, accountID+" "+roleArn+" "+action+" "+resource)
		return nil
	}
	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseBodyWithStorage(validRDSStorage()))

	require.NoError(t, gw.BedrockAgent_Request(httptest.NewRecorder(), req))

	instance := "arn:aws:rds:us-east-1:" + bedrockAgentTestAccount + ":db:kb-db"
	role := "arn:aws:iam::" + bedrockAgentTestAccount + ":role/kb-role"
	assert.Equal(t, []string{
		bedrockAgentTestAccount + " " + role + " rds:DescribeDBInstances " + instance,
		bedrockAgentTestAccount + " " + role + " rds-data:ExecuteStatement " + instance,
	}, asked)
}

func TestCreateKnowledgeBase_ChecksTheTableAsTheRoleNamedAfterTheExecutionRole(t *testing.T) {
	store := &fakeCustomerStore{}
	vector, err := createKBWith(t, store, createKnowledgeBaseBodyWithStorage(validRDSStorage()))
	require.NoError(t, err)
	require.NotNil(t, vector.createIndexReq)

	require.Len(t, store.calls, 1)
	assert.Equal(t, bedrockAgentTestAccount+"/kb-db", store.where[0], "the check goes to the named instance of the caller's account")
	assert.Equal(t, rdsinstance.KnowledgeBaseSchemaRequest{
		RoleName: "kb-role", Database: "kb", Schema: "public", Table: "chunks",
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: 1024,
	}, store.calls[0])
}

func TestCreateKnowledgeBase_RoleNameIsTheLastSegmentOfAPathedRoleARN(t *testing.T) {
	store := &fakeCustomerStore{}
	body := strings.Replace(createKnowledgeBaseBodyWithStorage(validRDSStorage()), "role/kb-role", "role/team/ai/kb-role", 1)
	_, err := createKBWith(t, store, body)
	require.NoError(t, err)
	require.Len(t, store.calls, 1)
	assert.Equal(t, "kb-role", store.calls[0].RoleName)
}

func TestCreateKnowledgeBase_MapsTheStoreOutcomeAndCreatesNothingOnARefusal(t *testing.T) {
	outage := errors.New("rds: the agent did not answer in time")
	for _, tc := range []struct {
		name       string
		err        error
		validation bool
		contains   string
	}{
		{"contract unsupported", rdsinstance.ErrKnowledgeBaseContractUnsupported, true, "current RDS image"},
		{"instance missing", errors.New(awserrors.ErrorDBInstanceNotFound), true, "kb-db"},
		{"role missing", fmt.Errorf("%w: kb-role", rdsinstance.ErrKBRoleMissing), true, "kb-role"},
		{"role refused", fmt.Errorf("%w: member of rds_superuser", rdsinstance.ErrKBRoleRefused), true, "rds_superuser"},
		{"database missing", fmt.Errorf("%w: kb", rdsinstance.ErrKBDatabaseMissing), true, "database"},
		{"table missing", fmt.Errorf("%w: chunks", rdsinstance.ErrKBTableMissing), true, "chunks"},
		{"column missing", fmt.Errorf("%w: embedding", rdsinstance.ErrKBColumnMissing), true, "embedding"},
		{"dimension mismatch", fmt.Errorf("%w: vector(768)", rdsinstance.ErrKBDimensionMismatch), true, "vector(768)"},
		{"type mismatch", fmt.Errorf("%w: metadata", rdsinstance.ErrKBTypeMismatch), true, "metadata"},
		{"agent outage", outage, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vector, err := createKBWith(t, &fakeCustomerStore{err: tc.err}, createKnowledgeBaseBodyWithStorage(validRDSStorage()))
			require.Error(t, err)
			assert.Nil(t, vector.createIndexReq, "a refused create must not create an index")
			if !tc.validation {
				assert.Equal(t, outage, err, "an outage is not a validation failure")
				return
			}
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
			assert.Contains(t, err.Error(), tc.contains)
		})
	}
}

// An unset store cannot check the table, so the create fails closed.
func TestCreateKnowledgeBase_NilStoreFailsClosed(t *testing.T) {
	vector, err := createKBWith(t, nil, createKnowledgeBaseBodyWithStorage(validRDSStorage()))
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Nil(t, vector.createIndexReq)
}

// A request the static validation refuses never reaches the store.
func TestCreateKnowledgeBase_AnInvalidStoreConfigurationNeverReachesTheStore(t *testing.T) {
	store := &fakeCustomerStore{}
	body := createKnowledgeBaseBodyWithStorage(`{"type": "OPENSEARCH_SERVERLESS"}`)
	vector, err := createKBWith(t, store, body)
	require.Error(t, err)
	assert.Empty(t, store.calls)
	assert.Nil(t, vector.createIndexReq)
}

func TestCreateKnowledgeBase_ARoleNameTooLongForADatabaseRoleIsAValidationFailure(t *testing.T) {
	store := &fakeCustomerStore{}
	body := strings.Replace(createKnowledgeBaseBodyWithStorage(validRDSStorage()), "role/kb-role", "role/"+strings.Repeat("r", 64), 1)
	vector, err := createKBWith(t, store, body)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
	assert.Empty(t, store.calls)
	assert.Nil(t, vector.createIndexReq)
}
