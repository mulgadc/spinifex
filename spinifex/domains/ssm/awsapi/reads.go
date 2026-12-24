package awsapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// Page sizes used when a request names no MaxResults.
const (
	defaultByPathResults   = 10
	defaultHistoryResults  = 50
	defaultDescribeResults = 10
)

// rangeViolations appends the violation of an integer member outside min and
// max.
func rangeViolations(vs []ssm.Violation, value *int, location string, minValue, maxValue int) []ssm.Violation {
	switch {
	case value == nil:
		return vs
	case *value < minValue:
		return append(vs, ssm.Violation{Value: strconv.Itoa(*value), Location: location, Constraint: "have value greater than or equal to " + strconv.Itoa(minValue)})
	case *value > maxValue:
		return append(vs, ssm.Violation{Value: strconv.Itoa(*value), Location: location, Constraint: "have value less than or equal to " + strconv.Itoa(maxValue)})
	}
	return vs
}

// pageRequest returns the page a request asks for.
func pageRequest(op string, maxResults *int, fallback int, token string) (paging.Request, error) {
	limit := fallback
	if maxResults != nil {
		limit = *maxResults
	}
	req, err := paging.NewRequest(op, limit, token)
	if err != nil {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorSSMInvalidNextToken, "The following token is invalid: %s.", token)
	}
	return req, nil
}

// getParametersByPathInput is the GetParametersByPath request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParametersByPath.html.
type getParametersByPathInput struct {
	MaxResults       *int         `json:"MaxResults"`
	NextToken        string       `json:"NextToken"`
	ParameterFilters []filterJSON `json:"ParameterFilters"`
	Path             *string      `json:"Path"`
	Recursive        bool         `json:"Recursive"`
	WithDecryption   bool         `json:"WithDecryption"`
}

type parametersPage struct {
	NextToken  string          `json:"NextToken,omitempty"`
	Parameters []parameterJSON `json:"Parameters"`
}

// getParametersByPath returns the latest version of each parameter one level
// under Path, or at any depth with Recursive, in name order. It is authorized
// on the path alone: access to a path reaches every parameter below it.
func getParametersByPath(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in getParametersByPathInput
	if err := decode(body, &in); err != nil {
		return err
	}
	var vs []ssm.Violation
	if in.Path == nil {
		vs = append(vs, nullViolation("path"))
	} else {
		vs = lengthViolations(vs, *in.Path, "path", 1, 2048)
	}
	vs = filterViolations(vs, "parameterFilters", in.ParameterFilters)
	vs = rangeViolations(vs, in.MaxResults, "maxResults", 1, 10)
	if err := validationErr(vs); err != nil {
		return err
	}
	filters, err := checkFilters(in.ParameterFilters, byPathFilters)
	if err != nil {
		return err
	}
	path, err := ssm.CheckPath(*in.Path)
	if err != nil {
		return storeError(err)
	}
	page, err := pageRequest(OpGetParametersByPath, in.MaxResults, defaultByPathResults, in.NextToken)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpGetParametersByPath, parameterARN(inv, path)); err != nil {
		return err
	}
	ctx := inv.Request.Context()
	listed, err := d.Parameters.ListPath(ctx, inv.AccountID, inv.Region, path, in.Recursive)
	if err != nil {
		return storeError(err)
	}
	var found []ssm.Parameter
next:
	for _, p := range listed {
		for _, f := range filters {
			switch f.key {
			case "Type":
				if !f.matches(p.Type) {
					continue next
				}
			case "KeyId":
				if !f.matches(p.KeyID) {
					continue next
				}
			case "Label":
				labelled, ok, err := d.labelled(inv, p.Name, f.values)
				if err != nil {
					return storeError(err)
				}
				if !ok {
					continue next
				}
				p = labelled
			}
		}
		found = append(found, p)
	}
	rows, token := paging.Page(found, func(p ssm.Parameter) string { return p.Name }, page)
	out := parametersPage{NextToken: token, Parameters: make([]parameterJSON, 0, len(rows))}
	for _, p := range rows {
		if in.WithDecryption {
			if p, err = d.decrypt(inv, p); err != nil {
				return err
			}
		}
		out.Parameters = append(out.Parameters, toParameterJSON(inv, p, ssm.Selector{}))
	}
	return writeJSON(w, out)
}

