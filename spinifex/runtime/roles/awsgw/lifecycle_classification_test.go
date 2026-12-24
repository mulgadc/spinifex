package awsgw

import (
	"crypto/rand"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	acmawsapi "github.com/mulgadc/spinifex/spinifex/domains/acm/awsapi"
	awsapi "github.com/mulgadc/spinifex/spinifex/domains/ecr/awsapi"
	ecsawsapi "github.com/mulgadc/spinifex/spinifex/domains/ecs/awsapi"
	eksawsapi "github.com/mulgadc/spinifex/spinifex/domains/eks/awsapi"
	elbv2awsapi "github.com/mulgadc/spinifex/spinifex/domains/elbv2/awsapi"
	iamawsapi "github.com/mulgadc/spinifex/spinifex/domains/iam/awsapi"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	ochreawsapi "github.com/mulgadc/spinifex/spinifex/domains/ochre/awsapi"
	rdsawsapi "github.com/mulgadc/spinifex/spinifex/domains/rds/awsapi"
	route53awsapi "github.com/mulgadc/spinifex/spinifex/domains/route53/awsapi"
	quotasawsapi "github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	sqsworkerapi "github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi/worker"
	ssmawsapi "github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	stsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sts/awsapi"
	taggingawsapi "github.com/mulgadc/spinifex/spinifex/domains/tagging/awsapi"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	operatoradmin "github.com/mulgadc/spinifex/spinifex/operator/admin"
)

// gatewayRegistrations builds each registration the gateway composes, with
// every conditional registration switched on. The key is the variable that
// awsgw.go passes to composeGateway; the constructor is its right-hand side.
func gatewayRegistrations(t *testing.T) map[string]struct {
	constructor string
	build       func() []dispatch.Registration
} {
	t.Helper()
	one := func(r dispatch.Registration) func() []dispatch.Registration {
		return func() []dispatch.Registration { return []dispatch.Registration{r} }
	}
	_, _, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)

	type entry = struct {
		constructor string
		build       func() []dispatch.Registration
	}
	return map[string]entry{
		"lambdaControlPlane":        {"lambdaawsapi.NewRegistration", one(lambdaawsapi.NewRegistration(lambdaawsapi.Deps{}))},
		"ecrControlPlane":           {"awsapi.NewRegistration", one(awsapi.NewRegistration(awsapi.Deps{}))},
		"acmControlPlane":           {"acmawsapi.NewRegistration", one(acmawsapi.NewRegistration(acmawsapi.Deps{}))},
		"route53ControlPlane":       {"route53awsapi.NewRegistration", one(route53awsapi.NewRegistration(route53awsapi.Deps{}))},
		"serviceQuotasControlPlane": {"quotasawsapi.NewRegistration", one(quotasawsapi.NewRegistration(quotasawsapi.Deps{}))},
		"ssmControlPlane":           {"ssmawsapi.NewRegistration", one(ssmawsapi.NewRegistration(ssmawsapi.Deps{}))},
		"taggingControlPlane":       {"taggingawsapi.NewRegistration", one(taggingawsapi.NewRegistration(taggingawsapi.Deps{}))},
		"ec2ControlPlane":           {"newEC2Registration", one(newEC2Registration(ec2Wiring{}))},
		"elbv2ControlPlane":         {"elbv2awsapi.NewRegistration", one(elbv2awsapi.NewRegistration(elbv2awsapi.Deps{}))},
		"rdsControlPlane":           {"rdsawsapi.NewRegistration", one(rdsawsapi.NewRegistration(rdsawsapi.Deps{}))},
		"iamControlPlane":           {"iamawsapi.NewRegistration", one(iamawsapi.NewRegistration(iamawsapi.Deps{}))},
		"ecsControlPlane":           {"ecsawsapi.NewRegistration", one(ecsawsapi.NewRegistration(ecsawsapi.Deps{}))},
		"eksControlPlane":           {"eksawsapi.NewRegistration", one(eksawsapi.NewRegistration(eksawsapi.Deps{}))},
		"bedrockControlPlane":       {"ochreawsapi.NewRegistration", one(ochreawsapi.NewRegistration(ochreawsapi.Deps{}))},
		"stsControlPlane":           {"stsawsapi.NewRegistration", one(stsawsapi.NewRegistration(stsawsapi.Deps{}))},
		"operatorControlPlane":      {"operatoradmin.NewRegistration", one(operatoradmin.NewRegistration(operatoradmin.Deps{}))},
		"sqsWorkerControlPlane":     {"sqsworkerapi.NewRegistration", one(sqsworkerapi.NewRegistration(sqsworkerapi.Deps{}))},
		"sqsControlPlane": {"sqsRegistrations", func() []dispatch.Registration {
			return sqsRegistrations(nil, "gateway.example", "443")
		}},
		"migrationControlPlanes": {"migrationSetup", func() []dispatch.Registration {
			_, regs := migrationSetup(t.Context(), js, key, true, migrationEnv{})
			return regs
		}},
	}
}

