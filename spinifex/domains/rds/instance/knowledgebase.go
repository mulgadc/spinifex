package instance

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// CommandKBCheckSchema asks the agent to check a customer's table against a
// knowledge base's field mapping. The agent runs it as the database role named
// after the knowledge base's execution role, and no SQL text crosses the channel.
const CommandKBCheckSchema = "kb-check-schema"

// Parameter names of the schema check.
const (
	CommandParamKBRole          = "KBRole"
	CommandParamKBDatabase      = "KBDatabase"
	CommandParamKBSchema        = "KBSchema"
	CommandParamKBTable         = "KBTable"
	CommandParamKBPrimaryKey    = "KBPrimaryKeyField"
	CommandParamKBVectorField   = "KBVectorField"
	CommandParamKBTextField     = "KBTextField"
	CommandParamKBMetadataField = "KBMetadataField"
	CommandParamKBDimension     = "KBDimension"
)

// The stable reasons an agent gives for refusing a knowledge base operation. The
// reply message is the code, optionally followed by ": " and a detail that names
// a field or type the customer can act on.
const (
	KBReasonRoleMissing       = "role-missing"
	KBReasonRoleRefused       = "role-refused"
	KBReasonDatabaseMissing   = "database-missing"
	KBReasonTableMissing      = "table-missing"
	KBReasonColumnMissing     = "column-missing"
	KBReasonDimensionMismatch = "dimension-mismatch"
	KBReasonTypeMismatch      = "type-mismatch"
)

// What a caller can map without parsing a message.
var (
	ErrKBRoleMissing       = errors.New("rds: the knowledge base database role does not exist")
	ErrKBRoleRefused       = errors.New("rds: the knowledge base database role is not allowed")
	ErrKBDatabaseMissing   = errors.New("rds: the knowledge base database does not exist")
	ErrKBTableMissing      = errors.New("rds: the knowledge base table is missing or not visible to the role")
	ErrKBColumnMissing     = errors.New("rds: a mapped knowledge base column is missing")
	ErrKBDimensionMismatch = errors.New("rds: the vector column dimension does not match the embedding model")
	ErrKBTypeMismatch      = errors.New("rds: a mapped knowledge base column has the wrong type")
)

var kbReasonErrors = map[string]error{
	KBReasonRoleMissing:       ErrKBRoleMissing,
	KBReasonRoleRefused:       ErrKBRoleRefused,
	KBReasonDatabaseMissing:   ErrKBDatabaseMissing,
	KBReasonTableMissing:      ErrKBTableMissing,
	KBReasonColumnMissing:     ErrKBColumnMissing,
	KBReasonDimensionMismatch: ErrKBDimensionMismatch,
	KBReasonTypeMismatch:      ErrKBTypeMismatch,
}

// KnowledgeBaseReason is the error an agent handler returns to refuse with a
// stable code.
type KnowledgeBaseReason struct {
	Code   string
	Detail string
}

func (r *KnowledgeBaseReason) Error() string {
	if r.Detail == "" {
		return r.Code
	}
	return r.Code + ": " + r.Detail
}

// KnowledgeBaseSchemaRequest names one customer table and how a knowledge base
// maps onto it. Schema defaults to public.
type KnowledgeBaseSchemaRequest struct {
	RoleName        string
	Database        string
	Schema          string
	Table           string
	PrimaryKeyField string
	VectorField     string
	TextField       string
	MetadataField   string
	Dimension       int
}

// MaxKBIdentifierBytes is the engine's identifier limit. A longer name would be
// truncated by the engine and could match a different object.
const MaxKBIdentifierBytes = 63

// Validate rejects a request the agent could not run faithfully.
func (r KnowledgeBaseSchemaRequest) Validate() error {
	for name, value := range map[string]string{
		"role": r.RoleName, "database": r.Database, "table": r.Table, "primary key field": r.PrimaryKeyField,
		"vector field": r.VectorField, "text field": r.TextField, "metadata field": r.MetadataField,
	} {
		if err := validateKBName(name, value); err != nil {
			return err
		}
	}
	if r.Schema != "" {
		if err := validateKBName("schema", r.Schema); err != nil {
			return err
		}
	}
	if r.Dimension < 1 || r.Dimension > 16000 {
		return fmt.Errorf("rds: knowledge base dimension %d is outside 1..16000", r.Dimension)
	}
	return nil
}

func validateKBName(what, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("rds: knowledge base %s is empty", what)
	case len(value) > MaxKBIdentifierBytes:
		return fmt.Errorf("rds: knowledge base %s is longer than %d bytes", what, MaxKBIdentifierBytes)
	case strings.ContainsRune(value, 0):
		return fmt.Errorf("rds: knowledge base %s contains a NUL byte", what)
	}
	return nil
}

// Parameters is the command form. Every field is a value the agent binds; none
// is SQL.
func (r KnowledgeBaseSchemaRequest) Parameters() []Parameter {
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	return []Parameter{
		{Name: CommandParamKBRole, Value: r.RoleName},
		{Name: CommandParamKBDatabase, Value: r.Database},
		{Name: CommandParamKBSchema, Value: schema},
		{Name: CommandParamKBTable, Value: r.Table},
		{Name: CommandParamKBPrimaryKey, Value: r.PrimaryKeyField},
		{Name: CommandParamKBVectorField, Value: r.VectorField},
		{Name: CommandParamKBTextField, Value: r.TextField},
		{Name: CommandParamKBMetadataField, Value: r.MetadataField},
		{Name: CommandParamKBDimension, Value: strconv.Itoa(r.Dimension)},
	}
}

// KnowledgeBaseSchemaRequestFrom reads the command form back on the agent and
// validates it.
func KnowledgeBaseSchemaRequestFrom(params map[string]string) (KnowledgeBaseSchemaRequest, error) {
	dimension, err := strconv.Atoi(params[CommandParamKBDimension])
	if err != nil {
		return KnowledgeBaseSchemaRequest{}, fmt.Errorf("rds: knowledge base dimension %q is not a number", params[CommandParamKBDimension])
	}
	req := KnowledgeBaseSchemaRequest{
		RoleName:        params[CommandParamKBRole],
		Database:        params[CommandParamKBDatabase],
		Schema:          params[CommandParamKBSchema],
		Table:           params[CommandParamKBTable],
		PrimaryKeyField: params[CommandParamKBPrimaryKey],
		VectorField:     params[CommandParamKBVectorField],
		TextField:       params[CommandParamKBTextField],
		MetadataField:   params[CommandParamKBMetadataField],
		Dimension:       dimension,
	}
	if req.Schema == "" {
		req.Schema = "public"
	}
	return req, req.Validate()
}

// CheckKnowledgeBaseSchema has the instance's agent check the customer's table as
// the database role named after the execution role. A refusal comes back as one
// of the ErrKB sentinels, wrapped with the agent's detail.
func (s *Service) CheckKnowledgeBaseSchema(ctx context.Context, accountID, dbInstanceIdentifier string, req KnowledgeBaseSchemaRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	_, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, CommandKBCheckSchema, req.Parameters())
	return mapKnowledgeBaseReason(err)
}

func mapKnowledgeBaseReason(err error) error {
	var failed *CommandFailedError
	if !errors.As(err, &failed) {
		return err
	}
	code, detail, _ := strings.Cut(failed.Message, ": ")
	sentinel, ok := kbReasonErrors[code]
	if !ok {
		return err
	}
	if detail == "" {
		return sentinel
	}
	return fmt.Errorf("%w: %s", sentinel, detail)
}
