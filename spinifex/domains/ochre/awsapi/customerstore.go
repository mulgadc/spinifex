package awsapi

import (
	"context"
	"errors"

	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// KnowledgeBaseStore checks a customer's RDS table for a knowledge base. The
// RDS instance service implements it through the instance's guest agent.
type KnowledgeBaseStore interface {
	CheckKnowledgeBaseSchema(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsinstance.KnowledgeBaseSchemaRequest) error
}

var _ KnowledgeBaseStore = (*rdsinstance.Service)(nil)

type (
	storeContextKey      struct{}
	authorizerContextKey struct{}
)

// The route table's handlers share one signature, so the store and the role
// policy check travel with the request context to the one handler that needs them.
func withKnowledgeBaseStore(ctx context.Context, store KnowledgeBaseStore, authorize ochrevector.Authorizer) context.Context {
	ctx = context.WithValue(ctx, storeContextKey{}, store)
	return context.WithValue(ctx, authorizerContextKey{}, authorize)
}

func knowledgeBaseStoreFrom(ctx context.Context) KnowledgeBaseStore {
	store, _ := ctx.Value(storeContextKey{}).(KnowledgeBaseStore)
	return store
}

func storeAuthorizerFrom(ctx context.Context) ochrevector.Authorizer {
	authorize, _ := ctx.Value(authorizerContextKey{}).(ochrevector.Authorizer)
	return authorize
}

// The reasons the agent gives for a table the customer can fix.
var customerStoreReasons = []error{
	rdsinstance.ErrKBRoleMissing, rdsinstance.ErrKBRoleRefused, rdsinstance.ErrKBDatabaseMissing,
	rdsinstance.ErrKBTableMissing, rdsinstance.ErrKBColumnMissing, rdsinstance.ErrKBDimensionMismatch,
	rdsinstance.ErrKBTypeMismatch,
}

// checkCustomerStore first checks the execution role's policy for the instance,
// then has the instance's agent check the table as the database role named
// after the execution role. A refusal the customer can fix is a
// ValidationException; any other failure, such as a timeout, passes unchanged.
func checkCustomerStore(ctx context.Context, accountID, region string, store KnowledgeBaseStore, authorize ochrevector.Authorizer, roleArn string, target *customerStore, dimension int) error {
	if store == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	request := rdsinstance.KnowledgeBaseSchemaRequest{
		RoleName: rdsinstance.KnowledgeBaseRoleName(roleArn), Database: target.database, Schema: target.schema, Table: target.table,
		PrimaryKeyField: target.primaryKey, VectorField: target.vector, TextField: target.text, MetadataField: target.metadata,
		Dimension: dimension,
	}
	if err := request.Validate(); err != nil {
		return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: %v", err)
	}

	if err := ochrevector.AuthorizeStoreAccess(ctx, authorize, accountID, roleArn, region, target.instance, ochrevector.ActionExecuteStatement); err != nil {
		return err
	}

	err := store.CheckKnowledgeBaseSchema(ctx, accountID, target.instance, request)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, rdsinstance.ErrKnowledgeBaseContractUnsupported):
		return awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: the RDS instance %q runs guest software that cannot serve a knowledge base; use an instance launched from a current RDS image (a new instance, or a restore from a snapshot)", target.instance)
	case awserrors.IsErrorCode(err, awserrors.ErrorDBInstanceNotFound):
		return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: the RDS DB instance %q does not exist in your account", target.instance)
	}
	for _, reason := range customerStoreReasons {
		if errors.Is(err, reason) {
			return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: the RDS instance %q cannot be used as the store: %v", target.instance, err)
		}
	}
	return err
}
