package main

import (
	"flag"
	"fmt"
	"os"
	"slices"

	"github.com/mulgadc/predastore/s3api"
	"github.com/mulgadc/spinifex/internal/awsmodel"
	"github.com/mulgadc/spinifex/internal/awsmodel/sdkv1"
	acmawsapi "github.com/mulgadc/spinifex/spinifex/domains/acm/awsapi"
	ec2awsapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi"
	awsapi "github.com/mulgadc/spinifex/spinifex/domains/ecr/awsapi"
	ecsawsapi "github.com/mulgadc/spinifex/spinifex/domains/ecs/awsapi"
	eksawsapi "github.com/mulgadc/spinifex/spinifex/domains/eks/awsapi"
	elbv2awsapi "github.com/mulgadc/spinifex/spinifex/domains/elbv2/awsapi"
	iamawsapi "github.com/mulgadc/spinifex/spinifex/domains/iam/awsapi"
	rdsawsapi "github.com/mulgadc/spinifex/spinifex/domains/rds/awsapi"
	route53awsapi "github.com/mulgadc/spinifex/spinifex/domains/route53/awsapi"
	quotasawsapi "github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	sqsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi"
	ssmawsapi "github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	stsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sts/awsapi"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"

	_ "github.com/mulgadc/bluebottle/pkg/fipsboot"
)

func main() {
	outputDir := flag.String("out", "", "write one publishable page per service into this directory")
	jsonOutput := flag.String("json", "", "write a machine-readable coverage inventory to this file")
	flag.Parse()

	coverages, err := compareAll()
	if err != nil {
		fail(err)
	}
	if *outputDir == "" && *jsonOutput == "" {
		fmt.Print(awsmodel.RenderCoverageSummary(coverages))
		return
	}
	if *outputDir != "" {
		if err := awsmodel.WritePages(*outputDir, coverages); err != nil {
			fail(err)
		}
	}
	if *jsonOutput != "" {
		if err := awsmodel.WriteCoverageJSON(*jsonOutput, coverages); err != nil {
			fail(err)
		}
	}
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "aws-model-coverage: %v\n", err)
	os.Exit(1)
}

func compareAll() ([]awsmodel.OperationCoverage, error) {
	// Registered services contribute their declared inventory, which needs no
	// live dependencies; nothing here serves a request.
	inventories := dispatch.AWSOperationInventory(map[string]dispatch.Inventory{
		awsapi.ServiceName:        awsapi.OperationInventory(),
		acmawsapi.ServiceName:     acmawsapi.OperationInventory(),
		route53awsapi.ServiceName: route53awsapi.OperationInventory(),
		elbv2awsapi.InventoryName: elbv2awsapi.OperationInventory(),
		rdsawsapi.ServiceName:     rdsawsapi.OperationInventory(),
		ec2awsapi.ServiceName:     ec2awsapi.OperationInventory(),
		ecsawsapi.ServiceName:     ecsawsapi.OperationInventory(),
		eksawsapi.ServiceName:     eksawsapi.OperationInventory(),
		iamawsapi.ServiceName:     iamawsapi.OperationInventory(),
		sqsawsapi.ServiceName:     sqsawsapi.OperationInventory(),
		quotasawsapi.ServiceName:  quotasawsapi.OperationInventory(),
		ssmawsapi.ServiceName:     ssmawsapi.OperationInventory(),
		stsawsapi.ServiceName:     stsawsapi.OperationInventory(),
	})
	// The loop below walks the embedded models, so a served service with no
	// model would otherwise drop out of the report without a word.
	for name := range inventories {
		if !slices.Contains(awsmodel.Services(), awsmodel.Service(name)) {
			return nil, fmt.Errorf("no embedded AWS model for served service %s", name)
		}
	}
	coverages := make([]awsmodel.OperationCoverage, 0, len(awsmodel.Services()))
	for _, service := range awsmodel.Services() {
		inventory, ok := inventories[string(service)]
		var modelInventory awsmodel.DispatchInventory
		switch {
		case ok:
			modelInventory = awsmodel.DispatchInventory{
				Registered:  inventory.Registered,
				Stubbed:     inventory.Stubbed,
				Unsupported: inventory.Unsupported,
			}
		// Predastore serves the S3 REST surface, and names the operations each
		// of its routes answers, so the comparison is the same one.
		case service == awsmodel.S3:
			modelInventory = awsmodel.DispatchInventory{Registered: s3api.Operations()}
		default:
			return nil, fmt.Errorf("no gateway inventory for %s", service)
		}

		sdkV1, ok := sdkv1.Operations(service)
		if !ok {
			return nil, fmt.Errorf("no aws-sdk-go v1 client registered for %s in internal/awsmodel/sdkv1", service)
		}
		modelInventory.SDKV1Operations = sdkV1

		coverage, err := awsmodel.CompareOperations(service, modelInventory)
		if err != nil {
			return nil, err
		}
		coverages = append(coverages, coverage)
	}
	return coverages, nil
}
