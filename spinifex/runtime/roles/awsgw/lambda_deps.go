package awsgw

import (
	"context"
	"crypto/cipher"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/codestore"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	lambdafunction "github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/nats-io/nats.go"
)

// lambdaWiring is what the gateway supplies to compose the Lambda handlers.
type lambdaWiring struct {
	NATS     *nats.Conn
	Node     string
	Codes    *codestore.Manager
	IAM      *iamdomain.IAMServiceImpl
	Sessions lambdaEnvironmentRoleIssuer
	AEAD     cipher.AEAD
	Mappings func(context.Context) (*eventsource.Store, error)
	Sources  lambdaawsapi.SourceChecker
}

// composeLambdaDeps builds the gateway's Lambda handler dependencies. It
// opens no store and sends no request.
func composeLambdaDeps(w lambdaWiring) lambdaawsapi.Deps {
	return lambdaawsapi.Deps{
		Meta: lambdafunction.NewNATSClient(w.NATS),
		Codes: func(ctx context.Context) (lambdaawsapi.CodeStore, error) {
			store, err := w.Codes.Store(ctx)
			if err != nil {
				return nil, err
			}
			return store, nil
		},
		Roles:  iamdomain.NewRoleResolver(w.IAM),
		Trusts: lambdaRoleTrusts(w.IAM),
		AEAD:   w.AEAD,
		Exec:   lambdaTestExecutor(w.NATS, w.Node, w.Codes, w.Sessions, w.AEAD),
		Mappings: func(ctx context.Context) (lambdaawsapi.MappingStore, error) {
			return w.Mappings(ctx)
		},
		Sources: w.Sources,
	}
}
