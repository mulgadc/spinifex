package elbv2

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// listenerCertsToSDK renders stored listener certificates as SDK certificates.
func listenerCertsToSDK(certs []ListenerCertificate) []*elbv2.Certificate {
	out := make([]*elbv2.Certificate, 0, len(certs))
	for _, c := range certs {
		out = append(out, &elbv2.Certificate{
			CertificateArn: aws.String(c.CertificateArn),
			IsDefault:      aws.Bool(c.IsDefault),
		})
	}
	return out
}

// AddListenerCertificates attaches additional (SNI) certificates to a secure listener.
// Added certificates are non-default; re-adding an existing certificate is a no-op.
// The response lists only the requested certificate, as AWS does.
func (s *ELBv2ServiceImpl) AddListenerCertificates(ctx context.Context, input *elbv2.AddListenerCertificatesInput, accountID string) (*elbv2.AddListenerCertificatesOutput, error) {
	if input == nil || input.ListenerArn == nil || *input.ListenerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.Certificates) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.Certificates) > 1 {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "Up to '1' certificate ARNs can be specified, but '%d' were specified", len(input.Certificates))
	}

	listener, err := s.store.GetListenerByArn(ctx, *input.ListenerArn)
	if err != nil {
		slog.ErrorContext(ctx, "AddListenerCertificates: failed to get listener", "arn", *input.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if listener == nil || listener.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2ListenerNotFound)
	}
	if !protocolRequiresCert(listener.Protocol) {
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "A certificate cannot be specified for %s listeners", listener.Protocol)
	}

	updated := *listener
	certs := append([]ListenerCertificate(nil), updated.Certificates...)
	seen := make(map[string]bool, len(certs))
	for _, c := range certs {
		seen[c.CertificateArn] = true
	}
	for _, c := range input.Certificates {
		if c == nil || c.CertificateArn == nil || *c.CertificateArn == "" {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		if seen[*c.CertificateArn] {
			continue
		}
		certs = append(certs, ListenerCertificate{CertificateArn: *c.CertificateArn, IsDefault: false})
		seen[*c.CertificateArn] = true
	}
	updated.Certificates = certs
	added := []ListenerCertificate{{CertificateArn: *input.Certificates[0].CertificateArn}}

	if err := s.validateListenerCerts(ctx, certs, accountID); err != nil {
		return nil, err
	}

	// Snapshot cert usage before persisting so the InUseBy index can be
	// reconciled against it once the added certs are in the store.
	certsBefore, certsBeforeErr := s.certsUsedByLB(ctx, listener.LoadBalancerArn)
	if certsBeforeErr != nil {
		slog.ErrorContext(ctx, "AddListenerCertificates: failed to snapshot cert usage", "lbArn", listener.LoadBalancerArn, "err", certsBeforeErr)
	}

	if err := s.store.PutListener(ctx, &updated); err != nil {
		slog.ErrorContext(ctx, "AddListenerCertificates: failed to persist record", "listenerId", updated.ListenerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.syncCertInUseIndex(ctx, listener.LoadBalancerArn, certsBefore)

	// The SNI set lives in the rendered config, so persisting the listener is
	// only half the change: without this the certificate never reaches HAProxy.
	if err := s.reloadListenerLB(ctx, &updated); err != nil {
		return nil, err
	}

	return &elbv2.AddListenerCertificatesOutput{
		Certificates: listenerCertsToSDK(added),
	}, nil
}

// RemoveListenerCertificates detaches certificates from a listener by ARN. The
// default certificate cannot be removed. Removing an absent certificate is a
// no-op (idempotent).
func (s *ELBv2ServiceImpl) RemoveListenerCertificates(ctx context.Context, input *elbv2.RemoveListenerCertificatesInput, accountID string) (*elbv2.RemoveListenerCertificatesOutput, error) {
	if input == nil || input.ListenerArn == nil || *input.ListenerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.Certificates) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	listener, err := s.store.GetListenerByArn(ctx, *input.ListenerArn)
	if err != nil {
		slog.ErrorContext(ctx, "RemoveListenerCertificates: failed to get listener", "arn", *input.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if listener == nil || listener.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2ListenerNotFound)
	}

	remove := make(map[string]bool, len(input.Certificates))
	for _, c := range input.Certificates {
		if c == nil || c.CertificateArn == nil || *c.CertificateArn == "" {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		remove[*c.CertificateArn] = true
	}

	updated := *listener
	kept := make([]ListenerCertificate, 0, len(updated.Certificates))
	for _, c := range updated.Certificates {
		if remove[c.CertificateArn] {
			if c.IsDefault {
				// The default certificate is managed via the listener itself.
				return nil, awserrors.Errorf(awserrors.ErrorOperationNotPermitted, "Default certificate cannot be removed")
			}
			continue
		}
		kept = append(kept, c)
	}
	updated.Certificates = kept

	// Snapshot cert usage before persisting so the InUseBy index can be
	// reconciled against it once the removed certs are gone from the store.
	certsBefore, certsBeforeErr := s.certsUsedByLB(ctx, listener.LoadBalancerArn)
	if certsBeforeErr != nil {
		slog.ErrorContext(ctx, "RemoveListenerCertificates: failed to snapshot cert usage", "lbArn", listener.LoadBalancerArn, "err", certsBeforeErr)
	}

	if err := s.store.PutListener(ctx, &updated); err != nil {
		slog.ErrorContext(ctx, "RemoveListenerCertificates: failed to persist record", "listenerId", updated.ListenerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.syncCertInUseIndex(ctx, listener.LoadBalancerArn, certsBefore)

	// Re-render so the detached certificate stops being served. Skipping this
	// leaves HAProxy answering SNI for a certificate the listener no longer has.
	if err := s.reloadListenerLB(ctx, &updated); err != nil {
		return nil, err
	}

	return &elbv2.RemoveListenerCertificatesOutput{}, nil
}

// DescribeListenerCertificates returns the certificates attached to a listener.
func (s *ELBv2ServiceImpl) DescribeListenerCertificates(ctx context.Context, input *elbv2.DescribeListenerCertificatesInput, accountID string) (*elbv2.DescribeListenerCertificatesOutput, error) {
	if input == nil || input.ListenerArn == nil || *input.ListenerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	listener, err := s.store.GetListenerByArn(ctx, *input.ListenerArn)
	if err != nil {
		slog.ErrorContext(ctx, "DescribeListenerCertificates: failed to get listener", "arn", *input.ListenerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if listener == nil || listener.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2ListenerNotFound)
	}

	page, nextMarker, err := PageResults("DescribeListenerCertificates", listenerCertsToSDK(listener.Certificates), certPageKey, input.Marker, input.PageSize)
	if err != nil {
		return nil, err
	}

	return &elbv2.DescribeListenerCertificatesOutput{
		Certificates: page,
		NextMarker:   nextMarker,
	}, nil
}

// DescribeSSLPolicies returns the fixed catalog of supported security policies.
// An explicit Names filter selects a subset; an unknown name is rejected. A
// LoadBalancerType keeps only the policies that type supports.
func (s *ELBv2ServiceImpl) DescribeSSLPolicies(ctx context.Context, input *elbv2.DescribeSSLPoliciesInput, _ string) (*elbv2.DescribeSSLPoliciesOutput, error) {
	var names []string
	if input != nil && len(input.Names) > 0 {
		for _, n := range input.Names {
			if n == nil || *n == "" {
				return nil, errors.New(awserrors.ErrorInvalidParameterValue)
			}
			if !isKnownSslPolicy(*n) {
				return nil, errors.New(awserrors.ErrorELBv2SSLPolicyNotFound)
			}
			if !slices.Contains(names, *n) {
				names = append(names, *n)
			}
		}
	} else {
		names = sslPolicyOrder
	}

	policies := make([]*elbv2.SslPolicy, 0, len(names))
	lbType := ""
	if input != nil {
		lbType = aws.StringValue(input.LoadBalancerType)
	}
	for _, n := range names {
		def := sslPolicyCatalog[n]
		if lbType != "" && !slices.Contains(def.lbTypes, lbType) {
			continue
		}
		policies = append(policies, sslPolicyToSDK(def))
	}

	var marker *string
	var pageSize *int64
	if input != nil {
		marker, pageSize = input.Marker, input.PageSize
	}
	page, nextMarker, err := PageResults("DescribeSSLPolicies", policies, func(p *elbv2.SslPolicy) string {
		return aws.StringValue(p.Name)
	}, marker, pageSize)
	if err != nil {
		return nil, err
	}
	return &elbv2.DescribeSSLPoliciesOutput{SslPolicies: page, NextMarker: nextMarker}, nil
}

// certPageKey orders the default certificate first, then the others by ARN.
func certPageKey(c *elbv2.Certificate) string {
	if aws.BoolValue(c.IsDefault) {
		return "0/" + aws.StringValue(c.CertificateArn)
	}
	return "1/" + aws.StringValue(c.CertificateArn)
}
