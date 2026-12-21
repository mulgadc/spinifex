package elbv2

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// attrPair is the internal key/value shape the generic attribute handlers work
// in, decoupled from the two near-identical SDK attribute types
// (*elbv2.TargetGroupAttribute and *elbv2.LoadBalancerAttribute).
type attrPair struct {
	Key   string
	Value string
}

// attrResource bundles the per-resource-type plumbing the generic Modify/
// Describe attribute handlers need, so the target-group and load-balancer
// paths share one implementation.
type attrResource[R any] struct {
	arn         string
	accountID   string
	opName      string // slog prefix / error context
	notFound    string // awserrors code returned for missing/cross-account
	fetch       func(string) (*R, error)
	save        func(*R) error
	accountIDOf func(*R) string
	defaults    func(*R) map[string]string
	// accepts overrides the known-key check, which otherwise uses defaults.
	accepts func(rec *R, key string) bool
	// unknownKey builds the error for a rejected key; nil means a bare ValidationError.
	unknownKey func(key string) error
	attrsOf    func(*R) map[string]string
	setAttrs   func(*R, map[string]string)
	// validate rejects a bad value for a known key before anything is stored.
	validate func(rec *R, key, value string) error
	// validateAll rejects a request whose keys conflict with each other.
	validateAll func(rec *R, pairs []attrPair) error
	// afterChange runs once the changed keys are persisted; its error fails the call.
	afterChange func(rec *R, changedKeys []string) error
}

