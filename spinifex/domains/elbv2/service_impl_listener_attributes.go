package elbv2

import (
	"context"
	"errors"
	"strconv"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// DescribeListenerAttributesInput is the ELBv2 DescribeListenerAttributes request,
// defined here because aws-sdk-go v1's elbv2 package has no such shape.
type DescribeListenerAttributesInput struct {
	_           struct{} `type:"structure"`
	ListenerArn *string  `type:"string"`
}

// ListenerAttribute is one Key/Value listener attribute in the ELBv2 Query wire format.
type ListenerAttribute struct {
	_     struct{} `type:"structure"`
	Key   *string  `type:"string" xml:"Key"`
	Value *string  `type:"string" xml:"Value"`
}

// DescribeListenerAttributesOutput is the ELBv2 DescribeListenerAttributes response.
type DescribeListenerAttributesOutput struct {
	_          struct{}            `type:"structure"`
	Attributes []ListenerAttribute `locationName:"Attributes" locationNameList:"member" type:"list"`
}

// ModifyListenerAttributesInput is the ELBv2 ModifyListenerAttributes request.
type ModifyListenerAttributesInput struct {
	_           struct{}            `type:"structure"`
	ListenerArn *string             `type:"string"`
	Attributes  []ListenerAttribute `locationName:"Attributes" locationNameList:"member" type:"list"`
}

// ModifyListenerAttributesOutput is the ELBv2 ModifyListenerAttributes response.
type ModifyListenerAttributesOutput struct {
	_          struct{}            `type:"structure"`
	Attributes []ListenerAttribute `locationName:"Attributes" locationNameList:"member" type:"list"`
}

const (
	AttrListenerIdleTimeout      = "tcp.idle_timeout.seconds"
	AttrListenerResetOnIdle      = "send_tcp_reset.on_idle_timeout.enabled"
	listenerIdleTimeoutDefault   = "350"
	gatewayListenerIdleTimeoutLo = 60
	gatewayListenerIdleTimeoutHi = 6000
)

// listenerAttributeDefaults are the attributes AWS reports for a listener. Only
// a gateway listener stores them; a TCP listener reports its idle timeout.
func listenerAttributeDefaults(lb *LoadBalancerRecord, l *ListenerRecord) map[string]string {
	switch {
	case lb != nil && lb.Type == LoadBalancerTypeGateway:
		return map[string]string{AttrListenerIdleTimeout: listenerIdleTimeoutDefault, AttrListenerResetOnIdle: "false"}
	case l.Protocol == ProtocolTCP:
		return map[string]string{AttrListenerIdleTimeout: listenerIdleTimeoutDefault}
	}
	return map[string]string{}
}

// validateGatewayListenerAttribute checks one gateway listener value. A reset is
// refused until the node can send one.
func validateGatewayListenerAttribute(key, value string) error {
	switch key {
	case AttrListenerIdleTimeout:
		if n, err := strconv.Atoi(value); err != nil || n < gatewayListenerIdleTimeoutLo || n > gatewayListenerIdleTimeoutHi {
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' value '%s' must be between '%d-%d' inclusive",
				key, value, gatewayListenerIdleTimeoutLo, gatewayListenerIdleTimeoutHi)
		}
	case AttrListenerResetOnIdle:
		switch value {
		case "false":
		case "true":
			return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest, "Listener attribute key '%s' cannot be enabled in this release", key)
		default:
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' must be one of [true, false]", value)
		}
	}
	return nil
}

// gatewayIdleTimeout is the flow idle timeout in seconds a gateway listener sets.
func gatewayIdleTimeout(l *ListenerRecord) int {
	v := listenerIdleTimeoutDefault
	if s, ok := l.Attributes[AttrListenerIdleTimeout]; ok {
		v = s
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		n, _ = strconv.Atoi(listenerIdleTimeoutDefault)
	}
	return n
}