// labelled returns the version of name carrying the first of labels it has.
func (d Deps) labelled(inv dispatch.Invocation, name string, labels []string) (ssm.Parameter, bool, error) {
	for _, l := range labels {
		p, err := d.Parameters.Get(inv.Request.Context(), inv.AccountID, inv.Region, name, ssm.Selector{Label: l})
		if err == nil {
			return p, true, nil
		}
		if !errors.Is(err, ssm.ErrParameterNotFound) && !errors.Is(err, ssm.ErrParameterVersionNotFound) {
			return ssm.Parameter{}, false, err
		}
	}
	return ssm.Parameter{}, false, nil
}

// getParameterHistoryInput is the GetParameterHistory request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameterHistory.html.
type getParameterHistoryInput struct {
	MaxResults     *int    `json:"MaxResults"`
	Name           *string `json:"Name"`
	NextToken      string  `json:"NextToken"`
	WithDecryption bool    `json:"WithDecryption"`
}

// historyJSON is SSM's ParameterHistory.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterHistory.html.
type historyJSON struct {
	AllowedPattern   string     `json:"AllowedPattern,omitempty"`
	DataType         string     `json:"DataType"`
	Description      string     `json:"Description,omitempty"`
	KeyID            string     `json:"KeyId,omitempty"`
	Labels           []string   `json:"Labels"`
	LastModifiedDate float64    `json:"LastModifiedDate"`
	LastModifiedUser string     `json:"LastModifiedUser"`
	Name             string     `json:"Name"`
	Policies         []struct{} `json:"Policies"`
	Tier             string     `json:"Tier"`
	Type             string     `json:"Type"`
	Value            string     `json:"Value"`
	Version          int64      `json:"Version"`
}

type historyPage struct {
	NextToken  string        `json:"NextToken,omitempty"`
	Parameters []historyJSON `json:"Parameters"`
}

// getParameterHistory returns the retained versions of a parameter, oldest
// first, as the reference's example lists them.
func getParameterHistory(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in getParameterHistoryInput
	if err := decode(body, &in); err != nil {
		return err
	}
	var vs []ssm.Violation
	vs = rangeViolations(vs, in.MaxResults, "maxResults", 1, 50)
	if in.Name == nil {
		vs = append(vs, nullViolation("name"))
	} else {
		vs = lengthViolations(vs, *in.Name, "name", 1, 2048)
	}
	if err := validationErr(vs); err != nil {
		return err
	}
	name, sel, err := ssm.ParseReference(inv.Region, inv.AccountID, *in.Name)
	if err != nil {
		return storeError(err)
	}
	if sel != (ssm.Selector{}) {
		return errors.New(awserrors.ErrorSSMParameterNotFound)
	}
	page, err := pageRequest(OpGetParameterHistory, in.MaxResults, defaultHistoryResults, in.NextToken)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpGetParameterHistory, parameterARN(inv, name)); err != nil {
		return err
	}
	var from int64
	if page.From != "" {
		if from, err = strconv.ParseInt(page.From, 10, 64); err != nil {
			return awserrors.Errorf(awserrors.ErrorSSMInvalidNextToken, "The following token is invalid: %s.", in.NextToken)
		}
	}
	rows, next, err := d.Parameters.History(inv.Request.Context(), inv.AccountID, inv.Region, name, from, page.Limit)
	if err != nil {
		return storeError(err)
	}
	token := ""
	if next != 0 {
		token = paging.EncodeToken(OpGetParameterHistory, strconv.FormatInt(next, 10))
	}
	out := historyPage{NextToken: token, Parameters: make([]historyJSON, 0, len(rows))}
	for _, p := range rows {
		if in.WithDecryption {
			if p, err = d.decrypt(inv, p); err != nil {
				return err
			}
		}
		out.Parameters = append(out.Parameters, historyJSON{
			AllowedPattern: p.AllowedPattern, DataType: p.DataType, Description: p.Description, KeyID: p.KeyID,
			Labels: nonNil(p.Labels), LastModifiedDate: epochSeconds(p.LastModifiedDate), LastModifiedUser: p.LastModifiedUser,
			Name: p.Name, Policies: []struct{}{}, Tier: p.Tier, Type: p.Type, Value: p.Value, Version: p.Version,
		})
	}
	return writeJSON(w, out)
}

// describeParametersInput is the DescribeParameters request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DescribeParameters.html.
type describeParametersInput struct {
	Filters          []legacyFilterJSON `json:"Filters"`
	MaxResults       *int               `json:"MaxResults"`
	NextToken        string             `json:"NextToken"`
	ParameterFilters []filterJSON       `json:"ParameterFilters"`
	Shared           bool               `json:"Shared"`
}

