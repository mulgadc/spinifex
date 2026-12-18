package accountlifecycle

//test:in-package — the known reaper kinds come from the composed engine's
// unexported reaper set.

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/accountcleanup"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

const modulePath = "github.com/mulgadc/spinifex"

// sourceDomains lists the directories under spinifex/domains.
func sourceDomains(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("../../domains")
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	require.NotEmpty(t, out)
	return out
}

// composedEngine is the production engine with test stores.
func composedEngine(t *testing.T) *Engine {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	svc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)
	engine, err := NewClusterEngine(t.Context(), nc, testClusterNodes(), svc, newFakeBuckets(), &stubCleaner{})
	require.NoError(t, err)
	return engine
}

// composedReaperKinds lists the kinds the engine and its EC2 cleaner remove.
func composedReaperKinds(engine *Engine) []string {
	kinds := []string{accountcleanup.KindInstance, accountcleanup.KindSpotRequest, accountcleanup.KindVolume, accountcleanup.KindTag}
	kinds = append(kinds, ec2v1.PlatformKinds()...)
	for _, r := range engine.Reapers {
		kinds = append(kinds, r.Kind())
	}
	return kinds
}

func gapStrings(gaps []ClassificationGap) []string {
	out := make([]string, len(gaps))
	for i, g := range gaps {
		out[i] = g.String()
	}
	return out
}

// The services ingress registers, conditional ones included. The gateway
// test checks the record against the composed registrations themselves.
var registeredServices = []string{
	"acm", "bedrock", "bedrock-agent", "bedrock-agent-runtime", "bedrock-runtime", "ec2", "ecr", "ecs", "eks",
	"elasticloadbalancing", "iam", "lambda", "rds", "route53", "spinifex", "spinifex-migration", "spinifex-sqs",
	"sqs", "ssm", "sts", "tagging",
}

func productionInputs(t *testing.T) ClassificationInputs {
	engine := composedEngine(t)
	return ClassificationInputs{
		Domains:     sourceDomains(t),
		Services:    registeredServices,
		ReaperKinds: composedReaperKinds(engine),
		Bound:       engine.Participants,
	}
}

// The checked-in record is not complete. Each gap below is a declaration,
// binding or decision that the code and the register do not yet supply.
func TestProductionClassificationFailsWithItsKnownGaps(t *testing.T) {
	gaps := ValidateClassification(ClassificationRecord(), productionInputs(t))
	assert.ElementsMatch(t, []string{
		"domain dns: not classified: " + recordOpen(t, "dns"),
		"domain ecr: no declaration contract",
		"domain ecr: participant entry has no order position",
		"domain ecr: no inventory and command client is bound",
		"domain lambda: no declaration contract",
		"domain lambda: no inventory and command client is bound",
		"domain migration: participant entry names no register row",
		"domain network: not classified: " + recordOpen(t, "network"),
		"domain ochre: not classified: " + recordOpen(t, "ochre"),
		"domain route53: not classified: " + recordOpen(t, "route53"),
		"domain sqs: no declaration contract",
		"domain sqs: no inventory and command client is bound",
		"domain ssm: legacy entry names no register row",
		"domain sts: not classified: " + recordOpen(t, "sts"),
		"service spinifex: not classified: " + recordOpen(t, ""),
	}, gapStrings(gaps))
}

func recordOpen(t *testing.T, domain string) string {
	t.Helper()
	for _, e := range ClassificationRecord() {
		if e.Domain == domain {
			require.NotEmpty(t, e.Open)
			return e.Open
		}
	}
	t.Fatalf("no record entry for domain %q", domain)
	return ""
}

func fixtureDeclaration(name string) *accountlifecyclev1.Declaration {
	return &accountlifecyclev1.Declaration{
		Name: name, DeclarationVersion: 1, Classes: []string{"item"},
		InventoryContractVersion: accountlifecyclev1.ContractVersion,
		CommandContractVersion:   accountlifecyclev1.ContractVersion,
		DrainBudget:              time.Minute,
	}
}

