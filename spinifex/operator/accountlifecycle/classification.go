package accountlifecycle

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/accountcleanup"
)

// Classification is how account termination covers one domain or service.
type Classification string

const (
	// ClassParticipant: the domain serves its own inventory and termination
	// command, and the engine runs it before every legacy stage.
	ClassParticipant Classification = "participant"
	// ClassLegacy: named legacy reapers meet the domain's obligations, not
	// completely; the lifecycle register records what they leave.
	ClassLegacy Classification = "legacy"
	// ClassNotAccountScoped: the domain owns no account-scoped durable resource.
	ClassNotAccountScoped Classification = "not-account-scoped"
)

// ClassificationEntry classifies one directory under spinifex/domains, or one
// signing service with no domain directory, and the services it registers.
// An entry with no Class is not classified yet, and Open says why.
type ClassificationEntry struct {
	Domain   string
	Services []string
	Class    Classification
	// RegisterRows are the lifecycle register rows of the entry.
	RegisterRows []string

	// Participant entries.
	Participant string
	Order       int
	Declaration *accountlifecyclev1.Declaration

	// Legacy entries.
	ReaperKinds []string

	// Not-account-scoped entries.
	Reason   string
	Evidence string

	// Open says why the code and the register do not support a classification.
	Open string
}

func declared(d accountlifecyclev1.Declaration) *accountlifecyclev1.Declaration { return &d }

// classificationRecord is the one explicit record. It states each
// classification; the checks only detect a missing or wrong entry.
var classificationRecord = []ClassificationEntry{
	{Domain: "acm", Services: []string{"acm"}, Class: ClassLegacy, RegisterRows: []string{"L16"},
		ReaperKinds: []string{"acm-certificate"}},
	{Domain: "admission", Class: ClassLegacy, RegisterRows: []string{"L24"},
		ReaperKinds: []string{"quota-usage", "quota-override"}},
	{Domain: "dns", RegisterRows: []string{"L22"},
		Open: "The managed DNS records are derived from other domains and pruned, but no reaper removes them by account and the register leaves participant versus projection undecided."},
	{Domain: "ec2", Services: []string{"ec2"}, Class: ClassLegacy,
		RegisterRows: []string{"L03", "L04", "L05", "L06", "L07", "L09", "L10", "L11"},
		ReaperKinds: []string{
			accountcleanup.KindInstance, accountcleanup.KindSpotRequest, accountcleanup.KindVolume, accountcleanup.KindTag,
			"snapshot", "image", "address", "network-interface", "internet-gateway", "route-table", "subnet",
			"security-group", "vpc", "nat-gateway", "egress-only-internet-gateway", "vpc-peering-connection",
			"vpc-endpoint", "transit-gateway-attachment", "transit-gateway", "ec2-account-settings",
			ec2v1.PlatformKindKeyPair, ec2v1.PlatformKindPlacementGroup, ec2v1.PlatformKindLaunchTemplate, ec2v1.PlatformKindTagIndex,
		}},
	{Domain: "ecr", Services: []string{"ecr"}, Class: ClassParticipant, RegisterRows: []string{"L21"},
		Participant: "ecr"},
	{Domain: "ecs", Services: []string{"ecs"}, Class: ClassLegacy, RegisterRows: []string{"L18"},
		ReaperKinds: []string{"ecs-cluster"}},
	{Domain: "eks", Services: []string{"eks"}, Class: ClassLegacy, RegisterRows: []string{"L17"},
		ReaperKinds: []string{"eks-cluster", "eks-nodegroup"}},
	{Domain: "elbv2", Services: []string{"elasticloadbalancing"}, Class: ClassLegacy, RegisterRows: []string{"L15"},
		ReaperKinds: []string{"load-balancer", "target-group"}},
	{Domain: "iam", Services: []string{"iam"}, Class: ClassLegacy, RegisterRows: []string{"L01", "L12", "L13"},
		ReaperKinds: []string{"oidc-provider", "access-key", "iam-user", "iam-role", "iam-group", "iam-policy",
			"instance-profile", "name-reservation"}},
	{Domain: "lambda", Services: []string{"lambda"}, Class: ClassParticipant, RegisterRows: []string{"L26"},
		Participant: "lambda", Order: 2},
	{Domain: "migration", Services: []string{"spinifex-migration"}, Class: ClassParticipant,
		Participant: migrationv1.ParticipantName, Order: 1, Declaration: declared(migrationv1.Declaration())},
	{Domain: "network", RegisterRows: []string{"L08"},
		Open: "The OVN and host-network realization has no reaper of its own, and the register records its ownership and inventory as unknown."},
	{Domain: "ochre", Services: []string{"bedrock", "bedrock-runtime", "bedrock-agent", "bedrock-agent-runtime"},
		RegisterRows: []string{"L23"}, Open: "Model endpoints are platform-owned and account termination keeps them, but the per-account credentials, guardrails, knowledge bases and vector data have no reaper."},
	{Domain: "rds", Services: []string{"rds"}, Class: ClassLegacy, RegisterRows: []string{"L19"},
		ReaperKinds: []string{"rds-instance", "rds-subnet-group", "rds-parameter-group"}},
	{Domain: "route53", Services: []string{"route53"}, RegisterRows: []string{"L22"},
		Open: "Hosted zones and record sets are account-owned, no reaper removes them, and the register has no row that decides their binding."},
	{Domain: "servicequotas", Services: []string{"servicequotas"}, Class: ClassNotAccountScoped,
		Reason:   "Service Quotas exposes read-only views of admission limits.",
		Evidence: "domains/servicequotas owns no records. The gateway reads existing admission quota overrides."},
	{Domain: "sqs", Services: []string{"sqs", "spinifex-sqs"}, Class: ClassParticipant, RegisterRows: []string{"L27"},
		Participant: "sqs", Order: 3},
	{Domain: "ssm", Services: []string{"ssm"}, Class: ClassLegacy, RegisterRows: []string{"L29"},
		ReaperKinds: []string{"ssm-parameter"}},
	{Domain: "sts", Services: []string{"sts"}, RegisterRows: []string{"L14"},
		Open: "Session credentials are account-scoped records with no account enumeration and no reaper; principal deletion revokes only some of them."},
	{Domain: "tagging", Services: []string{"tagging"}, Class: ClassNotAccountScoped,
		Reason:   "The domain only aggregates tags that each resource owner keeps.",
		Evidence: "domains/tagging declares the read-only TaggedLister interface and opens no store; GetResources reads the owners' listers."},
	{Services: []string{"spinifex"},
		Open: "The operator admin service has no domain directory; it keeps the account deletion jobs of register row L02, which no reaper removes."},
}

