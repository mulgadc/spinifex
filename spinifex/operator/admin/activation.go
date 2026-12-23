package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
)

// runActivation serves the activation actions for the super-admin account.
func (d Deps) runActivation(ctx context.Context, action string, args map[string]string) (any, error) {
	svc := d.Activation
	if svc == nil {
		slog.ErrorContext(ctx, "Activation: service not available", "action", action)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	var err error
	switch action {
	case "GetUpdateStatus":
		out, uerr := svc.UpdateStatus(ctx)
		if uerr == nil {
			return out, nil
		}
		err = uerr
	case "ActivateCluster":
		code, resend := args["Code"], args["Resend"] == "true"
		switch {
		case code != "" && resend:
			return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterCombination, "give Code or Resend, not both")
		case code != "":
			_, err = svc.SubmitCode(ctx, code, true)
		case resend:
			_, err = svc.Resend(ctx, true)
		default:
			return nil, awserrors.Errorf(awserrors.ErrorMissingParameter, "Code or Resend=true is required")
		}
	case "SetActivationEmail":
		email := args["Email"]
		if email == "" {
			return nil, awserrors.Errorf(awserrors.ErrorMissingParameter, "Email is required")
		}
		_, err = svc.SetEmail(ctx, email, true)
	}
	if err == nil {
		out, serr := svc.AdminStatus(ctx)
		if serr == nil {
			return out, nil
		}
		err = serr
	}
	return nil, activationError(ctx, action, err)
}

// activationError maps an activation error to the AWS error the CLI shows.
func activationError(ctx context.Context, action string, err error) error {
	status, msg := activation.ErrorStatus(err)
	switch status {
	case http.StatusBadRequest:
		return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "%s", msg)
	case http.StatusConflict:
		return awserrors.Errorf(awserrors.ErrorIncorrectState, "%s", msg)
	case http.StatusTooManyRequests:
		return awserrors.Errorf(awserrors.ErrorRequestLimitExceeded, "%s", msg)
	default:
		slog.WarnContext(ctx, "Activation: action failed", "action", action, "err", err)
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "%s", msg)
	}
}
