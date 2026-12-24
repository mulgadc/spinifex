package awsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

type service struct {
	ServiceCode string
	ServiceName string
}

type servicePage struct {
	Services  []service
	NextToken string `json:",omitempty"`
}

// The frozen SDK v1 ServiceQuota shape lacks Description.
type quota struct {
	service

	QuotaARN            string `json:"QuotaArn"`
	QuotaCode           string
	QuotaName           string
	Value               int
	Unit                string
	Adjustable          bool
	GlobalQuota         bool
	UsageMetric         *usageMetric `json:",omitempty"`
	Period              *period      `json:",omitempty"`
	QuotaAppliedAtLevel string       `json:",omitempty"`
	Description         string
}

type usageMetric struct {
	MetricNamespace               string
	MetricName                    string
	MetricDimensions              map[string]string
	MetricStatisticRecommendation string
}

type period struct {
	PeriodValue int
	PeriodUnit  string
}

// The two regional quotas and their metadata were checked against both
// GetAWSDefaultServiceQuota and GetServiceQuota in ap-southeast-2.
var defaults = map[string]quota{
	"ec2": {
		service:   service{"ec2", "Amazon Elastic Compute Cloud (Amazon EC2)"},
		QuotaCode: "L-0263D0A3", QuotaName: "EC2-VPC Elastic IPs",
		Value: 5, Unit: "None", Adjustable: true,
		Description: "The maximum number of Elastic IP addresses that you can allocate for EC2-VPC in this Region.",
	},
	"vpc": {
		service:   service{"vpc", "Amazon Virtual Private Cloud (Amazon VPC)"},
		QuotaCode: "L-F678F1CE", QuotaName: "VPCs per Region",
		Value: 5, Unit: "None", Adjustable: true,
		Description: "The maximum number of VPCs per Region. This quota is directly tied to the maximum number of internet gateways per Region.",
		UsageMetric: &usageMetric{
			MetricNamespace: "AWS/Usage", MetricName: "ResourceCount",
			MetricDimensions:              map[string]string{"Class": "None", "Resource": "VPCsPerRegion", "Service": "EC2", "Type": "Resource"},
			MetricStatisticRecommendation: "Maximum",
		},
		Period: &period{PeriodValue: 5, PeriodUnit: "MINUTE"},
	},
}

func quotaARN(region, account, serviceCode, quotaCode string) string {
	return fmt.Sprintf("arn:aws:servicequotas:%s:%s:%s/%s", region, account, serviceCode, quotaCode)
}

// applyLimits updates the request's copy of the default quota. The gateway
// calls GetAccountQuota to resolve the caller's overrides against the same
// cluster limits that CreateVpc and AllocateAddress enforce.
func (d Deps) applyLimits(ctx context.Context, account string, q *quota) error {
	q.QuotaAppliedAtLevel = "ACCOUNT"
	if d.Limits == nil {
		return nil
	}
	limits, err := d.Limits(ctx, account)
	if err != nil {
		if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorBlocked {
			return err
		}
		slog.ErrorContext(ctx, "Service Quotas: failed to read account quota", "accountID", account, "err", err)
		return errors.New(awserrors.ErrorServiceException)
	}
	if limits == nil {
		return nil
	}
	switch q.ServiceCode {
	case "ec2":
		q.Value = limits.ElasticIPs
	case "vpc":
		q.Value = limits.VPCs
	}
	return nil
}

// read serves the service catalogue and AWS defaults without consulting
// admission. Only applied quota requests need the caller's limits.
func (d Deps) read(inv dispatch.Invocation, action string, in request) (any, error) {
	if action == listServices {
		req, err := in.page(action)
		if err != nil {
			return nil, err
		}
		services := make([]service, 0, len(defaults))
		for _, q := range defaults {
			services = append(services, q.service)
		}
		items, next := paging.Page(services, func(s service) string { return s.ServiceCode }, req)
		return servicePage{Services: items, NextToken: next}, nil
	}

	list := action == listApplied || action == listDefaults
	if list {
		if _, err := in.page(action); err != nil {
			return nil, err
		}
	}
	q, ok := defaults[in.ServiceCode]
	if !ok && list {
		return nil, awserrors.Errorf(awserrors.ErrorQuotaNotFound, "This service is not available in the current Region. Choose a different Region or a different service.")
	}
	if !ok || (!list && q.QuotaCode != *in.QuotaCode) {
		return nil, errors.New(awserrors.ErrorQuotaNotFound)
	}
	// AWS leaves the account field empty in default quota ARNs.
	var account string
	if action == listApplied || action == getApplied {
		account = inv.AccountID
		if action == listApplied && (in.QuotaAppliedAtLevel == "RESOURCE" || (in.QuotaCode != nil && *in.QuotaCode != q.QuotaCode)) {
			return quotaList{Quotas: []quota{}}, nil
		}
		if action == getApplied && in.ContextID != "" {
			return nil, awserrors.Errorf(awserrors.ErrorQuotaIllegalArgument,
				"The request failed because the context ID you provided is invalid.")
		}
		if err := d.applyLimits(inv.Request.Context(), account, &q); err != nil {
			return nil, err
		}
	}
	q.QuotaARN = quotaARN(inv.Region, account, q.ServiceCode, q.QuotaCode)
	// An explicitly unlimited dimension has no numeric applied quota.
	if q.Value < 0 {
		if list {
			return quotaList{Quotas: []quota{}}, nil
		}
		return nil, errors.New(awserrors.ErrorQuotaNotFound)
	}
	if list {
		return quotaList{Quotas: []quota{q}}, nil
	}
	return struct{ Quota quota }{q}, nil
}

type quotaList struct {
	Quotas []quota
}