// composedConstructors reads awsgw.go and maps each registration variable
// passed to composeGateway to the call that assigns it.
func composedConstructors(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "awsgw.go", nil, 0)
	require.NoError(t, err)

	assigned := map[string]string{}
	var composed []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Rhs) != 1 {
				return true
			}
			call, ok := n.Rhs[0].(*ast.CallExpr)
			if !ok {
				return true
			}
			var fn strings.Builder
			require.NoError(t, printer.Fprint(&fn, fset, call.Fun))
			for _, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					assigned[id.Name] = fn.String()
				}
			}
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); !ok || id.Name != "composeGateway" {
				return true
			}
			for _, arg := range n.Args[1:] {
				ast.Inspect(arg, func(m ast.Node) bool {
					id, ok := m.(*ast.Ident)
					if ok && (strings.HasSuffix(id.Name, "ControlPlane") || strings.HasSuffix(id.Name, "ControlPlanes")) {
						composed = append(composed, id.Name)
					}
					return true
				})
			}
		}
		return true
	})
	require.NotEmpty(t, composed, "awsgw.go has no composeGateway call")
	out := map[string]string{}
	for _, name := range composed {
		out[name] = assigned[name]
	}
	return out
}

// composedServices lists every signing service and alias the gateway can register.
func composedServices(t *testing.T) []string {
	t.Helper()
	regs := gatewayRegistrations(t)
	want := map[string]string{}
	for name, r := range regs {
		want[name] = r.constructor
	}
	require.Equal(t, want, composedConstructors(t), "the test table must match what awsgw.go composes")

	var out []string
	for name, r := range regs {
		built := r.build()
		require.NotEmpty(t, built, name)
		for _, reg := range built {
			out = append(out, reg.Service)
			out = append(out, reg.Aliases...)
		}
	}
	slices.Sort(out)
	return out
}

// serviceGaps keeps the gaps about the service set of the record.
func serviceGaps(record []accountlifecycle.ClassificationEntry, services []string) []string {
	var out []string
	for _, g := range accountlifecycle.ValidateClassification(record, accountlifecycle.ClassificationInputs{Services: services}) {
		if strings.HasPrefix(g.Subject, "service ") && (g.Problem == "missing from the record" ||
			g.Problem == "listed more than once" || strings.HasPrefix(g.Problem, "stale:")) {
			out = append(out, g.String())
		}
	}
	return out
}

// Every service ingress can register, conditional ones included, has one
// entry in the account-lifecycle classification record, and no entry names
// a service that ingress does not register.
func TestLifecycleClassificationCoversEveryRegisteredService(t *testing.T) {
	services := composedServices(t)
	require.Contains(t, services, "spinifex-migration")
	require.Contains(t, services, "sqs")
	require.Contains(t, services, "lambda")
	assert.Empty(t, serviceGaps(accountlifecycle.ClassificationRecord(), services))
}

func TestLifecycleServiceGapsReportsMissingAndStale(t *testing.T) {
	record := []accountlifecycle.ClassificationEntry{
		{Domain: "a", Services: []string{"svc-a", "svc-old"}},
		{Domain: "b", Services: []string{"svc-a"}},
	}
	assert.ElementsMatch(t, []string{
		"service svc-a: listed more than once",
		"service svc-old: stale: ingress does not register it",
		"service svc-new: missing from the record",
	}, serviceGaps(record, []string{"svc-a", "svc-new"}))
}