// load fetches and authorises the record. An empty accountID is rejected
// explicitly so a direct NATS/internal caller cannot match a record whose
// AccountID is also empty.
func (r attrResource[R]) load() (*R, error) {
	rec, err := r.fetch(r.arn)
	if err != nil {
		slog.Error(r.opName+": failed to load record", "arn", r.arn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if rec == nil || r.accountID == "" || r.accountIDOf(rec) != r.accountID {
		return nil, errors.New(r.notFound)
	}
	return rec, nil
}

// modifyResourceAttributes validates and merges submitted attributes, persisting only
// on change. rawCount is pre-nil-filter count, used to distinguish "nothing sent"
// from "everything sent was invalid". It returns the submitted pairs and the full merged set.
func modifyResourceAttributes[R any](res attrResource[R], pairs []attrPair, rawCount int) (submitted, full []attrPair, err error) {
	if res.arn == "" {
		return nil, nil, errors.New(awserrors.ErrorMissingParameter)
	}
	rec, err := res.load()
	if err != nil {
		return nil, nil, err
	}

	accepts := func(k string) bool { _, ok := res.defaults(rec)[k]; return ok }
	if res.accepts != nil {
		accepts = func(k string) bool { return res.accepts(rec, k) }
	}
	attrs := res.attrsOf(rec)
	submitted = make([]attrPair, 0, len(pairs))
	var changed []string
	for _, p := range pairs {
		if !accepts(p.Key) {
			slog.Warn(res.opName+": rejecting unknown attribute key", "arn", res.arn, "key", p.Key)
			if res.unknownKey != nil {
				return nil, nil, res.unknownKey(p.Key)
			}
			return nil, nil, errors.New(awserrors.ErrorValidationError)
		}
		if res.validate != nil {
			if err := res.validate(rec, p.Key, p.Value); err != nil {
				slog.Warn(res.opName+": rejecting attribute value", "arn", res.arn, "key", p.Key)
				return nil, nil, err
			}
		}
	}
	if res.validateAll != nil {
		if err := res.validateAll(rec, pairs); err != nil {
			return nil, nil, err
		}
	}
	// The merge below mutates the record's own map, so it starts only once every
	// pair has passed validation.
	for _, p := range pairs {
		submitted = append(submitted, p)
		if existing, ok := attrs[p.Key]; ok && existing == p.Value {
			continue // value already matches stored — no mutation needed
		}
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[p.Key] = p.Value
		changed = append(changed, p.Key)
	}

	// Caller sent attributes but every one was dropped by nil filtering: surface
	// an error rather than a successful empty response the caller misreads as a
	// landed write.
	if rawCount > 0 && len(submitted) == 0 {
		slog.Warn(res.opName+": all submitted attributes were invalid", "arn", res.arn, "submitted_count", rawCount)
		return nil, nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}

	// Skip the NATS/KV write when nothing changed. Terraform re-applies the same
	// attribute set on every drift check, so this kills ~all Modify traffic
	// during steady state and narrows the read-modify-write race window.
	if len(changed) > 0 {
		res.setAttrs(rec, attrs)
		if err := res.save(rec); err != nil {
			slog.Error(res.opName+": failed to persist", "arn", res.arn, "err", err)
			return nil, nil, errors.New(awserrors.ErrorServerInternal)
		}
		if res.afterChange != nil {
			if err := res.afterChange(rec, changed); err != nil {
				return nil, nil, err
			}
		}
	}

	return submitted, mergedAttributes(res, rec), nil
}

// describeResourceAttributes returns the record's attributes merged over the
// per-type defaults, sorted by key for deterministic output (Terraform diffs
// and snapshot tests depend on stable ordering).
func describeResourceAttributes[R any](res attrResource[R]) ([]attrPair, error) {
	if res.arn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	rec, err := res.load()
	if err != nil {
		return nil, err
	}

	return mergedAttributes(res, rec), nil
}

// mergedAttributes returns rec's stored attributes over its defaults, sorted by key.
func mergedAttributes[R any](res attrResource[R], rec *R) []attrPair {
	merged := res.defaults(rec)
	maps.Copy(merged, res.attrsOf(rec))

	keys := slices.Sorted(maps.Keys(merged))
	out := make([]attrPair, 0, len(keys))
	for _, k := range keys {
		out = append(out, attrPair{Key: k, Value: merged[k]})
	}
	return out
}

// sdkAttrsIn converts an SDK attribute slice into internal pairs, dropping nil
// elements and elements with a nil Key/Value. Returns the cleaned pairs and the
// raw submitted count.
func sdkAttrsIn[A any](in []A, keyVal func(A) (*string, *string), arn, opName string) ([]attrPair, int) {
	out := make([]attrPair, 0, len(in))
	for _, a := range in {
		k, v := keyVal(a)
		if k == nil || v == nil {
			slog.Warn(opName+": skipping invalid attribute element", "arn", arn)
			continue
		}
		out = append(out, attrPair{Key: *k, Value: *v})
	}
	return out, len(in)
}

// sdkAttrsOut converts internal pairs back into a fresh SDK attribute slice via
// mk. Fresh strings are allocated (never aliasing caller input). Returns nil for
// an empty set to match AWS for resources with no submitted attributes.
func sdkAttrsOut[A any](pairs []attrPair, mk func(key, value string) A) []A {
	if len(pairs) == 0 {
		return nil
	}
	out := make([]A, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, mk(p.Key, p.Value))
	}
	return out
}

func (s *ELBv2ServiceImpl) tgAttrResource(ctx context.Context, arn, accountID, opName string) attrResource[TargetGroupRecord] {
	return attrResource[TargetGroupRecord]{
		arn:       arn,
		accountID: accountID,
		opName:    opName,
		notFound:  awserrors.ErrorELBv2TargetGroupNotFound,
		// fetch/save close over ctx: attrResource is consumed by the generic
		// attribute helpers, which have no context of their own to pass down.
		fetch: func(arn string) (*TargetGroupRecord, error) { return s.store.GetTargetGroupByArn(ctx, arn) },
		// CAS the attribute field alone: a whole-record Put here would discard
		// targets registered since fetch read this copy.
		save: func(tg *TargetGroupRecord) error {
			_, err := s.store.UpdateTargetGroupByArn(ctx, tg.TargetGroupArn, func(rec *TargetGroupRecord) (bool, error) {
				rec.Attributes = tg.Attributes
				return true, nil
			})
			return err
		},
		accountIDOf: func(r *TargetGroupRecord) string { return r.AccountID },
		defaults: func(r *TargetGroupRecord) map[string]string {
			return DefaultTargetGroupAttributes(r.Protocol, r.TargetType)
		},
		accepts: func(r *TargetGroupRecord, key string) bool {
			if r.Protocol == ProtocolGENEVE {
				return geneveTargetGroupAttributeDefaults[key] != ""
			}
			return targetGroupAttributeKeys[key]
		},
		validate: func(r *TargetGroupRecord, key, value string) error {
			if key == preserveClientIPKey && value == "false" && r.Protocol != ProtocolGENEVE && !tgPreservesClientIPAlways(r) {
				return s.checkOVNGroupInUse(ctx, r.TargetGroupArn)
			}
			if r.Protocol != ProtocolGENEVE {
				return nil
			}
			return validateGENEVEAttribute(key, value)
		},
		validateAll: func(r *TargetGroupRecord, pairs []attrPair) error {
			if r.Protocol != ProtocolGENEVE {
				return nil
			}
			return validateFailoverPair(pairs)
		},
		unknownKey: func(key string) error {
			return awserrors.Errorf(awserrors.ErrorValidationError, "Target group attribute key '%s' is not recognized", key)
		},
		attrsOf:  func(r *TargetGroupRecord) map[string]string { return r.Attributes },
		setAttrs: func(r *TargetGroupRecord, m map[string]string) { r.Attributes = m },
	}
}

func (s *ELBv2ServiceImpl) lbAttrResource(ctx context.Context, arn, accountID, opName string) attrResource[LoadBalancerRecord] {
	return attrResource[LoadBalancerRecord]{
		arn:       arn,
		accountID: accountID,
		opName:    opName,
		notFound:  awserrors.ErrorELBv2LoadBalancerNotFound,
		// See tgAttrResource: the generic helpers carry no context.
		fetch: func(arn string) (*LoadBalancerRecord, error) { return s.store.GetLoadBalancerByArn(ctx, arn) },
		// CAS the attribute field alone so a concurrent config re-render survives.
		save: func(lb *LoadBalancerRecord) error {
			_, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
				rec.Attributes = lb.Attributes
				return true, nil
			})
			return err
		},
		accountIDOf: func(r *LoadBalancerRecord) string { return r.AccountID },
		defaults:    func(r *LoadBalancerRecord) map[string]string { return DefaultLoadBalancerAttributes(r.Type) },
		unknownKey: func(key string) error {
			return awserrors.Errorf(awserrors.ErrorValidationError, "Load balancer attribute key '%s' is not recognized", key)
		},
		attrsOf:  func(r *LoadBalancerRecord) map[string]string { return r.Attributes },
		setAttrs: func(r *LoadBalancerRecord, m map[string]string) { r.Attributes = m },
		validate: func(_ *LoadBalancerRecord, key, value string) error { return validateLBAttribute(key, value) },
		afterChange: func(rec *LoadBalancerRecord, changed []string) error {
			return s.reRenderForAttributes(ctx, rec.LoadBalancerID, changed)
		},
	}
}

