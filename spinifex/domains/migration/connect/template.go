package connect

import (
	"crypto/x509/pkix"
	_ "embed"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

// Role name prefixes; the connection ID follows.
const (
	DiscoveryRolePrefix = "SpinifexMigrationDiscovery-"
	DataRolePrefix      = "SpinifexMigrationData-"
)

// SnapshotTagKey marks the snapshots that the data role makes.
const SnapshotTagKey = "spinifex-migration"

// TemplateFileName is the file name of the generic template.
const TemplateFileName = "spinifex-migration-connection.yaml"

// The template is the same for every connection. The values that differ are
// stack parameters.
//
//go:embed connection-template.yaml
var templateBody string

// TemplateBody returns the generic CloudFormation template.
func TemplateBody() string { return templateBody }

// Parameter is one stack parameter of the template.
type Parameter struct {
	Name  string
	Value string
}

// Parameter names of the template.
const (
	ParamConnectionID = "ConnectionId"
	ParamCABody       = "CaCertificateBody"
	ParamCommonName   = "CertificateCommonName"
	ParamUnit         = "CertificateOrganizationalUnit"
	ParamOrganization = "CertificateOrganization"
)

// ParameterInput is everything one connection puts in the stack parameters.
type ParameterInput struct {
	ConnectionID string
	Subject      issuer.Subject
	CACertPEM    string
}

// Parameters returns the stack parameter values for one connection.
func Parameters(in ParameterInput) ([]Parameter, error) {
	name, err := in.Subject.Name()
	if err != nil {
		return nil, err
	}
	if in.Subject.ConnectionID != in.ConnectionID {
		return nil, fmt.Errorf("connect template: subject is for another connection")
	}
	block, _ := pem.Decode([]byte(strings.TrimSpace(in.CACertPEM)))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("connect template: CA certificate PEM required")
	}
	return []Parameter{
		{ParamConnectionID, in.ConnectionID},
		{ParamCABody, base64.StdEncoding.EncodeToString(block.Bytes)},
		{ParamCommonName, name.CommonName},
		{ParamUnit, first(name.OrganizationalUnit)},
		{ParamOrganization, first(name.Organization)},
	}, nil
}

// QuickCreateURL returns the AWS console link that opens the stack form with
// the template and every parameter filled in. An empty templateURL returns an
// empty string, so a deployment without a hosted template has no link.
func QuickCreateURL(templateURL, region, connectionID string, params []Parameter) (string, error) {
	if templateURL == "" {
		return "", nil
	}
	if !regionPattern.MatchString(region) {
		return "", fmt.Errorf("quick-create link: bad region")
	}
	if !stackIDRe.MatchString(connectionID) {
		return "", fmt.Errorf("quick-create link: bad connection ID")
	}
	u, err := url.Parse(templateURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("quick-create link: the template URL must be an https URL")
	}
	q := url.Values{}
	q.Set("templateURL", templateURL)
	q.Set("stackName", StackName(connectionID))
	for _, p := range params {
		q.Set("param_"+p.Name, p.Value)
	}
	return "https://" + region + ".console.aws.amazon.com/cloudformation/home?region=" + region +
		"#/stacks/quickcreate?" + q.Encode(), nil
}

// StackName is the CloudFormation stack name that holds one connection.
func StackName(connectionID string) string {
	return "spinifex-migration-" + connectionID
}

var stackIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,35}$`)

// ValidRegion reports whether s looks like an AWS region name.
func ValidRegion(s string) bool { return regionPattern.MatchString(s) }

// SubjectString is the certificate subject as the console shows it.
func SubjectString(name pkix.Name) string {
	return fmt.Sprintf("CN=%s, OU=%s, O=%s", name.CommonName, first(name.OrganizationalUnit), first(name.Organization))
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}
