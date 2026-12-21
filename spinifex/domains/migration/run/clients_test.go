package run

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

func TestClientsOpenEachClientOfAMigration(t *testing.T) {
	t.Parallel()
	c := Clients{Config: Config{Region: "ap-southeast-2", Endpoints: generate.Endpoints{EC2: "https://gw:9999", S3: "https://s3:8443"}}}

	a := c.AWS(connect.Record{Region: "ap-southeast-2", DataRoleARN: "arn:aws:iam::1:role/data"})
	assert.NotNil(t, a.EC2)
	assert.NotNil(t, a.EBS)
	assert.NotNil(t, a.S3("us-east-1"))

	l := c.Local(localCredentials{cred: aws.Credentials{AccessKeyID: "AKIA", SecretAccessKey: "s"}})
	assert.NotNil(t, l.EC2)
	assert.NotNil(t, l.S3)
}
