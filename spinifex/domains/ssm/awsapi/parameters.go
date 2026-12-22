package awsapi

import (
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// keyIDPatternText is the pattern the PutParameter reference gives KeyId.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
const keyIDPatternText = `^([a-zA-Z0-9:/_-]+)$`

var keyIDPattern = regexp.MustCompile(keyIDPatternText)

type tagJSON struct {
	Key   *string `json:"Key"`
	Value *string `json:"Value"`
}

// putParameterInput is the PutParameter request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
type putParameterInput struct {
	AllowedPattern string    `json:"AllowedPattern"`
	DataType       string    `json:"DataType"`
	Description    string    `json:"Description"`
	KeyID          *string   `json:"KeyId"`
	Name           *string   `json:"Name"`
	Overwrite      bool      `json:"Overwrite"`
	Policies       *string   `json:"Policies"`
	Tags           []tagJSON `json:"Tags"`
	Tier           string    `json:"Tier"`
	Type           string    `json:"Type"`
	Value          *string   `json:"Value"`
}

type putParameterOutput struct {
	Tier    string `json:"Tier"`
	Version int64  `json:"Version"`
}

// check returns the shape constraints the request breaks, in the order AWS
// reports them.
func (in putParameterInput) check() ([]ssm.Tag, error) {
	var vs []ssm.Violation
	vs = enumViolations(vs, in.Tier, "tier", "Advanced", "Intelligent-Tiering", "Standard")
	vs = lengthViolations(vs, in.DataType, "dataType", 0, 128)
	if in.Name == nil {
		vs = append(vs, nullViolation("name"))
	} else {
		vs = lengthViolations(vs, *in.Name, "name", 1, math.MaxInt)
	}
	if in.Policies != nil {
		vs = lengthViolations(vs, *in.Policies, "policies", 1, 4096)
	}
	vs = lengthViolations(vs, in.Description, "description", 0, 1024)
	if in.KeyID != nil {
		if !keyIDPattern.MatchString(*in.KeyID) {
			vs = append(vs, ssm.Violation{Value: *in.KeyID, Location: "keyId", Constraint: "satisfy regular expression pattern: " + keyIDPatternText})
		}
		vs = lengthViolations(vs, *in.KeyID, "keyId", 1, 256)
	}
	vs = enumViolations(vs, in.Type, "type", "SecureString", "StringList", "String")
	if in.Value == nil {
		vs = append(vs, nullViolation("value"))
	} else if *in.Value == "" {
		vs = append(vs, ssm.Violation{Location: "value", OmitValue: true, Constraint: "have length greater than or equal to 1"})
	}
	vs = lengthViolations(vs, in.AllowedPattern, "allowedPattern", 0, 1024)
	tags := make([]ssm.Tag, 0, len(in.Tags))
	for i, t := range in.Tags {
		vs = append(vs, ssm.TagViolations(i, t.Key, t.Value)...)
		tags = append(tags, ssm.Tag{Key: deref(t.Key), Value: deref(t.Value)})
	}
	if err := validationErr(vs); err != nil {
		return nil, err
	}
	return tags, in.checkSupported()
}

// maxValueLength is the longest Standard-tier value, in characters.
const maxValueLength = 4096

const valueTooLongMessage = "Standard tier parameters support a maximum parameter value of 4096 characters. To create a larger parameter value, upgrade the parameter to use the advanced-parameter tier. For more information, see https://docs.aws.amazon.com/systems-manager/latest/userguide/parameter-store-advanced-parameters.html"

// checkSupported refuses what this service does not implement, so that no
// parameter is stored with a property that is not honoured.
func (in putParameterInput) checkSupported() error {
	switch {
	case in.Policies != nil:
		return awserrors.Errorf(awserrors.ErrorSSMInvalidPolicyTypeException, "Parameter policies are not supported.")
	case in.Tier == "Advanced":
		return validation("The Advanced parameter tier is not supported.")
	case in.DataType == "aws:ec2:image", in.DataType == "aws:ssm:integration":
		return validation("The data type " + in.DataType + " is not supported.")
	case in.DataType != "" && in.DataType != "text":
		return validation("The following data type is not supported: " + in.DataType + ". (Data type names are all lowercase.)")
	case utf8.RuneCountInString(*in.Value) > maxValueLength:
		return validation(valueTooLongMessage)
	}
	return nil
}

func putParameter(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in putParameterInput
	if err := decode(body, &in); err != nil {
		return err
	}
	tags, err := in.check()
	if err != nil {
		return err
	}
	name, err := ssm.CheckName(inv.Region, inv.AccountID, *in.Name)
	if err != nil {
		return storeError(err)
	}
	if err := authorize(inv, OpPutParameter, parameterARN(inv, name)); err != nil {
		return err
	}
	actor, err := inv.Actor()
	if err != nil {
		return errors.New(awserrors.ErrorSSMInternalServerError)
	}
	p, err := d.Parameters.Put(inv.Request.Context(), ssm.PutRequest{
		Account: inv.AccountID, Region: inv.Region, Name: name,
		Type: in.Type, KeyID: deref(in.KeyID),
		Description: in.Description, AllowedPattern: in.AllowedPattern,
		Value: *in.Value, User: actor.CallerARN, Overwrite: in.Overwrite, Tags: tags,
	})
	if errors.Is(err, ssm.ErrInvalidKeyID) {
		return awserrors.Errorf(awserrors.ErrorSSMInvalidKeyID, "%s",
			ssm.InvalidKeyIDMessage(inv.AccountID, inv.Region, deref(in.KeyID), uuid.NewV4().String()))
	}
	if err != nil {
		return storeError(err)
	}
	return writeJSON(w, putParameterOutput{Tier: p.Tier, Version: p.Version})
}

// getParameterInput is the GetParameter request.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameter.html.
type getParameterInput struct {
	Name           *string `json:"Name"`
	WithDecryption bool    `json:"WithDecryption"`
}

// parameterJSON is SSM's Parameter shape.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Parameter.html.
type parameterJSON struct {
	ARN              string  `json:"ARN"`
	DataType         string  `json:"DataType"`
	LastModifiedDate float64 `json:"LastModifiedDate"`
	Name             string  `json:"Name"`
	Selector         string  `json:"Selector,omitempty"`
	Type             string  `json:"Type"`
	Value            string  `json:"Value"`
	Version          int64   `json:"Version"`
}

type getParameterOutput struct {
	Parameter parameterJSON `json:"Parameter"`
}

func getParameter(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error {
	var in getParameterInput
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
	name, sel, err := ssm.ParseReference(inv.Region, inv.AccountID, *in.Name)
	if err != nil {
		return storeError(err)
	}
	if err := authorize(inv, OpGetParameter, parameterARN(inv, name)); err != nil {
		return err
	}
	ctx := inv.Request.Context()
	p, err := d.Parameters.Get(ctx, inv.AccountID, inv.Region, name, sel)
	if errors.Is(err, ssm.ErrParameterVersionNotFound) {
		return versionNotFound(name, sel)
	}
	if err != nil {
		return storeError(err)
	}
	if in.WithDecryption {
		if p, err = d.decrypt(inv, p); err != nil {
			return err
		}
	}
	p.Name = name
	return writeJSON(w, getParameterOutput{Parameter: toParameterJSON(inv, p, sel)})
}

func versionNotFound(name string, sel ssm.Selector) error {
	if sel.Label != "" {
		return awserrors.Errorf(awserrors.ErrorSSMParameterVersionNotFound,
			"Systems Manager could not find a version of %s that has the specified label, %s. Verify the parameter label and try again.", name, sel.Label)
	}
	return awserrors.Errorf(awserrors.ErrorSSMParameterVersionNotFound,
		"Systems Manager could not find version %d of %s. Verify the version and try again.", sel.Version, name)
}

// toParameterJSON renders p as SSM's Parameter. Selector repeats the version
// or label the name selected, as ":1" or ":prod", and Name is the parameter's
// name even when the request gave its ARN.
func toParameterJSON(inv dispatch.Invocation, p ssm.Parameter, sel ssm.Selector) parameterJSON {
	out := parameterJSON{
		ARN:              parameterARN(inv, p.Name),
		DataType:         p.DataType,
		LastModifiedDate: epochSeconds(p.LastModifiedDate),
		Name:             p.Name,
		Type:             p.Type,
		Value:            p.Value,
		Version:          p.Version,
	}
	switch {
	case sel.Label != "":
		out.Selector = ":" + sel.Label
	case sel.Version != 0:
		out.Selector = ":" + strconv.FormatInt(sel.Version, 10)
	}
	return out
}

// epochSeconds is a timestamp as JSON 1.1 sends one: seconds since the epoch,
// to the millisecond.
func epochSeconds(t time.Time) float64 {
	return float64(t.UnixMilli()) / 1000
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
