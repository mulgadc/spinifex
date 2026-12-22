package awsapi

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// resourceTypes are the ResourceType values the tag actions accept. Spinifex
// serves only Parameter; the rest name no resource here, so they are refused
// as InvalidResourceId, as AWS refused a Document type given a parameter's
// name on 2026-12-19:
//
//	aws ssm list-tags-for-resource --region ap-southeast-2 --resource-type Document --resource-id /test/t
//
// failed with InvalidResourceId and an empty message, while the parameter
// /test/t existed. Any other ResourceType fails the shape check with
// invalidResourceTypeConstraint.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_AddTagsToResource.html.
var resourceTypes = []string{"Document", "ManagedInstance", "MaintenanceWindow", "Parameter", "PatchBaseline", "OpsItem", "OpsMetadata", "Automation", "Association", "CloudConnector"}

const resourceTypeParameter = "Parameter"

// invalidResourceTypeConstraint is how AWS reports a ResourceType outside
// resourceTypes: with no value quoted and none of the enum listed. It was
// captured from real AWS in ap-southeast-2 on 2026-12-19:
//
//	aws ssm list-tags-for-resource --region ap-southeast-2 --resource-type Bogus --resource-id /test/t
//
// failed with:
//
//	1 validation error detected: Value at 'resourceType' failed to satisfy constraint: Member is not a valid resourceType
const invalidResourceTypeConstraint = "is not a valid resourceType"

// maxTagsPerRequest is the most tags one AddTagsToResource call takes.
const maxTagsPerRequest = 1000

// resourceInput is the part every tag action shares: the resource, which for
// a parameter is its name.
type resourceInput struct {
	ResourceID   *string `json:"ResourceId"`
	ResourceType *string `json:"ResourceType"`
}

// violations appends the shape violations of the resource members around
// the action's own, in the member order resourceId, then the action's
// members in mid, then resourceType; see putParameterInput.check. For
// AddTagsToResource, resourceType and tags share a bucket and keep the
// model's order, so mid is empty and tags follow.
func (in resourceInput) violations(mid func([]ssm.Violation) []ssm.Violation) []ssm.Violation {
	var vs []ssm.Violation
	if in.ResourceID == nil {
		vs = append(vs, nullViolation("resourceId"))
	}
	vs = mid(vs)
	if in.ResourceType == nil {
		vs = append(vs, nullViolation("resourceType"))
	} else if !slices.Contains(resourceTypes, *in.ResourceType) {
		vs = append(vs, ssm.Violation{Location: "resourceType", Constraint: invalidResourceTypeConstraint, Predicate: true, OmitValue: true})
	}
	return vs
}

// parameter returns the parameter the resource names, after the shape check.
// A type other than Parameter, or a name with no parameter behind it, is
// InvalidResourceId. The name may be the parameter's ARN, as real AWS in
// ap-southeast-2 accepted on 2026-12-19 (account shown as 111122223333):
//
//	aws ssm list-tags-for-resource --region ap-southeast-2 --resource-type Parameter --resource-id arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/t
//
// listed /test/t's tags. The ListTagsForResource run is the one captured;
// AddTagsToResource and RemoveTagsFromResource are assumed to accept an ARN
// the same way, provisionally until characterised against AWS.
func (in resourceInput) parameter(inv dispatch.Invocation) (string, error) {
	if *in.ResourceType != resourceTypeParameter {
		return "", errors.New(awserrors.ErrorSSMInvalidResourceID)
	}
	if strings.HasPrefix(*in.ResourceID, "arn:") {
		name, sel, err := ssm.ParseReference(inv.Region, inv.AccountID, *in.ResourceID)
		if err != nil || sel != (ssm.Selector{}) {
			return "", errors.New(awserrors.ErrorSSMInvalidResourceID)
		}
		return name, nil
	}
	name, err := deletableName(*in.ResourceID)
	if errors.Is(err, ssm.ErrNameHasSpaces) {
		return "", storeError(err)
	}
	if err != nil {
		return "", errors.New(awserrors.ErrorSSMInvalidResourceID)
	}
	return name, nil
}

