package awsapi

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"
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
// reports them. That order was captured from real AWS in ap-southeast-2 on
// 2026-12-18 (account shown as 111122223333):
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/order --value v --type Bogus --tier Bogus --description "$(printf '%01025d' 0)"
//
// failed with:
//
//	3 validation errors detected: Value 'Bogus' at 'tier' failed to satisfy constraint: Member must satisfy enum value set: [Advanced, Intelligent-Tiering, Standard]; Value '000…000' at 'description' failed to satisfy constraint: Member must have length less than or equal to 1024; Value 'Bogus' at 'type' failed to satisfy constraint: Member must satisfy enum value set: [SecureString, StringList, String]
//
// The order is neither the request's nor alphabetical. It is the order a
// 16-bucket Java HashMap holds the members' names in, which also gives the
// value-before-key order AWS reports within a tag; see ssm.ValidationError.
// That accounts for every order captured, but it is an inference, not
// documentation. Members in one bucket keep the model's member order,
// provisionally until characterised against AWS: only value and
// allowedPattern, which no CLI request can break together, depend on it.
func (in putParameterInput) check() ([]ssm.Tag, error) {
	var vs []ssm.Violation
	vs = enumViolations(vs, in.Tier, "tier", "Advanced", "Intelligent-Tiering", "Standard")
	vs = lengthViolations(vs, in.DataType, "dataType", 0, 128)
	if in.Name == nil {
		vs = append(vs, nullViolation("name"))
	} else {
		vs = lengthViolations(vs, *in.Name, "name", 1, 2048)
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
	}
	vs = lengthViolations(vs, in.AllowedPattern, "allowedPattern", 0, 1024)
	tags := make([]ssm.Tag, 0, len(in.Tags))
	for i, t := range in.Tags {
		vs = append(vs, ssm.TagViolations(i, t.Key, t.Value)...)
		tags = append(tags, ssm.Tag{Key: deref(t.Key), Value: deref(t.Value)})
	}
	return tags, validationErr(vs)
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
		Type: in.Type, DataType: in.DataType, Tier: in.Tier, KeyID: deref(in.KeyID),
		Description: in.Description, AllowedPattern: in.AllowedPattern, Policies: deref(in.Policies),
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
	if err != nil {
		return storeError(err)
	}
	if in.WithDecryption {
		if p, err = d.Parameters.Decrypt(inv.AccountID, inv.Region, p); err != nil {
			return storeError(err)
		}
	}
	p.Name = name
	return writeJSON(w, getParameterOutput{Parameter: toParameterJSON(inv, p, sel)})
}

// toParameterJSON renders p as SSM's Parameter. Selector repeats the version
// or label the name selected, as ":1" or ":prod", and Name is the parameter's
// name even when the request gave its ARN. Both were captured from real AWS
// in ap-southeast-2 on 2026-12-18 (account shown as 111122223333):
//
//	aws ssm get-parameter --region ap-southeast-2 --name /test/sel:1
//	aws ssm get-parameter --region ap-southeast-2 --name arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/sel
//
// returned "Name": "/test/sel" with "Selector": ":1", and "Name": "/test/sel"
// with no Selector.
//
// For a root name, which SSM finds with or without its leading slash, Name is
// the form the request asked for, not the form the parameter was created
// with, so the handlers pass the requested name in p.Name. That was captured
// from real AWS in ap-southeast-2 on 2026-12-19:
//
//	aws ssm put-parameter --region ap-southeast-2 --name test-x --type String --value v
//	aws ssm get-parameter --region ap-southeast-2 --name test-x --query Parameter.Name
//	aws ssm get-parameter --region ap-southeast-2 --name /test-x --query Parameter.Name
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Name,Values=/test-x --query 'Parameters[].Name'
//
// returned "test-x", "/test-x" and ["test-x"]: DescribeParameters keeps the
// created form. GetParameters echoes too:
//
//	aws ssm put-parameter --region ap-southeast-2 --name test-y --type String --value v
//	aws ssm get-parameters --region ap-southeast-2 --names /test-y --query 'Parameters[].Name'
//	aws ssm get-parameters --region ap-southeast-2 --names test-y '/test/bad#'
//
// returned ["/test-y"], then test-y with "InvalidParameters": ["/test/bad#"]:
// a name with a bad character is listed as invalid rather than failing the
// request.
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
