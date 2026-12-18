package awsapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// decodeGuardrailConfig decodes a CreateGuardrail or UpdateGuardrail body and
// refuses any member the SDK input shape lacks, at any depth. A plain decode
// would drop such a member, and the guardrail would ignore that setting.
func decodeGuardrailConfig(b []byte, input any) error {
	if len(b) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(input); err != nil {
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return awserrors.Errorf(awserrors.ErrorValidationException, "guardrail: field %s is not supported", field)
		}
		return errors.New(awserrors.ErrorValidationException)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New(awserrors.ErrorValidationException)
	}
	return nil
}
