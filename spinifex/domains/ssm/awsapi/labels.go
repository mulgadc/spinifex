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
// whole list; that wording is provisional until characterised against AWS.
// The wording for a list of the wrong size was captured from real AWS in
// ap-southeast-2 on 2026-12-19:
//
//	aws ssm label-parameter-version --region ap-southeast-2 --name /test/l --labels a b c d e f g h i j k
//
// failed with:
//
//	1 validation error detected: Value '[a, b, c, d, e, f, g, h, i, j, k]' at 'labels' failed to satisfy constraint: Member must have length less than or equal to 10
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
// request. Name is a parameter name: an ARN is refused with
// ARNNotSupportedMessage, as DeleteParameter refuses one. That was captured
// for LabelParameterVersion from real AWS in ap-southeast-2 on 2026-12-19
// (account shown as 111122223333):
//
//	aws ssm label-parameter-version --region ap-southeast-2 --name arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/l --labels viaarn
//
// failed with:
//
//	An error occurred (ValidationException) when calling the
//	LabelParameterVersion operation: Parameter ARN is not supported for this
//	operation.
//
// UnlabelParameterVersion refuses one the same way:
//
//	aws ssm unlabel-parameter-version --region ap-southeast-2 --name arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/p/01 --parameter-version 1 --labels cur
//
// failed with the same ValidationException and message.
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
	if strings.HasPrefix(name, "arn:") {
		return "", validation(ARNNotSupportedMessage)
	}
	return name, nil
}

type labelOutput struct {
	InvalidLabels    []string `json:"InvalidLabels"`
	ParameterVersion int64    `json:"ParameterVersion"`
}

// labelParameterVersion attaches the valid labels to a version, the latest
// when none is named, and reports the rest as InvalidLabels. InvalidLabels is
// sent as an empty array when every label is valid. Both were captured from
// real AWS in ap-southeast-2 on 2026-12-19, with /test/l at version 2:
//
//	aws ssm label-parameter-version --region ap-southeast-2 --name /test/l --labels prod
//	aws ssm label-parameter-version --region ap-southeast-2 --name /test/l --labels 1bad awsx ok
//
// returned {"InvalidLabels": [], "ParameterVersion": 2}, then
// {"InvalidLabels": ["1bad", "awsx"], "ParameterVersion": 2}.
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
// did not carry as InvalidLabels. Captured from real AWS in ap-southeast-2 on
// 2026-12-19, with prod on version 2:
//
//	aws ssm unlabel-parameter-version --region ap-southeast-2 --name /test/l --parameter-version 2 --labels prod nope
//
// returned {"RemovedLabels": ["prod"], "InvalidLabels": ["nope"]}. Either
// list is sent as an empty array when it has nothing, provisionally until
// characterised against AWS, as LabelParameterVersion sends InvalidLabels.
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
