package accountlifecycle

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
)

// ParameterStore is the slice of the SSM parameter store the parameter
// reaper needs: it lists and removes, and cannot create or read a value.
type ParameterStore interface {
	Parameters(ctx context.Context, account string) ([]ssm.ParameterRef, error)
	Delete(ctx context.Context, account, region, name string) error
}

var _ ParameterStore = (*ssm.Reaper)(nil)

// SSMReapers returns the parameter reaper.
//
// SSM has no NATS surface: the gateway serves it from the parameter bucket
// directly, so this reaper reads the same bucket. Platform stage: nothing
// else holds a parameter, and a parameter holds nothing.
func SSMReapers(store ParameterStore) []Reaper {
	return []Reaper{&parameterReaper{store: store}}
}

type parameterReaper struct {
	store ParameterStore
}

var _ finalRereader = (*parameterReaper)(nil)

func (r *parameterReaper) Kind() string        { return "ssm-parameter" }
func (r *parameterReaper) Stage() Stage        { return StagePlatform }
func (r *parameterReaper) rereadBeforeDelete() {}

// List names each parameter as <region>/<name>: a name is unique only within
// a Region, and a Region holds no slash, so the first slash splits them back.
func (r *parameterReaper) List(ctx context.Context, accountID string) ([]Resource, error) {
	refs, err := r.store.Parameters(ctx, accountID)
	if err != nil {
		return nil, err
	}
	found := make([]Resource, 0, len(refs))
	for _, ref := range refs {
		found = append(found, Resource{Kind: r.Kind(), ID: ref.Region + "/" + ref.Name, Detail: cmp.Or(ref.Name, "version records with no parameter")})
	}
	return found, nil
}

func (r *parameterReaper) Delete(ctx context.Context, accountID string, resource Resource, _ bool) error {
	region, name, ok := strings.Cut(resource.ID, "/")
	if !ok {
		return errors.New("ssm parameter resource " + resource.ID + " names no region")
	}
	err := r.store.Delete(ctx, accountID, region, name)
	if errors.Is(err, ssm.ErrParameterNotFound) {
		return nil
	}
	return err
}