type fixtureClient struct{ ParticipantClient }

// boundFixture is a record with every class and every participant bound.
func boundFixture() ([]ClassificationEntry, ClassificationInputs) {
	record := []ClassificationEntry{
		{Domain: "alpha", Services: []string{"alpha"}, Class: ClassParticipant, RegisterRows: []string{"R1"},
			Participant: "alpha", Order: 1, Declaration: fixtureDeclaration("alpha")},
		{Domain: "beta", Services: []string{"beta", "beta-worker"}, Class: ClassParticipant, RegisterRows: []string{"R2"},
			Participant: "beta", Order: 2, Declaration: fixtureDeclaration("beta")},
		{Domain: "gamma", Services: []string{"gamma"}, Class: ClassLegacy, RegisterRows: []string{"R3"},
			ReaperKinds: []string{"gamma-thing", "gamma-other"}},
		{Domain: "delta", Class: ClassNotAccountScoped, Reason: "reads only", Evidence: "opens no store"},
		{Services: []string{"admin"}, Class: ClassLegacy, RegisterRows: []string{"R4"}, ReaperKinds: []string{"job"}},
	}
	in := ClassificationInputs{
		Domains:     []string{"alpha", "beta", "delta", "gamma"},
		Services:    []string{"admin", "alpha", "beta", "beta-worker", "gamma"},
		ReaperKinds: []string{"gamma-thing", "gamma-other", "job"},
		Bound: []Participant{
			{Declaration: *fixtureDeclaration("alpha"), Client: fixtureClient{}},
			{Declaration: *fixtureDeclaration("beta"), Client: fixtureClient{}},
		},
	}
	return record, in
}

func TestBoundFixtureClassificationPasses(t *testing.T) {
	record, in := boundFixture()
	assert.Empty(t, gapStrings(ValidateClassification(record, in)))
}

