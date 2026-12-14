package awsgw_test

import (
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"

	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	rdsawsapi "github.com/mulgadc/spinifex/spinifex/domains/rds/awsapi"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// withRDS registers RDS on gw with the NATS connection it holds, as the awsgw
// role composes it. Set it on gw before calling.
func withRDS(gw *pipeline.Config) *pipeline.Config {
	nc := gwfix.DepsOf(gw).NATS
	deps := rdsawsapi.Deps{NATS: nc, InstanceTypes: ec2instanceapi.InstanceTypeAvailability{NATS: nc}}
	if quotaFor(gw) != nil {
		deps.Quota = quotaFor(gw)
	}
	b := dispatch.NewBuilder()
	if err := b.Register(rdsawsapi.NewRegistration(deps)); err != nil {
		panic(err)
	}
	gw.Services = b.Build()
	return gw
}
