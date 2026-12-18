package awsapi

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// labelsViolations appends the violations of a Labels list: one to ten labels
// of 1 to 100 characters. As for Names, a bad entry is one failure of the
// whole list; the wording is provisional until characterised against AWS.
func labelsViolations(vs []ssm.Violation, labels *[]string) []ssm.Violation {
	if labels == nil {
		return append(vs, nullViolation("labels"))
	}
	if n := len(*labels); n < 1 || n > 10 {
		limit := "less than or equal to 10"
		if n < 1 {
			limit = "greater than or equal to 1"
		}
		vs = append(vs, ssm.Violation{Value: "[" + strings.Join(*labels, ", ") + "]", Location: "labels", Constraint: "have length " + limit})
	}
	for _, l := range *labels {
		if n := utf8.RuneCountInString(l); n < 1 || n > 100 {
			return append(vs, ssm.Violation{Location: "labels", OmitValue: true,
				Constraint: "satisfy constraint: [Member must have length less than or equal to 100, Member must have length greater than or equal to 1]"})
		}
	}
	return vs
}

// labelInput is the LabelParameterVersion and UnlabelParameterVersion
// request. Name is a parameter name: the reference says an ARN is not
// accepted, so one is looked up as a name and not found, provisionally until
// characterised against AWS.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_LabelParameterVersion.html
// and https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_UnlabelParameterVersion.html.
type labelInput struct {
	Labels           *[]string `json:"Labels"`
	Name             *string   `json:"Name"`
	ParameterVersion *int64    `json:"ParameterVersion"`
}

// check returns the request's name, in the member order name, then labels;
// see putParameterInput.check. Unlabel also requires ParameterVersion, which
// falls between them.
func (in labelInput) check(versionRequired bool) (string, error) {
	var vs []ssm.Violation
	if in.Name == nil {
		vs = append(vs, nullViolation("name"))
	} else {
		vs = lengthViolations(vs, *in.Name, "name", 1, 2048)
	}
	if versionRequired && in.ParameterVersion == nil {
		vs = append(vs, nullViolation("parameterVersion"))
	}
	vs = labelsViolations(vs, in.Labels)
	if err := validationErr(vs); err != nil {
		return "", err
	}
	name, err := deletableName(*in.Name)
	if err != nil {
		return "", storeError(err)
	}
	return name, nil
}

type labelOutput struct {
	InvalidLabels    []string `json:"InvalidLabels"`
	ParameterVersion int64    `json:"ParameterVersion"`
}

// labelParameterVersion attaches the valid labels to a version, the latest
// when none is named, and reports the rest as InvalidLabels. InvalidLabels is
// sent as an empty array when every label is valid, provisionally until
// characterised against AWS.
func labelParameterVersion(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in labelInput
	if err := decode(body, &in); err != nil {
		return err
	}
	name, err := in.check(false)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpLabelParameterVersion, parameterARN(inv, name)); err != nil {
		return err
	}
	valid, invalid := ssm.CheckLabels(*in.Labels)
	var version int64
	if in.ParameterVersion != nil {
		version = *in.ParameterVersion
	}
	labelled, err := d.Parameters.Label(inv.Request.Context(), inv.AccountID, inv.Region, name, version, valid)
	if err != nil {
		return storeError(err)
	}
	return writeJSON(w, labelOutput{InvalidLabels: nonNil(invalid), ParameterVersion: labelled})
}

type unlabelOutput struct {
	InvalidLabels []string `json:"InvalidLabels"`
	RemovedLabels []string `json:"RemovedLabels"`
}

// unlabelParameterVersion detaches labels from a version, reporting those it
// did not carry as InvalidLabels. Both lists are sent as arrays, provisionally
// until characterised against AWS.
func unlabelParameterVersion(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in labelInput
	if err := decode(body, &in); err != nil {
		return err
	}
	name, err := in.check(true)
	if err != nil {
		return err
	}
	if err := authorize(inv, OpUnlabelParameterVersion, parameterARN(inv, name)); err != nil {
		return err
	}
	removed, invalid, err := d.Parameters.Unlabel(inv.Request.Context(), inv.AccountID, inv.Region, name, *in.ParameterVersion, *in.Labels)
	if err != nil {
		return storeError(err)
	}
	return writeJSON(w, unlabelOutput{InvalidLabels: nonNil(invalid), RemovedLabels: nonNil(removed)})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