func TestClassificationReportsEachGap(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry
		want   []string
	}{
		{"missing domain", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Domains = append(in.Domains, "epsilon")
			return r
		}, []string{"domain epsilon: missing from the record"}},
		{"stale domain", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Domains = slices.DeleteFunc(in.Domains, func(d string) bool { return d == "delta" })
			return r
		}, []string{"domain delta: stale: no such directory under spinifex/domains"}},
		{"duplicate domain", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			return append(r, ClassificationEntry{Domain: "delta", Class: ClassNotAccountScoped, Reason: "x", Evidence: "y"})
		}, []string{"domain delta: listed more than once"}},
		{"missing service", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Services = append(in.Services, "zeta")
			return r
		}, []string{"service zeta: missing from the record"}},
		{"stale service", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Services = slices.DeleteFunc(in.Services, func(s string) bool { return s == "beta-worker" })
			return r
		}, []string{"service beta-worker: stale: ingress does not register it"}},
		{"duplicate service", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[2].Services = append(r[2].Services, "alpha")
			return r
		}, []string{"service alpha: listed more than once"}},
		{"unclassified", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[3] = ClassificationEntry{Domain: "delta", Open: "owner unknown"}
			return r
		}, []string{"domain delta: not classified: owner unknown"}},
		{"unknown class", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[3].Class = "inferred"
			return r
		}, []string{`domain delta: unknown classification "inferred"`}},
		{"no evidence", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[3].Evidence = ""
			return r
		}, []string{"domain delta: not-account-scoped entry needs a reason and its evidence"}},
		{"legacy without kinds or row", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[2].ReaperKinds, r[2].RegisterRows = nil, nil
			return r
		}, []string{"domain gamma: legacy entry names no reaper kind", "domain gamma: legacy entry names no register row"}},
		{"legacy stale kind", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[2].ReaperKinds = append(r[2].ReaperKinds, "gamma-gone")
			return r
		}, []string{"domain gamma: stale reaper kind gamma-gone: the engine has no such reaper"}},
		{"kind claimed twice", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[4].ReaperKinds = append(r[4].ReaperKinds, "gamma-thing")
			return r
		}, []string{"reaper kind gamma-thing: claimed by domain gamma and service admin"}},
		{"participant without declaration, order or row", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[0].Declaration, r[0].Order, r[0].RegisterRows = nil, 0, nil
			return r
		}, []string{
			"domain alpha: participant entry has no order position",
			"domain alpha: participant entry names no register row",
			"domain alpha: no declaration contract",
		}},
		{"invalid declaration", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			r[0].Declaration.DrainBudget = 0
			in.Bound[0].Declaration.DrainBudget = 0
			return r
		}, []string{"domain alpha: declaration: participant alpha declares no drain budget"}},
		{"declaration for another participant", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[0].Declaration = fixtureDeclaration("beta")
			return r
		}, []string{"domain alpha: declaration names participant beta", "domain alpha: bound with a declaration that differs from the record"}},
		{"duplicate order", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[1].Order = 1
			return r
		}, []string{"domain beta: order position 1 is also held by domain alpha"}},
		{"duplicate participant", func(r []ClassificationEntry, _ *ClassificationInputs) []ClassificationEntry {
			r[1].Participant = "alpha"
			return r
		}, []string{
			"participant alpha: listed more than once",
			"domain beta: declaration names participant beta",
			"domain beta: bound with a declaration that differs from the record",
			"participant beta: bound but the record has no such participant",
		}},
		{"unbound participant", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Bound = in.Bound[1:]
			return r
		}, []string{"domain alpha: no inventory and command client is bound"}},
		{"bound without client", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Bound[0].Client = nil
			return r
		}, []string{"domain alpha: bound without a client"}},
		{"bound declaration differs", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Bound[0].Declaration.DeclarationVersion = 2
			return r
		}, []string{"domain alpha: bound with a declaration that differs from the record"}},
		{"stale binding", func(r []ClassificationEntry, in *ClassificationInputs) []ClassificationEntry {
			in.Bound = append(in.Bound, Participant{Declaration: *fixtureDeclaration("omega"), Client: fixtureClient{}})
			return r
		}, []string{"participant omega: bound but the record has no such participant"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record, in := boundFixture()
			record = tc.mutate(record, &in)
			assert.ElementsMatch(t, tc.want, gapStrings(ValidateClassification(record, in)))
		})
	}
}

// The accessor's copy cannot change the checked-in record.
func TestClassificationRecordReturnsACopy(t *testing.T) {
	first := ClassificationRecord()
	for i := range first {
		first[i].Class = ""
		if len(first[i].Services) > 0 {
			first[i].Services[0] = "changed"
		}
		if first[i].Declaration != nil {
			first[i].Declaration.Name = "changed"
		}
	}
	for _, e := range ClassificationRecord() {
		assert.NotContains(t, e.Services, "changed")
		if e.Declaration != nil {
			assert.NotEqual(t, "changed", e.Declaration.Name)
		}
	}
	assert.NotEqual(t, first, ClassificationRecord())
}

// importBoundaryViolations checks that the lifecycle package reaches a
// participant only through its contract, and that no participant domain
// reaches the lifecycle package. deps maps a package to its transitive imports.
func importBoundaryViolations(deps map[string][]string, lifecycle string, participants []string) []string {
	var out []string
	inDomain := func(pkg, domain string) bool {
		root := modulePath + "/spinifex/domains/" + domain
		return pkg == root || strings.HasPrefix(pkg, root+"/")
	}
	for _, dep := range deps[lifecycle] {
		for _, p := range participants {
			if inDomain(dep, p) {
				out = append(out, lifecycle+" imports "+dep)
			}
		}
	}
	for pkg, pkgDeps := range deps {
		for _, p := range participants {
			if inDomain(pkg, p) && slices.Contains(pkgDeps, lifecycle) {
				out = append(out, pkg+" imports "+lifecycle)
			}
		}
	}
	slices.Sort(out)
	return out
}