func (s *ELBv2ServiceImpl) listenerAttrResource(ctx context.Context, arn, accountID, opName string) attrResource[ListenerRecord] {
	// The owning load balancer is read once per call; nil means it is gone.
	cache := map[string]*LoadBalancerRecord{}
	lbOf := func(l *ListenerRecord) *LoadBalancerRecord {
		if lb, ok := cache[l.LoadBalancerArn]; ok {
			return lb
		}
		lb, _ := s.store.GetLoadBalancerByArn(ctx, l.LoadBalancerArn)
		cache[l.LoadBalancerArn] = lb
		return lb
	}
	isGateway := func(l *ListenerRecord) bool { lb := lbOf(l); return lb != nil && lb.Type == LoadBalancerTypeGateway }
	return attrResource[ListenerRecord]{
		arn:       arn,
		accountID: accountID,
		opName:    opName,
		notFound:  awserrors.ErrorELBv2ListenerNotFound,
		fetch:     func(arn string) (*ListenerRecord, error) { return s.store.GetListenerByArn(ctx, arn) },
		save: func(l *ListenerRecord) error {
			_, err := s.store.UpdateListener(ctx, l.ListenerID, func(rec *ListenerRecord) (bool, error) {
				rec.Attributes = l.Attributes
				return true, nil
			})
			return err
		},
		accountIDOf: func(l *ListenerRecord) string { return l.AccountID },
		defaults:    func(l *ListenerRecord) map[string]string { return listenerAttributeDefaults(lbOf(l), l) },
		validate: func(l *ListenerRecord, key, value string) error {
			if !isGateway(l) {
				return nil
			}
			return validateGatewayListenerAttribute(key, value)
		},
		unknownKey: func(key string) error {
			return awserrors.Errorf(awserrors.ErrorValidationError, "Listener attribute key '%s' is not recognized", key)
		},
		attrsOf:  func(l *ListenerRecord) map[string]string { return l.Attributes },
		setAttrs: func(l *ListenerRecord, m map[string]string) { l.Attributes = m },
		afterChange: func(l *ListenerRecord, _ []string) error {
			lb := lbOf(l)
			if lb == nil || lb.Type != LoadBalancerTypeGateway {
				return nil
			}
			return s.reRenderGateway(ctx, lb.LoadBalancerID)
		},
	}
}

func listenerAttrKeyVal(a ListenerAttribute) (*string, *string) { return a.Key, a.Value }

func mkListenerAttr(key, value string) ListenerAttribute {
	return ListenerAttribute{Key: aws.String(key), Value: aws.String(value)}
}

// ModifyListenerAttributes stores the attributes of a gateway listener. Other
// listeners do not store attributes; the gateway answers them itself.
func (s *ELBv2ServiceImpl) ModifyListenerAttributes(ctx context.Context, input *ModifyListenerAttributesInput, accountID string) (*ModifyListenerAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "ModifyListenerAttributes"
	arn := aws.StringValue(input.ListenerArn)
	pairs, raw := sdkAttrsIn(input.Attributes, listenerAttrKeyVal, arn, op)
	_, full, err := modifyResourceAttributes(s.listenerAttrResource(ctx, arn, accountID, op), pairs, raw)
	if err != nil {
		return nil, err
	}
	return &ModifyListenerAttributesOutput{Attributes: sdkAttrsOut(full, mkListenerAttr)}, nil
}

// DescribeListenerAttributes returns the listener's stored attributes over its defaults.
func (s *ELBv2ServiceImpl) DescribeListenerAttributes(ctx context.Context, input *DescribeListenerAttributesInput, accountID string) (*DescribeListenerAttributesOutput, error) {
	if input == nil {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	const op = "DescribeListenerAttributes"
	pairs, err := describeResourceAttributes(s.listenerAttrResource(ctx, aws.StringValue(input.ListenerArn), accountID, op))
	if err != nil {
		return nil, err
	}
	out := sdkAttrsOut(pairs, mkListenerAttr)
	if out == nil {
		out = []ListenerAttribute{}
	}
	return &DescribeListenerAttributesOutput{Attributes: out}, nil
}
