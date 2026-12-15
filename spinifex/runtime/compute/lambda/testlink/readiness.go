//go:build lambdatestlink

package testlink

import (
	"context"
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
)

// Readiness admits a function the test link can run, only while d serves the
// pinned image on the only node and Lambda can still assume its execution
// role, so no gateway or daemon is handed an Active function it cannot run.
func (d *Daemon) Readiness(imagePin string, nodes int) function.Readiness {
	return func(ctx context.Context, rec function.Record) error {
		if !validHandler(rec.Handler) {
			return notReady("The function cannot run here: test-link Lambda runs only a handler of 1 to 128 characters with no whitespace.")
		}
		if rec.Code.Size <= 0 || rec.Code.Size > MaxCodeBytes {
			return notReady("The function cannot run here: its code is larger than test-link Lambda accepts.")
		}
		if nodes != 1 {
			return notReady("The function cannot run here: test-link Lambda activates only on a single-node cluster.")
		}
		if !d.Serving() || d.Image == nil || d.Image.Digest != imagePin {
			return notReady(function.ReasonCreating)
		}
		return d.roleReady(ctx, rec)
	}
}

// roleReady fails a function whose execution role is definitively unusable and
// keeps it Pending while the role cannot be checked.
func (d *Daemon) roleReady(ctx context.Context, rec function.Record) error {
	if d.ExecutionRole == nil {
		return notReady(function.ReasonRoleUnchecked)
	}
	// The check's error can quote stored policy text, so it is not logged.
	answer, _ := d.ExecutionRole(ctx, rec.AccountID, rec.Role)
	switch answer {
	case stsdomain.RoleTrusted:
		return nil
	case stsdomain.RoleRefused:
		slog.Warn("Lambda test link: execution role refused before activation",
			"function_id", rec.FunctionID)
		return &function.ActivationFailedError{
			ReasonCode: function.ReasonCodeInsufficientRolePermissions,
			Reason:     function.ReasonRoleCannotBeAssumed,
		}
	default:
		slog.Warn("Lambda test link: execution role check incomplete; function stays Pending",
			"function_id", rec.FunctionID)
		return notReady(function.ReasonRoleUnchecked)
	}
}

// notReady is an unmet activation condition, worded as the StateReason.
type notReady string

func (n notReady) Error() string { return string(n) }
