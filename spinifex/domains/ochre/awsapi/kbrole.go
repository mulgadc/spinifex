package awsapi

import (
	"encoding/json"
	"errors"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// servicePrincipal is the service a knowledge base execution role is passed to.
const servicePrincipal = "bedrock.amazonaws.com"

// checkKnowledgeBaseRole enforces iam:PassRole on the request's roleArn and that
// the role's trust policy admits Bedrock. A missing resolver fails closed. An
// absent or unreadable roleArn is left to the create handler's own validation.
func (d Deps) checkKnowledgeBaseRole(inv dispatch.Invocation, body []byte) error {
	var req struct {
		RoleArn string `json:"roleArn"`
	}
	// A body that is not valid JSON leaves roleArn empty.
	_ = json.Unmarshal(body, &req)
	if req.RoleArn == "" {
		return nil
	}
	if d.Roles == nil || d.Trusts == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	role, err := passrole.Check(d.Roles, passrole.AuthorizeFunc(inv.Authorize), inv.AccountID, req.RoleArn, servicePrincipal)
	switch {
	case err == nil:
		trusted, terr := d.Trusts(inv.AccountID, role.ARN)
		if terr != nil {
			return terr
		}
		if !trusted {
			return errRoleNotAssumable()
		}
		return nil
	case errors.Is(err, passrole.ErrMalformed), errors.Is(err, passrole.ErrForeignAccount), errors.Is(err, passrole.ErrNotFound):
		return errRoleNotAssumable()
	default:
		return err
	}
}

func errRoleNotAssumable() error {
	return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: the role cannot be assumed by Bedrock")
}
