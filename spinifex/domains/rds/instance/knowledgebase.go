package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"strconv"
	"strings"
	"time"
)

// CheckKnowledgeBaseSchema has the instance's agent check the customer's table as
// the database role named after the execution role. A refusal comes back as one
// of the ErrKB sentinels, wrapped with the agent's detail.
func (s *Service) CheckKnowledgeBaseSchema(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsv1.KnowledgeBaseSchemaRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	_, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, rdsv1.CommandKBCheckSchema, req.Parameters())
	return mapKnowledgeBaseReason(err)
}

func mapKnowledgeBaseReason(err error) error {
	var failed *CommandFailedError
	if !errors.As(err, &failed) {
		return err
	}
	if mapped := rdsv1.WrapReason(failed.Message); mapped != nil {
		return mapped
	}
	return err
}

// WriteKnowledgeBaseChunks has the agent store all rows of one document and
// returns how many it stored. The rows go in batches that each fit one command,
// and the first batch removes the object's earlier rows when Replace is set. The
// first failed batch ends the write with its error, so the caller retries the
// whole object. Refusals map to the ErrKB sentinels as for the schema check.
func (s *Service) WriteKnowledgeBaseChunks(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsv1.KnowledgeBaseWriteRequest) (int, error) {
	batches, err := splitKnowledgeBaseWrite(req)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, batch := range batches {
		written, err := s.writeKnowledgeBaseBatch(ctx, accountID, dbInstanceIdentifier, batch)
		total += written
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// writeKnowledgeBaseBatch sends one request that fits one command.
func (s *Service) writeKnowledgeBaseBatch(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsv1.KnowledgeBaseWriteRequest) (int, error) {
	if err := req.Validate(); err != nil {
		return 0, err
	}
	params, err := req.Parameters()
	if err != nil {
		return 0, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, rdsv1.CommandKBWriteChunks, params)
	if err != nil {
		return 0, mapKnowledgeBaseReason(err)
	}
	written, convErr := strconv.Atoi(strings.TrimSpace(reply.Message))
	if convErr != nil {
		return 0, fmt.Errorf("rds: the agent reported an unreadable row count %q", reply.Message)
	}
	if written != len(req.Rows) {
		return written, fmt.Errorf("rds: the agent stored %d of %d rows", written, len(req.Rows))
	}
	return written, nil
}

// splitKnowledgeBaseWrite cuts a write into requests whose encoded command stays
// under MaxVectorRequestBytes, in row order. Only the first keeps Replace: the
// later ones add to what it wrote, so the rows of the object are not removed
// twice. Each request is its own transaction, so a failure part-way leaves the
// object partly written until the caller retries the whole object.
func splitKnowledgeBaseWrite(req rdsv1.KnowledgeBaseWriteRequest) ([]rdsv1.KnowledgeBaseWriteRequest, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	empty := req
	empty.Rows = nil
	params, err := empty.Parameters()
	if err != nil {
		return nil, err
	}
	base, err := encodedCommandSize(params)
	if err != nil {
		return nil, err
	}
	// Slack for the envelope fields that vary: the replace flag, the budget digits.
	room := MaxVectorRequestBytes - base - 64
	if len(req.Rows) == 0 {
		return []rdsv1.KnowledgeBaseWriteRequest{req}, nil
	}

	var out []rdsv1.KnowledgeBaseWriteRequest
	current := req
	current.Rows = nil
	used := 0
	flush := func() {
		if len(current.Rows) > 0 {
			out = append(out, current)
		}
		current = req
		current.Replace = false
		current.Rows = nil
		used = 0
	}
	for _, row := range req.Rows {
		size, err := encodedRowSize(row)
		if err != nil {
			return nil, err
		}
		if size > room {
			return nil, fmt.Errorf("%w: row %q needs %d bytes, room for %d", rdsv1.ErrVectorRequestTooLarge, row.PK, size, room)
		}
		if used+size > room || len(current.Rows) >= rdsv1.MaxKBWriteRows {
			flush()
		}
		current.Rows = append(current.Rows, row)
		used += size
	}
	flush()
	return out, nil
}

// The size the command takes on the bus with these parameters and no rows, with
// the envelope fields at their widest.
func encodedCommandSize(params []Parameter) (int, error) {
	now := time.Now().UTC()
	data, err := json.Marshal(Command{
		CommandID: "00000000-0000-0000-0000-000000000000", Type: rdsv1.CommandKBWriteChunks, Parameters: params,
		IssuedAt: &now, RemainingBudgetMs: vectorCommandTimeout.Milliseconds(), Lane: rdsv1.CommandLaneVector,
	})
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

// A row's share of the command: its JSON sits inside a string parameter, so its
// quotes and backslashes are escaped again, plus the comma between rows.
func encodedRowSize(row rdsv1.KnowledgeBaseRow) (int, error) {
	inner, err := json.Marshal(row)
	if err != nil {
		return 0, fmt.Errorf("rds: encode knowledge base row %q: %w", row.PK, err)
	}
	outer, err := json.Marshal(string(inner))
	if err != nil {
		return 0, err
	}
	return len(outer) - 2 + 1, nil
}

// RemoveKnowledgeBaseSource has the agent delete one batch of a data source's rows
// and returns how many it deleted and whether more remain. The caller repeats
// until more is false. Refusals map to the ErrKB sentinels as for the schema check.
func (s *Service) RemoveKnowledgeBaseSource(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsv1.KnowledgeBaseRemoveRequest) (int, bool, error) {
	if err := req.Validate(); err != nil {
		return 0, false, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, rdsv1.CommandKBRemoveSource, req.Parameters())
	if err != nil {
		return 0, false, mapKnowledgeBaseReason(err)
	}
	var result rdsv1.KnowledgeBaseRemoveResult
	if err := json.Unmarshal([]byte(reply.Message), &result); err != nil || result.Removed < 0 {
		return 0, false, fmt.Errorf("rds: the agent reported an unreadable removal result %q", reply.Message)
	}
	return result.Removed, result.More, nil
}

// QueryKnowledgeBase has the agent run the similarity search as the execution
// role's database role and returns the rows, nearest first. A result that would
// not fit one reply fails with rdsv1.ErrKBReplyTooLarge and is never cut short.
func (s *Service) QueryKnowledgeBase(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsv1.KnowledgeBaseQueryRequest) ([]rdsv1.KnowledgeBaseQueryResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	params, err := req.Parameters()
	if err != nil {
		return nil, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, rdsv1.CommandKBQuery, params)
	if err != nil {
		return nil, mapKnowledgeBaseReason(err)
	}
	var results []rdsv1.KnowledgeBaseQueryResult
	if err := json.Unmarshal([]byte(reply.Message), &results); err != nil {
		return nil, fmt.Errorf("rds: the agent reported an unreadable query result: %w", err)
	}
	if len(results) > req.NumberOfResults {
		return nil, fmt.Errorf("rds: the agent returned %d rows for a request of %d", len(results), req.NumberOfResults)
	}
	return results, nil
}