// validateLBAttribute checks the values of the load balancer attributes that
// shape the rendered configuration; other keys are stored as submitted.
const attrIdleTimeout = "idle_timeout.timeout_seconds"

func validateLBAttribute(key, value string) error {
	switch key {
	case AttrXFFHeaderProcessing:
		switch value {
		case XFFModeAppend, XFFModePreserve, XFFModeRemove:
			return nil
		}
		return awserrors.Errorf(awserrors.ErrorValidationError,
			"Invalid value '%s' for attribute '%s': must be one of append, preserve, remove", value, key)
	case AttrXFFClientPort:
		if value == "true" || value == "false" {
			return nil
		}
		return awserrors.Errorf(awserrors.ErrorValidationError,
			"Invalid value '%s' for attribute '%s': must be true or false", value, key)
	case attrIdleTimeout:
		// AWS words the numeric lower bound as a length, so this mirrors its text.
		if n, err := strconv.Atoi(value); value == "" || (err == nil && n < 1) {
			return awserrors.Errorf(awserrors.ErrorValidationError,
				"The value of '%s' cannot be less than 1 characters", key)
		}
	}
	return nil
}

// reRenderForAttributes regenerates the stored data-plane config when a changed
// attribute is one the config renders, so the change reaches the load balancer.
func (s *ELBv2ServiceImpl) reRenderForAttributes(ctx context.Context, lbID string, changed []string) error {
	if !slices.ContainsFunc(changed, func(k string) bool {
		return k == AttrXFFHeaderProcessing || k == AttrXFFClientPort
	}) {
		return nil
	}
	lb, err := s.store.GetLoadBalancer(ctx, lbID)
	if err != nil || lb == nil {
		slog.ErrorContext(ctx, "ModifyLoadBalancerAttributes: failed to re-read load balancer", "lbId", lbID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.updateStoredConfig(ctx, lb); err != nil {
		slog.ErrorContext(ctx, "ModifyLoadBalancerAttributes: failed to update config", "lbId", lbID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	return nil
}

func tgAttrKeyVal(a *elbv2.TargetGroupAttribute) (*string, *string) {
	if a == nil {
		return nil, nil
	}
	return a.Key, a.Value
}

func lbAttrKeyVal(a *elbv2.LoadBalancerAttribute) (*string, *string) {
	if a == nil {
		return nil, nil
	}
	return a.Key, a.Value
}

func mkTGAttr(key, value string) *elbv2.TargetGroupAttribute {
	return &elbv2.TargetGroupAttribute{Key: aws.String(key), Value: aws.String(value)}
}

func mkLBAttr(key, value string) *elbv2.LoadBalancerAttribute {
	return &elbv2.LoadBalancerAttribute{Key: aws.String(key), Value: aws.String(value)}
}

func (s *ELBv2ServiceImpl) ModifyTargetGroupAttributes(ctx context.Context, input *elbv2.ModifyTargetGroupAttributesInput, accountID string) (*elbv2.ModifyTargetGroupAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "ModifyTargetGroupAttributes"
	arn := aws.StringValue(input.TargetGroupArn)
	pairs, raw := sdkAttrsIn(input.Attributes, tgAttrKeyVal, arn, op)
	_, full, err := modifyResourceAttributes(s.tgAttrResource(ctx, arn, accountID, op), pairs, raw)
	if err != nil {
		return nil, err
	}
	return &elbv2.ModifyTargetGroupAttributesOutput{Attributes: sdkAttrsOut(full, mkTGAttr)}, nil
}

func (s *ELBv2ServiceImpl) DescribeTargetGroupAttributes(ctx context.Context, input *elbv2.DescribeTargetGroupAttributesInput, accountID string) (*elbv2.DescribeTargetGroupAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "DescribeTargetGroupAttributes"
	arn := aws.StringValue(input.TargetGroupArn)
	pairs, err := describeResourceAttributes(s.tgAttrResource(ctx, arn, accountID, op))
	if err != nil {
		return nil, err
	}
	return &elbv2.DescribeTargetGroupAttributesOutput{Attributes: sdkAttrsOut(pairs, mkTGAttr)}, nil
}

func (s *ELBv2ServiceImpl) ModifyLoadBalancerAttributes(ctx context.Context, input *elbv2.ModifyLoadBalancerAttributesInput, accountID string) (*elbv2.ModifyLoadBalancerAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "ModifyLoadBalancerAttributes"
	arn := aws.StringValue(input.LoadBalancerArn)
	pairs, raw := sdkAttrsIn(input.Attributes, lbAttrKeyVal, arn, op)
	_, full, err := modifyResourceAttributes(s.lbAttrResource(ctx, arn, accountID, op), pairs, raw)
	if err != nil {
		return nil, err
	}
	return &elbv2.ModifyLoadBalancerAttributesOutput{Attributes: sdkAttrsOut(full, mkLBAttr)}, nil
}

func (s *ELBv2ServiceImpl) DescribeLoadBalancerAttributes(ctx context.Context, input *elbv2.DescribeLoadBalancerAttributesInput, accountID string) (*elbv2.DescribeLoadBalancerAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "DescribeLoadBalancerAttributes"
	arn := aws.StringValue(input.LoadBalancerArn)
	pairs, err := describeResourceAttributes(s.lbAttrResource(ctx, arn, accountID, op))
	if err != nil {
		return nil, err
	}
	return &elbv2.DescribeLoadBalancerAttributesOutput{Attributes: sdkAttrsOut(pairs, mkLBAttr)}, nil
}
