// Package awsapi serves the spinifex-migration connection actions over the
// AWS JSON 1.1 protocol.
package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

// ServiceName is the SigV4 signing name and the IAM action prefix.
const ServiceName = "spinifex-migration"

// CreateStackURL is the AWS console page where the customer uploads the
// template. AWS sends the customer to sign in first when needed.
const CreateStackURL = "https://console.aws.amazon.com/cloudformation/home#/stacks/create"

// Connections is the connection service the actions call.
type Connections interface {
	Create(ctx context.Context, accountID, name, clientToken string) (connect.Record, error)
	Parameters(ctx context.Context, accountID, connectionID string) ([]connect.Parameter, error)
	Get(ctx context.Context, accountID, connectionID string) (connect.Record, error)
	Page(ctx context.Context, accountID, token string, limit int) ([]connect.Record, string, error)
	Delete(ctx context.Context, accountID, connectionID string) (connect.Record, error)
	Verify(ctx context.Context, accountID, connectionID, code string) (connect.Record, error)
}

var _ Connections = (*connect.Service)(nil)

// Deps are what the registration dispatches to.
type Deps struct {
	Connections Connections
	Jobs        Jobs
	// ConnectTemplateURL is the https URL of the hosted template. Empty means
	// no quick-create link.
	ConnectTemplateURL string
	// Ready refuses the action unless every configured gateway and daemon
	// proves it can take migration work now. Nil refuses every request.
	Ready func(ctx context.Context, action string) error
	// Roles resolves a passed role, and Trust checks that the role trusts the
	// migration service and returns its role ID. Nil refuses each role.
	Roles passrole.Resolver
	Trust func(accountID, roleARN string) (roleID string, err error)
}

type handler func(ctx context.Context, d Deps, accountID string, body []byte) (any, error)

var actions = map[string]handler{
	"CreateConnection":      createConnection,
	"GetConnectionTemplate": getConnectionTemplate,
	"VerifyConnection":      verifyConnection,
	"DescribeConnections":   describeConnections,
	"DeleteConnection":      deleteConnection,
	"StartAssessment":       startAssessment,
	"DescribeAssessments":   describeAssessments,
	"GetAssessmentResults":  getAssessmentResults,
	"StartMigration":        startMigration,
	"RetryMigration":        retryMigration,
	"DescribeMigrations":    describeMigrations,
	"GetMigrationFile":      getMigrationFile,
	"GetMigrationResults":   getMigrationResults,
}

var jobActions = map[string]bool{"StartAssessment": true, "DescribeAssessments": true, "GetAssessmentResults": true,
	"StartMigration": true, "RetryMigration": true, "DescribeMigrations": true, "GetMigrationFile": true,
	"GetMigrationResults": true}

// NewRegistration returns the spinifex-migration registration.
func NewRegistration(deps Deps) dispatch.Registration {
	return dispatch.Registration{
		Service:       ServiceName,
		ResolveAction: dispatch.ResolveTargetAction,
		Dispatch:      deps.dispatch,
		Errors:        dispatch.ErrorEnvelopeJSON,
		Inventory:     dispatch.Inventory{Registered: slices.Sorted(maps.Keys(actions))},
	}
}

func (d Deps) dispatch(w http.ResponseWriter, inv dispatch.Invocation) error {
	r := inv.Request
	action := dispatch.ResolveTargetAction(r)
	if action == "" {
		return errors.New(awserrors.ErrorMissingAction)
	}
	h, ok := actions[action]
	if !ok {
		return errors.New(awserrors.ErrorInvalidAction)
	}
	if inv.AccountID == "" {
		return errors.New(awserrors.ErrorInternalError)
	}
	if d.Connections == nil {
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "AWS migration is not available on this gateway")
	}
	if jobActions[action] {
		if err := requireJobs(d); err != nil {
			return err
		}
	}
	body, err := dispatch.ReadBoundedBody(r)
	if err != nil {
		return err
	}
	resource := "arn:aws:" + ServiceName + ":" + inv.Region + ":" + inv.AccountID + ":connection/*"
	if err := inv.Authorize(ServiceName, action, []string{resource}, nil); err != nil {
		return err
	}
	if d.Ready == nil {
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "AWS migration is not available on this gateway")
	}
	if err := d.Ready(r.Context(), action); err != nil {
		return err
	}
	out, err := h(withAuthorize(withActor(r.Context(), inv.Actor), inv.Authorize), d, inv.AccountID, body)
	if err != nil {
		return toAWSError(r.Context(), action, err)
	}
	raw, err := json.Marshal(out)
	envelope.WriteJSONBody(w, raw, err)
	return nil
}

func toAWSError(ctx context.Context, action string, err error) error {
	if _, ok := awserrors.ResolveErrorCode(err); ok {
		return err
	}
	if awsErr, ok := errors.AsType[*connect.AWSError](err); ok {
		return awserrors.Errorf(awserrors.ErrorValidationException, "%s", awsErr.Error())
	}
	switch {
	case errors.Is(err, accounttermination.ErrSealed):
		return awserrors.Errorf(awserrors.ErrorValidationException, "The account is being closed.")
	case errors.Is(err, accounttermination.ErrUnknown):
		slog.WarnContext(ctx, "spinifex-migration action refused: account seal state unknown", "action", action, "err", err)
		return awserrors.WithRetryAfter(awserrors.Errorf(awserrors.ErrorServiceUnavailable,
			"The account state could not be confirmed. Try again later."), 5*time.Second)
	case errors.Is(err, run.ErrStartMismatch):
		return awserrors.Errorf(awserrors.ErrorIdempotentParameterMismatch,
			"The client token is already used by a request with different parameters.")
	case errors.Is(err, run.ErrRoleRequired):
		return awserrors.Errorf(awserrors.ErrorValidationException, "ServiceRoleArn is required.")
	case errors.Is(err, run.ErrNotFound):
		return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "The job does not exist.")
	case errors.Is(err, run.ErrRefused):
		return awserrors.Errorf(awserrors.ErrorValidationException, "%s", err.Error())
	case errors.Is(err, connect.ErrNotFound):
		return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "The connection does not exist.")
	case errors.Is(err, connect.ErrInvalidCode), errors.Is(err, connect.ErrRefused):
		return awserrors.Errorf(awserrors.ErrorValidationException, "%s", err.Error())
	case errors.Is(err, connect.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "%s", err.Error())
	}
	slog.ErrorContext(ctx, "spinifex-migration action failed", "action", action, "err", err)
	return fmt.Errorf("%s: %w", action, err)
}

func decode(body []byte, v any) error {
	if len(body) == 0 {
		body = []byte("{}")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return awserrors.Errorf(awserrors.ErrorSerializationException, "The request body is not valid JSON.")
	}
	return nil
}

func required(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return awserrors.Errorf(awserrors.ErrorValidationException, "%s is required.", name)
	}
	return nil
}
