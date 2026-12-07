package awsapi

import (
	"cmp"
	"context"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// Connection is the wire form of a connection record.
type Connection struct {
	ConnectionId       string `json:"ConnectionId"`
	Name               string `json:"Name"`
	Status             string `json:"Status"`
	CreatedAt          int64  `json:"CreatedAt"`
	CertificateSubject string `json:"CertificateSubject"`
	CreateStackUrl     string `json:"CreateStackUrl"`
	TemplateFileName   string `json:"TemplateFileName"`
	AwsAccountId       string `json:"AwsAccountId,omitempty"`
	Region             string `json:"Region,omitempty"`
	TrustAnchorArn     string `json:"TrustAnchorArn,omitempty"`
	ProfileArn         string `json:"ProfileArn,omitempty"`
	DiscoveryRoleArn   string `json:"DiscoveryRoleArn,omitempty"`
	DataRoleArn        string `json:"DataRoleArn,omitempty"`
	CallerArn          string `json:"CallerArn,omitempty"`
	VerifiedAt         int64  `json:"VerifiedAt,omitempty"`
}

// TemplateFileName is the name the console saves a template under.
func TemplateFileName(connectionID string) string {
	return "spinifex-migration-connect-" + connectionID + ".yaml"
}

func toWire(r connect.Record) Connection {
	return Connection{
		ConnectionId:       r.ConnectionID,
		Name:               r.Name,
		Status:             string(r.Status),
		CreatedAt:          r.CreatedAt,
		CertificateSubject: r.CertificateSubject,
		CreateStackUrl:     CreateStackURL,
		TemplateFileName:   TemplateFileName(r.ConnectionID),
		AwsAccountId:       r.AwsAccountID,
		Region:             r.Region,
		TrustAnchorArn:     r.TrustAnchorARN,
		ProfileArn:         r.ProfileARN,
		DiscoveryRoleArn:   r.DiscoveryRoleARN,
		DataRoleArn:        r.DataRoleARN,
		CallerArn:          r.CallerARN,
		VerifiedAt:         r.VerifiedAt,
	}
}

type connectionInput struct {
	ConnectionId string
}

type connectionOutput struct {
	Connection Connection
}

type templateOutput struct {
	Connection   Connection
	TemplateBody string
	// CloudShellCommand is set when the caller names a Region.
	CloudShellCommand string `json:"CloudShellCommand,omitempty"`
}

func createConnection(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		Name        string
		ClientToken string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("Name", in.Name); err != nil {
		return nil, err
	}
	r, err := d.Connections.Create(ctx, accountID, in.Name, in.ClientToken)
	if err != nil {
		return nil, err
	}
	tmpl, err := d.Connections.Template(ctx, accountID, r.ConnectionID)
	if err != nil {
		return nil, err
	}
	return templateOutput{Connection: toWire(r), TemplateBody: tmpl}, nil
}

func getConnectionTemplate(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		ConnectionId string
		Region       string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("ConnectionId", in.ConnectionId); err != nil {
		return nil, err
	}
	if in.Region != "" && !connect.ValidRegion(in.Region) {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "Region is not an AWS region name.")
	}
	r, err := d.Connections.Get(ctx, accountID, in.ConnectionId)
	if err != nil {
		return nil, err
	}
	tmpl, err := d.Connections.Template(ctx, accountID, in.ConnectionId)
	if err != nil {
		return nil, err
	}
	out := templateOutput{Connection: toWire(r), TemplateBody: tmpl}
	if in.Region != "" {
		if out.CloudShellCommand, err = connect.CloudShellCommand(in.ConnectionId, in.Region, tmpl); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func verifyConnection(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		ConnectionId   string
		ConnectionCode string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("ConnectionId", in.ConnectionId); err != nil {
		return nil, err
	}
	if err := required("ConnectionCode", in.ConnectionCode); err != nil {
		return nil, err
	}
	r, err := d.Connections.Verify(ctx, accountID, in.ConnectionId, in.ConnectionCode)
	if err != nil {
		return nil, err
	}
	return connectionOutput{Connection: toWire(r)}, nil
}

func describeConnections(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		ConnectionIds []string
		NextToken     string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	records, err := d.Connections.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(records, func(a, b connect.Record) int { return cmp.Compare(b.CreatedAt, a.CreatedAt) })
	out := struct{ Connections []Connection }{Connections: []Connection{}}
	for _, r := range records {
		if len(in.ConnectionIds) > 0 && !slices.Contains(in.ConnectionIds, r.ConnectionID) {
			continue
		}
		out.Connections = append(out.Connections, toWire(r))
	}
	return out, nil
}

func deleteConnection(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in connectionInput
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("ConnectionId", in.ConnectionId); err != nil {
		return nil, err
	}
	r, err := d.Connections.Delete(ctx, accountID, in.ConnectionId)
	if err != nil {
		return nil, err
	}
	return connectionOutput{Connection: toWire(r)}, nil
}
