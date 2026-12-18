package awsapi

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// namesInput is a request naming parameters in a Names list. Names is a
// pointer so a request that leaves it out can be told from one sending [].
type namesInput struct {
	Names          *[]string `json:"Names"`
	WithDecryption bool      `json:"WithDecryption"`
}

func (in namesInput) check() ([]string, error) {
	var names []string
	if in.Names != nil {
		names = *in.Names
	}
	return names, validationErr(namesViolations(nil, names, in.Names != nil))
}

type getParametersOutput struct {
	InvalidParameters []string        `json:"InvalidParameters"`
	Parameters        []parameterJSON `json:"Parameters"`
}

// getParameters returns each parameter the names select, and lists every
// name that selects none as invalid. Both lists are in alphabetical order,
// as the reference says the results are; the request is authorized on every
// named parameter at once. Both are sent even when empty. That and the order
// were captured from real AWS in ap-southeast-2 on 2026-12-19, with /test/a
// at version 1 (account shown as 111122223333):
//
//	aws ssm get-parameters --region ap-southeast-2 --names /test/a
//	aws ssm get-parameters --region ap-southeast-2 --names /test/missing /test/a /test/a:9 /test/b
//
// returned /test/a with "InvalidParameters": [] for the first, and /test/a
// with "InvalidParameters": ["/test/a:9", "/test/b", "/test/missing"] for
// the second.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameters.html.
func getParameters(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in namesInput
	if err := decode(body, &in); err != nil {
		return err
	}
	refs, err := in.check()
	if err != nil {
		return err
	}
	type resolved struct {
		ref  string
		name string
		sel  ssm.Selector
	}
	var targets []resolved
	var resources []string
	out := getParametersOutput{InvalidParameters: []string{}, Parameters: []parameterJSON{}}
	for _, ref := range refs {
		name, sel, err := ssm.ParseReference(inv.Region, inv.AccountID, ref)
		if err != nil {
			out.InvalidParameters = append(out.InvalidParameters, ref)
			continue
		}
		targets = append(targets, resolved{ref, name, sel})
		resources = append(resources, parameterARN(inv, name))
	}
	if len(resources) > 0 {
		if err := authorizeAll(inv, OpGetParameters, resources); err != nil {
			return err
		}
	}
	ctx := inv.Request.Context()
	for _, t := range targets {
		p, err := d.Parameters.Get(ctx, inv.AccountID, inv.Region, t.name, t.sel)
		if errors.Is(err, ssm.ErrParameterNotFound) || errors.Is(err, ssm.ErrParameterVersionNotFound) {
			out.InvalidParameters = append(out.InvalidParameters, t.ref)
			continue
		}
		if err != nil {
			return storeError(err)
		}
		if in.WithDecryption {
			if p, err = d.Parameters.Decrypt(inv.AccountID, inv.Region, p); err != nil {
				return storeError(err)
			}
		}
		p.Name = t.name
		out.Parameters = append(out.Parameters, toParameterJSON(inv, p, t.sel))
	}
	slices.Sort(out.InvalidParameters)
	slices.SortFunc(out.Parameters, func(a, b parameterJSON) int { return strings.Compare(a.Name, b.Name) })
	return writeJSON(w, out)
}

// ARNNotSupportedMessage is the message AWS sends with the ValidationException
// for an ARN given to DeleteParameter; see deleteParameter.
const ARNNotSupportedMessage = "Parameter ARN is not supported for this operation."

// deleteNameInput is the DeleteParameter request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html.
type deleteNameInput struct {
	Name *string `json:"Name"`
}

// deleteParameter deletes one parameter. The name is the parameter's own,
// never its ARN; spaces at either end are removed, as SSM removes them. An
// ARN is refused with ARNNotSupportedMessage, as captured from real AWS in
// ap-southeast-2 on 2026-12-19 (account shown as 111122223333):
//
//	aws ssm delete-parameter --region ap-southeast-2 --name arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/a
//
// failed with:
//
//	An error occurred (ValidationException) when calling the DeleteParameter
//	operation: Parameter ARN is not supported for this operation.
//
// AWS's test for an ARN is not known; a name starting arn: is taken as one,
// provisionally until characterised against AWS.
func deleteParameter(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in deleteNameInput
	if err := decode(body, &in); err != nil {
		return err
	}
	var vs []ssm.Violation
	if in.Name == nil {
		vs = append(vs, nullViolation("name"))
	} else {
		vs = lengthViolations(vs, *in.Name, "name", 1, 2048)
	}
	if err := validationErr(vs); err != nil {
		return err
	}
	name, err := deletableName(*in.Name)
	if err != nil {
		return storeError(err)
	}
	if strings.HasPrefix(name, "arn:") {
		return validation(ARNNotSupportedMessage)
	}
	if err := authorize(inv, OpDeleteParameter, parameterARN(inv, name)); err != nil {
		return err
	}
	if err := d.Parameters.Delete(inv.Request.Context(), inv.AccountID, inv.Region, name); err != nil {
		return storeError(err)
	}
	return writeJSON(w, struct{}{})
}

type deleteParametersOutput struct {
	DeletedParameters []string `json:"DeletedParameters"`
	InvalidParameters []string `json:"InvalidParameters"`
}

// deleteParameters deletes each named parameter and lists every name that
// names none as invalid, both lists in alphabetical order. The order was
// captured from real AWS in ap-southeast-2 on 2026-12-18:
//
//	aws ssm delete-parameters --region ap-southeast-2 --names /test/sel /test/order /test/notype
//
// with only /test/sel existing, returned DeletedParameters ["/test/sel"] and
// InvalidParameters ["/test/notype", "/test/order"].
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameters.html.
func deleteParameters(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in namesInput
	if err := decode(body, &in); err != nil {
		return err
	}
	refs, err := in.check()
	if err != nil {
		return err
	}
	out := deleteParametersOutput{DeletedParameters: []string{}, InvalidParameters: []string{}}
	type target struct{ ref, name string }
	var targets []target
	var resources []string
	for _, ref := range refs {
		name, err := deletableName(ref)
		if err != nil {
			out.InvalidParameters = append(out.InvalidParameters, ref)
			continue
		}
		targets = append(targets, target{ref, name})
		resources = append(resources, parameterARN(inv, name))
	}
	if len(resources) > 0 {
		if err := authorizeAll(inv, OpDeleteParameters, resources); err != nil {
			return err
		}
	}
	ctx := inv.Request.Context()
	for _, t := range targets {
		err := d.Parameters.Delete(ctx, inv.AccountID, inv.Region, t.name)
		if errors.Is(err, ssm.ErrParameterNotFound) {
			out.InvalidParameters = append(out.InvalidParameters, t.ref)
			continue
		}
		if err != nil {
			return storeError(err)
		}
		out.DeletedParameters = append(out.DeletedParameters, t.ref)
	}
	slices.Sort(out.DeletedParameters)
	slices.Sort(out.InvalidParameters)
	return writeJSON(w, out)
}

// deletableName is the name a delete names: trimmed of the spaces SSM removes
// at either end, refused with one between characters.
func deletableName(ref string) (string, error) {
	name := strings.Trim(ref, " ")
	if strings.Contains(name, " ") {
		return "", ssm.ErrNameHasSpaces
	}
	if strings.TrimPrefix(name, "/") == "" {
		return "", ssm.ErrParameterNotFound
	}
	return name, nil
}