// metadataJSON is SSM's ParameterMetadata.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterMetadata.html.
type metadataJSON struct {
	AllowedPattern   string     `json:"AllowedPattern,omitempty"`
	ARN              string     `json:"ARN"`
	DataType         string     `json:"DataType"`
	Description      string     `json:"Description,omitempty"`
	KeyID            string     `json:"KeyId,omitempty"`
	LastModifiedDate float64    `json:"LastModifiedDate"`
	LastModifiedUser string     `json:"LastModifiedUser"`
	Name             string     `json:"Name"`
	Policies         []struct{} `json:"Policies"`
	Tier             string     `json:"Tier"`
	Type             string     `json:"Type"`
	Version          int64      `json:"Version"`
}

type metadataPage struct {
	NextToken  string         `json:"NextToken,omitempty"`
	Parameters []metadataJSON `json:"Parameters"`
}

// describeParameters lists the caller's parameters in the Region that every
// filter matches, in name order. The deprecated Filters act as Equals filters
// alongside ParameterFilters.
func describeParameters(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in describeParametersInput
	if err := decode(body, &in); err != nil {
		return err
	}
	var vs []ssm.Violation
	vs = filterViolations(vs, "parameterFilters", in.ParameterFilters)
	vs = rangeViolations(vs, in.MaxResults, "maxResults", 1, 50)
	vs = legacyFilterViolations(vs, in.Filters)
	if err := validationErr(vs); err != nil {
		return err
	}
	if len(in.Filters) > 0 && len(in.ParameterFilters) > 0 {
		return validation("You can use either Filters or ParameterFilters in a single request.")
	}
	filters, err := checkFilters(in.ParameterFilters, describeFilters)
	if err != nil {
		return err
	}
	if err := checkDescribeFilters(filters); err != nil {
		return err
	}
	for _, f := range in.Filters {
		option := optionEquals
		if *f.Key == "Name" {
			option = optionBeginsWith
		}
		filters = append(filters, stringFilter{key: *f.Key, option: option, values: *f.Values})
	}
	page, err := pageRequest(OpDescribeParameters, in.MaxResults, defaultDescribeResults, in.NextToken)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpDescribeParameters, "*"); err != nil {
		return err
	}
	out := metadataPage{Parameters: []metadataJSON{}}
	if in.Shared {
		return writeJSON(w, out)
	}
	ctx := inv.Request.Context()
	listed, err := d.Parameters.List(ctx, inv.AccountID, inv.Region)
	if err != nil {
		return storeError(err)
	}
	var found []ssm.Parameter
	for _, p := range listed {
		ok, err := d.describeMatch(inv, p, filters)
		if err != nil {
			return err
		}
		if ok {
			found = append(found, p)
		}
	}
	rows, token := paging.Page(found, func(p ssm.Parameter) string { return p.Name }, page)
	out.NextToken = token
	for _, p := range rows {
		out.Parameters = append(out.Parameters, metadataJSON{
			AllowedPattern: p.AllowedPattern, ARN: parameterARN(inv, p.Name), DataType: p.DataType,
			Description: p.Description, KeyID: p.KeyID, LastModifiedDate: epochSeconds(p.LastModifiedDate),
			LastModifiedUser: p.LastModifiedUser, Name: p.Name, Policies: []struct{}{},
			Tier: p.Tier, Type: p.Type, Version: p.Version,
		})
	}
	return writeJSON(w, out)
}

// describeMatch reports whether p satisfies every filter.
func (d Deps) describeMatch(inv dispatch.Invocation, p ssm.Parameter, filters []stringFilter) (bool, error) {
	var tags map[string]string
	for _, f := range filters {
		var ok bool
		switch {
		case f.key == "Name":
			ok = f.matchesName(p.Name)
		case f.key == "Path":
			ok = f.underPath(p.Name)
		case f.key == "Type":
			ok = f.matches(p.Type)
		case f.key == "KeyId":
			ok = f.matches(p.KeyID)
		case f.key == "Tier":
			ok = f.matches(p.Tier)
		case f.key == "DataType":
			ok = f.matches(p.DataType)
		case strings.HasPrefix(f.key, "tag:"):
			if tags == nil {
				var err error
				if tags, err = d.Parameters.ListTags(inv.Request.Context(), inv.AccountID, inv.Region, p.Name); err != nil {
					if errors.Is(err, ssm.ErrParameterNotFound) {
						return false, nil
					}
					return false, storeError(err)
				}
				if tags == nil {
					tags = map[string]string{}
				}
			}
			v, has := tags[strings.TrimPrefix(f.key, "tag:")]
			ok = has && (len(f.values) == 0 || f.matches(v))
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}
