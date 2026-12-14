package awsapi

import (
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// Item limits and messages for the Describe* lists, as AWS returns them. AWS
// checks these before the include value.
const (
	maxDescribeServices = 10
	maxDescribeTasks    = 100
	maxDescribeClusters = 100
)

func checkDescribeServicesItems(services []*string) error {
	switch {
	case len(services) == 0:
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Services cannot be empty")
	case len(services) > maxDescribeServices:
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "service names can have at most %d items.", maxDescribeServices)
	}
	return nil
}

func checkDescribeTasksItems(tasks []*string) error {
	switch {
	case len(tasks) == 0:
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Tasks cannot be empty.")
	case len(tasks) > maxDescribeTasks:
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "taskIds can have at most %d items.", maxDescribeTasks)
	}
	return nil
}

// An empty clusters list is valid: it describes the default cluster.
func checkDescribeClustersItems(clusters []*string) error {
	if len(clusters) > maxDescribeClusters {
		return awserrors.Errorf(awserrors.ErrorECSInvalidParameter, "Clusters cannot have more than %d elements", maxDescribeClusters)
	}
	return nil
}