func participantDomains() []string {
	var out []string
	for _, e := range ClassificationRecord() {
		if e.Class == ClassParticipant {
			out = append(out, e.Domain)
		}
	}
	return out
}

func TestParticipantImportBoundary(t *testing.T) {
	participants := participantDomains()
	require.NotEmpty(t, participants)
	patterns := []string{"."}
	for _, p := range participants {
		patterns = append(patterns, "../../domains/"+p+"/...")
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps}, patterns...)
	require.NoError(t, err)

	deps := map[string][]string{}
	lifecycle := ""
	for _, root := range pkgs {
		require.Empty(t, root.Errors, root.PkgPath)
		seen := map[string]bool{}
		var walk func(*packages.Package)
		walk = func(p *packages.Package) {
			for path, imp := range p.Imports {
				if !seen[path] {
					seen[path] = true
					walk(imp)
				}
			}
		}
		walk(root)
		for path := range seen {
			deps[root.PkgPath] = append(deps[root.PkgPath], path)
		}
		if strings.HasSuffix(root.PkgPath, "/operator/accountlifecycle") {
			lifecycle = root.PkgPath
		}
	}
	require.NotEmpty(t, lifecycle)
	require.Greater(t, len(deps), len(participants), "each participant domain loads at least one package")
	assert.Empty(t, importBoundaryViolations(deps, lifecycle, participants))
}

func TestImportBoundaryViolationsReportsBothDirections(t *testing.T) {
	lifecycle := modulePath + "/spinifex/operator/accountlifecycle"
	deps := map[string][]string{
		lifecycle: {modulePath + "/contracts/alpha/v1", modulePath + "/spinifex/domains/beta/store", modulePath + "/spinifex/domains/gamma"},
		modulePath + "/spinifex/domains/alpha/run": {lifecycle},
		modulePath + "/spinifex/domains/alphabet":  {lifecycle},
		modulePath + "/spinifex/domains/gamma":     {lifecycle},
	}
	assert.ElementsMatch(t, []string{
		lifecycle + " imports " + modulePath + "/spinifex/domains/beta/store",
		modulePath + "/spinifex/domains/alpha/run imports " + lifecycle,
	}, importBoundaryViolations(deps, lifecycle, []string{"alpha", "beta"}))
}

// The checked-in record holds migration creation; a complete record does not.
func TestRecordCompleteHoldsCreationUntilTheRecordPasses(t *testing.T) {
	require.ErrorIs(t, RecordComplete(), ErrRecordIncomplete)

	record, _ := boundFixture()
	assert.Empty(t, gapStrings(checkRecord(record)))
	record[0].Declaration = nil
	assert.Equal(t, []string{"domain alpha: no declaration contract", "domain alpha: no inventory and command client is bound"},
		gapStrings(checkRecord(record)))
}

// The engine binds the record's declared participants in order position,
// which is migration alone; an undeclared participant adds no phase.
func TestNewClusterEngineBindsTheDeclaredParticipants(t *testing.T) {
	engine := composedEngine(t)
	require.Len(t, engine.Participants, 1)
	assert.Equal(t, migrationv1.Declaration(), engine.Participants[0].Declaration)
	assert.NotNil(t, engine.Participants[0].Client)

	record := []ClassificationEntry{
		{Class: ClassParticipant, Order: 3, Declaration: fixtureDeclaration("third")},
		{Class: ClassParticipant, Order: 2},
		{Class: ClassParticipant, Order: 1, Declaration: fixtureDeclaration("first")},
		{Class: ClassLegacy, Declaration: fixtureDeclaration("legacy")},
	}
	var names []string
	for _, d := range recordDeclarations(record) {
		names = append(names, d.Name)
	}
	assert.Equal(t, []string{"first", "third"}, names)
}