// ClassificationRecord returns a copy of the checked-in record.
func ClassificationRecord() []ClassificationEntry {
	out := make([]ClassificationEntry, len(classificationRecord))
	for i, e := range classificationRecord {
		e.Services = slices.Clone(e.Services)
		e.RegisterRows = slices.Clone(e.RegisterRows)
		e.ReaperKinds = slices.Clone(e.ReaperKinds)
		if e.Declaration != nil {
			e.Declaration = declared(*e.Declaration)
			e.Declaration.Classes = slices.Clone(e.Declaration.Classes)
		}
		out[i] = e
	}
	return out
}

// recordDeclarations are the declarations of the record's participants that
// have one, in order position.
func recordDeclarations(record []ClassificationEntry) []accountlifecyclev1.Declaration {
	entries := slices.DeleteFunc(slices.Clone(record), func(e ClassificationEntry) bool {
		return e.Class != ClassParticipant || e.Declaration == nil
	})
	slices.SortStableFunc(entries, func(a, b ClassificationEntry) int { return cmp.Compare(a.Order, b.Order) })
	out := make([]accountlifecyclev1.Declaration, len(entries))
	for i, e := range entries {
		out[i] = *e.Declaration
	}
	return out
}

// ClassificationInputs are the sets a record is checked against. Each caller
// derives them from the source tree and the composed system, not the record.
type ClassificationInputs struct {
	// Domains are the directory names under spinifex/domains.
	Domains []string
	// Services are the signing services that ingress registers, conditional ones included.
	Services []string
	// ReaperKinds are the resource kinds the composed legacy engine removes.
	ReaperKinds []string
	// Bound are the participants composed into the engine.
	Bound []Participant
}

// ClassificationGap is one way a record fails its check.
type ClassificationGap struct {
	Subject string
	Problem string
}

func (g ClassificationGap) String() string { return g.Subject + ": " + g.Problem }

