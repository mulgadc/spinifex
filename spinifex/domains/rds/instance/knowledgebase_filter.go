package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// The metadata filter operators of a knowledge base query, as data. The agent
// turns the tree into a bound jsonpath value; no SQL text is sent.
const (
	KBFilterEquals             = "equals"
	KBFilterNotEquals          = "notEquals"
	KBFilterGreaterThan        = "greaterThan"
	KBFilterGreaterThanOrEqual = "greaterThanOrEquals"
	KBFilterLessThan           = "lessThan"
	KBFilterLessThanOrEqual    = "lessThanOrEquals"
	KBFilterIn                 = "in"
	KBFilterNotIn              = "notIn"
	KBFilterStartsWith         = "startsWith"
	KBFilterStringContains     = "stringContains"
	KBFilterListContains       = "listContains"
	KBFilterAndAll             = "andAll"
	KBFilterOrAll              = "orAll"
)

// Bounds on one filter. The agent holds the compiled predicate in one
// environment variable, so the encoded tree stays well under that cap.
const (
	MaxKBFilterDepth      = 8
	MaxKBFilterNodes      = 64
	MaxKBFilterBytes      = 8 * 1024
	MaxKBFilterListValues = 100
	MaxKBFilterKeyBytes   = 256
)

// KnowledgeBaseFilter is one node of a metadata filter: a leaf compares Key
// against Value under Op, and andAll or orAll combines Children. Value is a
// string, bool or number, a list of those for in and notIn, or a string for
// listContains.
type KnowledgeBaseFilter struct {
	Op       string                 `json:"op"`
	Key      string                 `json:"key,omitempty"`
	Value    any                    `json:"value,omitempty"`
	Children []*KnowledgeBaseFilter `json:"children,omitempty"`
}

// KnowledgeBaseFilterNumber returns v as a finite number, or false.
func KnowledgeBaseFilterNumber(v any) (float64, bool) {
	var n float64
	switch t := v.(type) {
	case float64:
		n = t
	case float32:
		n = float64(t)
	case int:
		n = float64(t)
	case int32:
		n = float64(t)
	case int64:
		n = float64(t)
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

// KnowledgeBaseFilterScalar reports whether v is a string, bool or finite number.
func KnowledgeBaseFilterScalar(v any) bool {
	switch v.(type) {
	case string, bool:
		return true
	}
	_, ok := KnowledgeBaseFilterNumber(v)
	return ok
}

// Validate checks the tree's shape and bounds. A nil filter is valid and means
// no filter.
func (f *KnowledgeBaseFilter) Validate() error {
	if f == nil {
		return nil
	}
	encoded, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("rds: knowledge base filter cannot be encoded: %w", err)
	}
	if len(encoded) > MaxKBFilterBytes {
		return fmt.Errorf("rds: knowledge base filter is %d bytes, limit %d", len(encoded), MaxKBFilterBytes)
	}
	nodes := 0
	return f.validate(1, &nodes)
}

func (f *KnowledgeBaseFilter) validate(depth int, nodes *int) error {
	if f == nil {
		return errors.New("rds: knowledge base filter has an empty node")
	}
	if depth > MaxKBFilterDepth {
		return fmt.Errorf("rds: knowledge base filter is nested deeper than %d", MaxKBFilterDepth)
	}
	*nodes++
	if *nodes > MaxKBFilterNodes {
		return fmt.Errorf("rds: knowledge base filter has more than %d nodes", MaxKBFilterNodes)
	}
	switch f.Op {
	case KBFilterAndAll, KBFilterOrAll:
		if f.Key != "" || f.Value != nil {
			return fmt.Errorf("rds: knowledge base filter %q takes children only", f.Op)
		}
		if len(f.Children) == 0 {
			return fmt.Errorf("rds: knowledge base filter %q needs at least one child", f.Op)
		}
		for _, child := range f.Children {
			if err := child.validate(depth+1, nodes); err != nil {
				return err
			}
		}
		return nil
	case KBFilterEquals, KBFilterNotEquals, KBFilterGreaterThan, KBFilterGreaterThanOrEqual,
		KBFilterLessThan, KBFilterLessThanOrEqual, KBFilterIn, KBFilterNotIn,
		KBFilterStartsWith, KBFilterStringContains, KBFilterListContains:
	default:
		return fmt.Errorf("rds: unknown knowledge base filter operator %q", f.Op)
	}
	if len(f.Children) != 0 {
		return fmt.Errorf("rds: knowledge base filter %q takes no children", f.Op)
	}
	if err := validateKBFilterKey(f.Key); err != nil {
		return fmt.Errorf("rds: knowledge base filter %q: %w", f.Op, err)
	}
	if err := f.validateValue(); err != nil {
		return fmt.Errorf("rds: knowledge base filter %q on %q: %w", f.Op, f.Key, err)
	}
	return nil
}

func validateKBFilterKey(key string) error {
	switch {
	case key == "":
		return errors.New("key is empty")
	case len(key) > MaxKBFilterKeyBytes:
		return fmt.Errorf("key is longer than %d bytes", MaxKBFilterKeyBytes)
	}
	return validateKBFilterText(key)
}

func validateKBFilterText(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("text is not valid UTF-8")
	}
	for _, r := range s {
		if r == 0 {
			return errors.New("text holds a NUL character")
		}
	}
	return nil
}

func (f *KnowledgeBaseFilter) validateValue() error {
	switch f.Op {
	case KBFilterGreaterThan, KBFilterGreaterThanOrEqual, KBFilterLessThan, KBFilterLessThanOrEqual:
		if _, ok := KnowledgeBaseFilterNumber(f.Value); !ok {
			return fmt.Errorf("value must be a finite number, got %T", f.Value)
		}
	case KBFilterStartsWith, KBFilterStringContains, KBFilterListContains:
		s, ok := f.Value.(string)
		if !ok {
			return fmt.Errorf("value must be a string, got %T", f.Value)
		}
		if s == "" {
			return errors.New("value is empty")
		}
		return validateKBFilterText(s)
	case KBFilterIn, KBFilterNotIn:
		list, ok := f.Value.([]any)
		if !ok {
			return fmt.Errorf("value must be a list, got %T", f.Value)
		}
		if len(list) == 0 || len(list) > MaxKBFilterListValues {
			return fmt.Errorf("list holds %d values, allowed 1..%d", len(list), MaxKBFilterListValues)
		}
		for _, item := range list {
			if err := validateKBFilterScalar(item); err != nil {
				return err
			}
		}
	default:
		return validateKBFilterScalar(f.Value)
	}
	return nil
}

func validateKBFilterScalar(v any) error {
	if !KnowledgeBaseFilterScalar(v) {
		return fmt.Errorf("value must be a string, bool or finite number, got %T", v)
	}
	if s, ok := v.(string); ok {
		return validateKBFilterText(s)
	}
	return nil
}
