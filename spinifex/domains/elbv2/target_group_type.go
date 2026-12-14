package elbv2

import (
	"context"
	"errors"
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
)

// TargetGroupTypeSubject serves the target type of one target group, read by
// its ARN, so a caller that needs only the type does not list every group.
const TargetGroupTypeSubject = "elbv2.TargetGroupType"

// TargetGroupTypeInput names the target group; the account comes from the
// message header.
type TargetGroupTypeInput struct {
	TargetGroupArn string `json:"target_group_arn"`
}

// TargetGroupTypeOutput carries the target group's targetType (ip or instance).
type TargetGroupTypeOutput struct {
	TargetType string `json:"target_type"`
}

// TargetGroupType reads one target group of the account by ARN. An unknown,
// malformed or other-account ARN is TargetGroupNotFound.
func (s *ELBv2ServiceImpl) TargetGroupType(ctx context.Context, input *TargetGroupTypeInput, accountID string) (*TargetGroupTypeOutput, error) {
	if input == nil || input.TargetGroupArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	tg, err := s.store.GetTargetGroupByArn(ctx, input.TargetGroupArn)
	if err != nil {
		slog.ErrorContext(ctx, "TargetGroupType: failed to read target group", "arn", input.TargetGroupArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if tg == nil || tg.AccountID != accountID {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2TargetGroupNotFound, "One or more target groups not found")
	}
	return &TargetGroupTypeOutput{TargetType: tg.TargetType}, nil
}

// RequestTargetGroupType asks the ELBv2 daemon for a target group's type. No
// responder, a timeout or an error reply is an error, never an empty type.
func RequestTargetGroupType(ctx context.Context, nc *nats.Conn, accountID, tgArn string) (string, error) {
	out, err := natsmsg.NATSRequest[TargetGroupTypeOutput](ctx, nc, TargetGroupTypeSubject,
		&TargetGroupTypeInput{TargetGroupArn: tgArn}, defaultTimeout, accountID)
	if err != nil {
		return "", err
	}
	return out.TargetType, nil
}
