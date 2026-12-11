package instance

import (
	"context"
	"errors"

	rdsengine "github.com/mulgadc/spinifex/spinifex/domains/rds/engine"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// InstanceTypes is the EC2 fact a create, restore or class change needs:
// whether one or more nodes run an instance type. False means every node
// answered and none runs it; an incomplete answer is a retryable error.
type InstanceTypes interface {
	Runs(ctx context.Context, instanceType string) (bool, error)
}

// requireRunnableClass refuses, before anything is provisioned, a class no node
// runs or whose architecture has no engine image, with the error AWS gives for a
// class the Region does not offer. It returns the engine image it resolved.
func (s *Service) requireRunnableClass(ctx context.Context, class, instanceType string, engine rdsengine.Engine, engineVersion string) (string, error) {
	if s.deps.InstanceTypes != nil {
		runs, err := s.deps.InstanceTypes.Runs(ctx, instanceType)
		if err != nil {
			return "", err
		}
		if !runs {
			return "", unsupportedCombination(class, engine, engineVersion)
		}
	}
	if s.deps.Launch.Image == nil {
		return "", nil
	}
	imageID, err := resolveEngineAMIForType(ctx, s.deps.Launch.Image, engine.Name, engineVersion, instanceType)
	if errors.Is(err, ErrEngineAMINotFound) {
		return "", unsupportedCombination(class, engine, engineVersion)
	}
	return imageID, err
}

func unsupportedCombination(class string, engine rdsengine.Engine, engineVersion string) error {
	return awserrors.Errorf(awserrors.ErrorInvalidParameterCombination,
			"RDS does not support creating a DB instance with the following combination: DBInstanceClass=%s, Engine=%s, EngineVersion=%s, LicenseModel=%s. For supported combinations of instance class and database engine version, see the documentation.",
			class, engine.Name, engineVersion, engine.LicenseModel())
}
