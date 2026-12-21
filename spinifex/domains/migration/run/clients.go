package run

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
)

// Clients opens the AWS and Spinifex clients of a migration from the cluster
// configuration.
type Clients struct {
	Config   Config
	Sessions AWSSessions
}

var _ ClientFactory = Clients{}

// AWS opens the clients of the data role of a connection.
func (c Clients) AWS(rec connect.Record) AWSClients {
	cfg := awsConfigOf(c.Config, c.Sessions, rec, rec.DataRoleARN, "")
	return AWSClients{
		EC2: ec2.NewFromConfig(cfg),
		EBS: ebs.NewFromConfig(cfg),
		S3: func(location string) datacopy.ObjectSource {
			return s3.NewFromConfig(awsConfigOf(c.Config, c.Sessions, rec, rec.DataRoleARN, location))
		},
	}
}

// Local opens the clients of the Spinifex endpoints with the credentials lc.
func (c Clients) Local(lc localCredentials) LocalClients {
	cfg := localConfigOf(c.Config, lc)
	return LocalClients{
		EC2: ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(c.Config.Endpoints.EC2) }),
		S3: s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(c.Config.Endpoints.S3)
			o.UsePathStyle = true
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}),
	}
}