// ValidateClassification lists every gap of record against in. An empty
// list means the record is complete and every participant is bound.
func ValidateClassification(record []ClassificationEntry, in ClassificationInputs) []ClassificationGap {
	c := &classCheck{}
	domains, services := map[string]int{}, map[string]int{}
	kinds, participants, orders := map[string]string{}, map[string]bool{}, map[int]string{}
	for _, e := range record {
		subject := entrySubject(e)
		if e.Domain != "" {
			domains[e.Domain]++
			if domains[e.Domain] == 2 {
				c.add("domain "+e.Domain, "listed more than once")
			}
			if !slices.Contains(in.Domains, e.Domain) {
				c.add("domain "+e.Domain, "stale: no such directory under spinifex/domains")
			}
		} else if len(e.Services) == 0 {
			c.add(subject, "names no domain and no service")
		}
		for _, s := range e.Services {
			services[s]++
			if services[s] == 2 {
				c.add("service "+s, "listed more than once")
			}
			if !slices.Contains(in.Services, s) {
				c.add("service "+s, "stale: ingress does not register it")
			}
		}
		switch e.Class {
		case ClassParticipant:
			c.participant(subject, e, in.Bound, participants, orders)
		case ClassLegacy:
			if len(e.ReaperKinds) == 0 {
				c.add(subject, "legacy entry names no reaper kind")
			}
			for _, k := range e.ReaperKinds {
				if owner, dup := kinds[k]; dup {
					c.add("reaper kind "+k, "claimed by "+owner+" and "+subject)
				}
				kinds[k] = subject
				if !slices.Contains(in.ReaperKinds, k) {
					c.add(subject, "stale reaper kind "+k+": the engine has no such reaper")
				}
			}
			if len(e.RegisterRows) == 0 {
				c.add(subject, "legacy entry names no register row")
			}
		case ClassNotAccountScoped:
			if e.Reason == "" || e.Evidence == "" {
				c.add(subject, "not-account-scoped entry needs a reason and its evidence")
			}
		case "":
			c.add(subject, "not classified: "+cmp.Or(e.Open, "no reason recorded"))
		default:
			c.add(subject, fmt.Sprintf("unknown classification %q", e.Class))
		}
	}
	for _, d := range in.Domains {
		if domains[d] == 0 {
			c.add("domain "+d, "missing from the record")
		}
	}
	for _, s := range in.Services {
		if services[s] == 0 {
			c.add("service "+s, "missing from the record")
		}
	}
	for _, p := range in.Bound {
		if !participants[p.Declaration.Name] {
			c.add("participant "+p.Declaration.Name, "bound but the record has no such participant")
		}
	}
	return c.gaps
}

type classCheck struct{ gaps []ClassificationGap }

func (c *classCheck) add(subject, problem string) {
	c.gaps = append(c.gaps, ClassificationGap{Subject: subject, Problem: problem})
}

func (c *classCheck) participant(subject string, e ClassificationEntry, bound []Participant, names map[string]bool, orders map[int]string) {
	switch {
	case e.Participant == "":
		c.add(subject, "participant entry names no participant")
	case names[e.Participant]:
		c.add("participant "+e.Participant, "listed more than once")
	}
	names[e.Participant] = true
	if e.Order <= 0 {
		c.add(subject, "participant entry has no order position")
	} else if other, dup := orders[e.Order]; dup {
		c.add(subject, fmt.Sprintf("order position %d is also held by %s", e.Order, other))
	} else {
		orders[e.Order] = subject
	}
	if len(e.RegisterRows) == 0 {
		c.add(subject, "participant entry names no register row")
	}
	if e.Declaration == nil {
		c.add(subject, "no declaration contract")
	} else if err := checkDeclaration(*e.Declaration); err != nil {
		c.add(subject, "declaration: "+err.Error())
	} else if e.Declaration.Name != e.Participant {
		c.add(subject, "declaration names participant "+e.Declaration.Name)
	}
	var match []Participant
	for _, p := range bound {
		if p.Declaration.Name == e.Participant && e.Participant != "" {
			match = append(match, p)
		}
	}
	switch {
	case len(match) == 0:
		c.add(subject, "no inventory and command client is bound")
	case len(match) > 1:
		c.add(subject, "bound more than once")
	case match[0].Client == nil:
		c.add(subject, "bound without a client")
	case e.Declaration != nil && !reflect.DeepEqual(match[0].Declaration, *e.Declaration):
		c.add(subject, "bound with a declaration that differs from the record")
	}
}

func entrySubject(e ClassificationEntry) string {
	if e.Domain != "" {
		return "domain " + e.Domain
	}
	return "service " + strings.Join(e.Services, ",")
}

// ErrRecordIncomplete holds migration creation while the record has gaps.
var ErrRecordIncomplete = errors.New("the account-lifecycle classification record is incomplete")

var recordGaps = sync.OnceValue(func() []ClassificationGap { return checkRecord(ClassificationRecord()) })

// checkRecord validates record against itself and the participants the
// engine binds from it.
func checkRecord(record []ClassificationEntry) []ClassificationGap {
	// No request is sent; the clients only show what the engine binds.
	bound, err := ComposeParticipants(nil, recordDeclarations(record))
	if err != nil {
		return []ClassificationGap{{Subject: "record", Problem: err.Error()}}
	}
	in := ClassificationInputs{Bound: bound}
	for _, e := range record {
		if e.Domain != "" {
			in.Domains = append(in.Domains, e.Domain)
		}
		in.Services = append(in.Services, e.Services...)
		in.ReaperKinds = append(in.ReaperKinds, e.ReaperKinds...)
	}
	return ValidateClassification(record, in)
}

// RecordComplete checks the checked-in record and the participants the
// engine binds from it. Tests check the record against the source tree.
func RecordComplete() error {
	if gaps := recordGaps(); len(gaps) > 0 {
		return fmt.Errorf("%w: %d gaps, first %s", ErrRecordIncomplete, len(gaps), gaps[0])
	}
	return nil
}