// tagStoreError maps a store error as storeError does, except that a missing
// parameter is InvalidResourceId and too many tags TooManyTagsError, the codes
// the tag actions return.
func tagStoreError(err error) error {
	switch {
	case errors.Is(err, ssm.ErrParameterNotFound):
		return errors.New(awserrors.ErrorSSMInvalidResourceID)
	case errors.Is(err, ssm.ErrTooManyTags):
		return errors.New(awserrors.ErrorSSMTooManyTagsError)
	}
	return storeError(err)
}

type addTagsInput struct {
	resourceInput

	Tags *[]tagJSON `json:"Tags"`
}

// addTagsToResource adds tags to a parameter, replacing the value of a key it
// already carries. A parameter can carry at most 50 tags; past that the call
// is TooManyTagsError with an empty message, as AWS sends it; see
// errorLookupByService.
func addTagsToResource(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in addTagsInput
	if err := decode(body, &in); err != nil {
		return err
	}
	var tags []ssm.Tag
	vs := in.violations(func(vs []ssm.Violation) []ssm.Violation { return vs })
	if in.Tags == nil {
		vs = append(vs, nullViolation("tags"))
	} else {
		if len(*in.Tags) > maxTagsPerRequest {
			vs = append(vs, ssm.Violation{Location: "tags", OmitValue: true, Constraint: "have length less than or equal to 1000"})
		}
		for i, t := range *in.Tags {
			// AWS quotes the refused value on PutParameter but not on this action.
			for _, v := range ssm.TagViolations(i, t.Key, t.Value) {
				v.OmitValue = !v.Null
				vs = append(vs, v)
			}
			tags = append(tags, ssm.Tag{Key: deref(t.Key), Value: deref(t.Value)})
		}
	}
	if err := validationErr(vs); err != nil {
		return err
	}
	name, err := in.parameter(inv)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpAddTagsToResource, parameterARN(inv, name)); err != nil {
		return err
	}
	if err := d.Parameters.AddTags(inv.Request.Context(), inv.AccountID, inv.Region, name, tags); err != nil {
		return tagStoreError(err)
	}
	return writeJSON(w, struct{}{})
}

type removeTagsInput struct {
	resourceInput

	TagKeys *[]string `json:"TagKeys"`
}

// removeTagsFromResource removes the tags with the given keys from a
// parameter. A key the parameter does not carry is not an error.
func removeTagsFromResource(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in removeTagsInput
	if err := decode(body, &in); err != nil {
		return err
	}
	vs := in.violations(func(vs []ssm.Violation) []ssm.Violation {
		if in.TagKeys == nil {
			return append(vs, nullViolation("tagKeys"))
		}
		if ve, ok := errors.AsType[*ssm.ValidationError](ssm.CheckTagKeys(*in.TagKeys)); ok {
			vs = append(vs, ve.Violations...)
		}
		return vs
	})
	if err := validationErr(vs); err != nil {
		return err
	}
	name, err := in.parameter(inv)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpRemoveTagsFromResource, parameterARN(inv, name)); err != nil {
		return err
	}
	if err := d.Parameters.RemoveTags(inv.Request.Context(), inv.AccountID, inv.Region, name, *in.TagKeys); err != nil {
		return tagStoreError(err)
	}
	return writeJSON(w, struct{}{})
}

type listTagsOutput struct {
	TagList []tagOut `json:"TagList"`
}

type tagOut struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// listTagsForResource returns a parameter's tags, sorted by key, as real AWS
// in ap-southeast-2 listed them on 2026-12-19: tags added as b, a, c were
// listed a, b, c.
func listTagsForResource(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in resourceInput
	if err := decode(body, &in); err != nil {
		return err
	}
	if err := validationErr(in.violations(func(vs []ssm.Violation) []ssm.Violation { return vs })); err != nil {
		return err
	}
	name, err := in.parameter(inv)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpListTagsForResource, parameterARN(inv, name)); err != nil {
		return err
	}
	tags, err := d.Parameters.ListTags(inv.Request.Context(), inv.AccountID, inv.Region, name)
	if err != nil {
		return tagStoreError(err)
	}
	out := listTagsOutput{TagList: make([]tagOut, 0, len(tags))}
	for k, v := range tags {
		out.TagList = append(out.TagList, tagOut{Key: k, Value: v})
	}
	slices.SortFunc(out.TagList, func(a, b tagOut) int { return cmp.Compare(a.Key, b.Key) })
	return writeJSON(w, out)
}
