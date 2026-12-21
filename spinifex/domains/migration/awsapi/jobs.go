package awsapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

// Jobs is the assessment and migration service the actions call.
type Jobs interface {
	StartAssessment(ctx context.Context, p run.Principal, connectionID, selector, clientToken string) (string, error)
	GetMapPage(ctx context.Context, accountID, id string, n int) (*run.MapPage, error)
	GetAssessmentStatus(ctx context.Context, accountID, id string) (*run.AssessmentStatus, error)
	PageAssessments(ctx context.Context, accountID, after string, limit int) ([]run.AssessmentStatus, string, error)
	StartMigrationWithRole(ctx context.Context, p run.Principal, assessmentID, clientToken, roleARN string, delegate run.RoleDelegate) (string, error)
	RetryMigration(ctx context.Context, p run.Principal, migrationID string, delegate run.RoleDelegate) error
	GetMigrations(ctx context.Context, accountID string, ids []string) ([]run.MigrationStatus, error)
	PageMigrations(ctx context.Context, accountID, after string, limit int) ([]run.MigrationStatus, string, error)
	GetResultsPage(ctx context.Context, accountID, id, token string) (*run.ResultsPage, error)
	ReadProjectFile(ctx context.Context, accountID, migrationID, name, token string) (*run.FilePart, error)
}

var _ Jobs = (*run.Service)(nil)

type actorKey struct{}

func withActor(ctx context.Context, f dispatch.ActorFunc) context.Context {
	return context.WithValue(ctx, actorKey{}, f)
}

func principal(ctx context.Context, accountID string) (run.Principal, error) {
	f, _ := ctx.Value(actorKey{}).(dispatch.ActorFunc)
	if f == nil {
		return run.Principal{}, awserrors.Errorf(awserrors.ErrorInternalError, "caller identity unavailable")
	}
	a, err := f()
	if err != nil {
		return run.Principal{}, err
	}
	return run.Principal{AccountID: accountID, PrincipalType: a.PrincipalType, UserName: a.UserName, RoleARN: a.PrincipalARN}, nil
}

func requireJobs(d Deps) error {
	if d.Jobs == nil {
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "AWS migration jobs are not available on this gateway")
	}
	return nil
}

// AssessedResource is the wire form of one resource and its verdict.
type AssessedResource struct {
	AwsId            string
	Kind             string
	TerraformType    string
	Name             *string
	Region           *string
	AvailabilityZone *string
	Attributes       map[string]string
	Status           string
	Differences      []string
	Evidence         []string
}

// ResourceLink is the wire form of a typed link.
type ResourceLink struct {
	From   string
	To     string
	Type   string
	Detail string `json:",omitempty"`
}

// Assessment is the wire form of an assessment.
type Assessment struct {
	AssessmentId     string
	ConnectionId     string
	Regions          []string
	Selector         string
	Status           string
	Progress         int
	StatusMessage    string
	CreatedAt        int64
	Stage            string
	DiscoveredCounts map[string]int
	ResourcesChecked int
	Verdict          string            `json:",omitempty"`
	VerdictBanner    string            `json:",omitempty"`
	ResourceCounts   map[string]int    `json:",omitempty"`
	Blockers         []Blocker         `json:",omitempty"`
	AvailabilityZone map[string]string `json:"AvailabilityZoneMap,omitempty"`
	Bundles          []any
}

// Blocker is one resource that stops the migration.
type Blocker struct {
	AwsId   string
	Setting string
}

func assessmentWire(a *run.AssessmentStatus) Assessment {
	w := Assessment{AssessmentId: a.AssessmentID, ConnectionId: a.ConnectionID, Regions: []string{a.Region}, Selector: a.Selector,
		Status: a.Status, StatusMessage: a.StatusMessage, CreatedAt: a.CreatedAt, Stage: a.Stage,
		DiscoveredCounts: a.DiscoveredCount, ResourcesChecked: a.ResourcesChecked, Bundles: []any{}}
	if w.DiscoveredCounts == nil {
		w.DiscoveredCounts = map[string]int{}
	}
	switch a.Stage {
	case run.StageDiscovery:
		w.Progress = 30
	case run.StageCheck:
		w.Progress = 80
	case run.StageComplete:
		w.Progress = 100
	}
	if a.Summary != nil {
		w.Verdict, w.VerdictBanner, w.AvailabilityZone = a.Summary.Verdict, a.Summary.Banner, a.Summary.AZMap
		w.ResourceCounts = map[string]int{discover.StatusSupported: 0, discover.StatusWithDifferences: 0, discover.StatusNotSupported: 0}
		maps.Copy(w.ResourceCounts, a.Summary.Counts)
		for _, b := range a.Blockers {
			w.Blockers = append(w.Blockers, Blocker{AwsId: b.AwsID, Setting: b.Setting})
		}
	}
	return w
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// attributes flattens the typed attributes of a resource to the scalar
// fields the console lists. Policy documents and keys are left out.
func attributes(r discover.Resource) map[string]string {
	out := map[string]string{}
	typed := map[string]any{}
	raw, _ := json.Marshal(r) //nolint:errchkjson // a plain struct of strings, numbers and slices always encodes
	_ = json.Unmarshal(raw, &typed)
	skip := map[string]bool{"document": true, "assume_role_policy": true, "public_key": true, "user_data": true}
	for k, v := range typed {
		obj, ok := v.(map[string]any)
		if !ok || k == "tags" || k == "other" {
			continue
		}
		for fk, fv := range obj {
			key := snake(fk)
			if skip[key] {
				continue
			}
			switch x := fv.(type) {
			case string:
				if x != "" {
					out[key] = x
				}
			case bool:
				out[key] = strconv.FormatBool(x)
			case float64:
				out[key] = fmt.Sprint(x)
			case []any:
				var parts []string
				for _, e := range x {
					if s, ok := e.(string); ok {
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					out[key] = strings.Join(parts, ", ")
				}
			}
		}
	}
	maps.Copy(out, r.Other)
	if r.Volume != nil {
		out["size"], out["type"] = strconv.Itoa(int(r.Volume.SizeGiB)), r.Volume.VolumeType
	}
	if r.Subnet != nil {
		out["availability_zone"] = r.AvailabilityZone
	}
	return out
}

func resourceWire(r discover.Resource, region string) AssessedResource {
	w := AssessedResource{AwsId: r.AwsID, Kind: r.Kind, TerraformType: r.TerraformType, Attributes: attributes(r),
		Status: r.Status, Differences: r.Differences, Evidence: r.Evidence}
	if r.Name != "" {
		w.Name = &r.Name
	}
	if r.AvailabilityZone != "" {
		w.AvailabilityZone = &r.AvailabilityZone
	}
	if region != "" && r.Kind != discover.KindRole && r.Kind != discover.KindRolePolicy && r.Kind != discover.KindManagedPolicy && r.Kind != discover.KindInstanceProfile {
		w.Region = &region
	}
	if w.Differences == nil {
		w.Differences = []string{}
	}
	if w.Evidence == nil {
		w.Evidence = []string{}
	}
	if w.Status == "" {
		w.Status = discover.StatusSupported
	}
	return w
}

func startAssessment(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		ConnectionId string
		Regions      []string
		Selector     string
		ClientToken  string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("ConnectionId", in.ConnectionId); err != nil {
		return nil, err
	}
	p, err := principal(ctx, accountID)
	if err != nil {
		return nil, err
	}
	id, err := d.Jobs.StartAssessment(ctx, p, in.ConnectionId, in.Selector, in.ClientToken)
	if err != nil {
		return nil, err
	}
	return map[string]string{"AssessmentId": id}, nil
}

func describeAssessments(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		AssessmentIds []string
		MaxResults    int
		NextToken     string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	limit, err := pageLimit(len(in.AssessmentIds), in.MaxResults)
	if err != nil {
		return nil, err
	}
	var page []run.AssessmentStatus
	next := ""
	if len(in.AssessmentIds) > 0 {
		for _, id := range in.AssessmentIds {
			a, err := d.Jobs.GetAssessmentStatus(ctx, accountID, id)
			if err != nil {
				return nil, err
			}
			page = append(page, *a)
		}
	} else if page, next, err = d.Jobs.PageAssessments(ctx, accountID, in.NextToken, limit); err != nil {
		return nil, err
	}
	slices.SortFunc(page, func(a, b run.AssessmentStatus) int { return cmp.Compare(b.CreatedAt, a.CreatedAt) })
	out := []Assessment{}
	for i := range page {
		out = append(out, assessmentWire(&page[i]))
	}
	w := map[string]any{"Assessments": out}
	if next != "" {
		w["NextToken"] = next
	}
	return w, nil
}

// maxPage bounds the records that one describe request reads.
const maxPage = 100

func pageLimit(ids, maxResults int) (int, error) {
	if ids > maxPage {
		return 0, awserrors.Errorf(awserrors.ErrorValidationException, "At most %d IDs are allowed.", maxPage)
	}
	switch {
	case maxResults == 0:
		return maxPage, nil
	case maxResults < 1 || maxResults > maxPage:
		return 0, awserrors.Errorf(awserrors.ErrorValidationException, "MaxResults must be from 1 to %d.", maxPage)
	}
	return maxResults, nil
}

func getAssessmentResults(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		AssessmentId string
		Filter       string
		NextToken    string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("AssessmentId", in.AssessmentId); err != nil {
		return nil, err
	}
	st, err := d.Jobs.GetAssessmentStatus(ctx, accountID, in.AssessmentId)
	if err != nil {
		return nil, err
	}
	res, links := []AssessedResource{}, []ResourceLink{}
	out := map[string]any{"Resources": res, "Links": links}
	n := 0
	if in.NextToken != "" {
		if n, err = strconv.Atoi(in.NextToken); err != nil || n < 1 || n >= st.MapPages {
			return nil, awserrors.Errorf(awserrors.ErrorValidationException, "NextToken is not valid.")
		}
	}
	if st.MapPages == 0 {
		return out, nil
	}
	p, err := d.Jobs.GetMapPage(ctx, accountID, in.AssessmentId, n)
	if err != nil {
		return nil, err
	}
	for _, r := range p.Resources {
		if in.Filter != "" && r.Status != in.Filter {
			continue
		}
		res = append(res, resourceWire(r, st.Region))
	}
	for _, l := range p.Links {
		links = append(links, ResourceLink{From: l.From, To: l.To, Type: l.Type, Detail: l.Detail})
	}
	out["Resources"], out["Links"] = res, links
	if n+1 < st.MapPages {
		out["NextToken"] = strconv.Itoa(n + 1)
	}
	return out, nil
}

func startMigration(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		AssessmentId   string
		ClientToken    string
		ServiceRoleArn string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("AssessmentId", in.AssessmentId); err != nil {
		return nil, err
	}
	if in.ServiceRoleArn == "" {
		return nil, run.ErrRoleRequired
	}
	if err := validServiceRole(accountID, in.ServiceRoleArn); err != nil {
		return nil, err
	}
	p, err := principal(ctx, accountID)
	if err != nil {
		return nil, err
	}
	id, err := d.Jobs.StartMigrationWithRole(ctx, p, in.AssessmentId, in.ClientToken, in.ServiceRoleArn, d.roleDelegate(ctx, accountID))
	if err != nil {
		return nil, err
	}
	return map[string]string{"MigrationId": id}, nil
}

func retryMigration(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct{ MigrationId string }
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("MigrationId", in.MigrationId); err != nil {
		return nil, err
	}
	p, err := principal(ctx, accountID)
	if err != nil {
		return nil, err
	}
	err = d.Jobs.RetryMigration(ctx, p, in.MigrationId, d.roleDelegate(ctx, accountID))
	if errors.Is(err, run.ErrRoleReplaced) {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"The role of migration %s was replaced; start a new migration with the role.", in.MigrationId)
	}
	if errors.Is(err, run.ErrRetryNeedsRole) {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"Migration %s was started without a ServiceRoleArn and cannot be retried; start a new migration with a ServiceRoleArn.", in.MigrationId)
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{"MigrationId": in.MigrationId}, nil
}

// fileURI names a generated file for the console's download call.
func fileURI(migrationID, name string) string {
	return "spinifex-migration://" + migrationID + "/" + name
}

func volumeWire(v *run.VolumeCopy) map[string]any {
	w := map[string]any{"SourceVolumeId": v.SourceVolumeID, "SourceSnapshotId": v.SourceSnapshotID, "Name": v.Name,
		"InstanceName": v.InstanceName, "TargetAddress": v.Address, "Device": v.Device, "SizeGiB": v.SizeGiB, "Root": v.Root,
		"Status": v.Status, "BlocksTotal": v.BlocksTotal, "BlocksChecked": v.BlocksChecked, "BlocksZero": v.BlocksZero,
		"BlocksMismatched": v.BlocksMismatched, "MiBps": v.MiBps}
	if v.TargetVolumeID != "" {
		w["TargetVolumeId"] = v.TargetVolumeID
	}
	if v.ImageID != "" {
		w["ImageId"], w["ImageName"] = v.ImageID, v.ImageName
	}
	if v.Error != "" {
		w["StatusMessage"] = v.Error
	}
	return w
}

func bucketWire(b *run.BucketCopy) map[string]any {
	w := map[string]any{"SourceBucket": b.SourceBucket, "TargetBucket": b.TargetBucket, "TargetAddress": b.Address, "Status": b.Status,
		"ObjectsTotal": b.ObjectsTotal, "ObjectsCopied": b.ObjectsCopied, "BytesCopied": b.BytesCopied, "Conflicts": 0,
		"TagsNotCopied": b.TagsNotCopied}
	if b.Error != "" {
		w["StatusMessage"] = b.Error
	}
	return w
}

func appliedWire(a *run.AppliedResource) map[string]any {
	return map[string]any{"Address": a.Address, "Kind": a.Kind, "Name": a.Name, "Action": a.Action, "State": a.State}
}

// migrationWire is the status of a migration. The lists are empty;
// GetMigrationResults reads them one page at a time.
func migrationWire(m *run.MigrationStatus) map[string]any {
	copyStatus, copyProgress := run.StatusRunning, min(100, m.Progress*100/60)
	if m.Phase != run.PhaseCopy {
		copyStatus, copyProgress = run.StatusSucceeded, 100
	} else if m.Status == run.StatusFailed {
		copyStatus = run.StatusFailed
	}
	cp := map[string]any{"CopyTaskId": m.MigrationID + "-copy", "ConnectionId": m.ConnectionID, "AssessmentId": m.AssessmentID,
		"ServiceRoleArn": "", "Pass": "initial", "Status": copyStatus, "Progress": copyProgress, "StatusMessage": "",
		"CreatedAt": m.CreatedAt, "Volumes": []any{}, "Buckets": []any{}, "VolumeCount": m.VolumeCount, "BucketCount": m.BucketCount}
	if copyStatus == run.StatusSucceeded {
		cp["ResultsS3Uri"] = fileURI(m.MigrationID, "copy-results.auto.tfvars.json")
	}
	bundle := map[string]any{"BundleId": m.MigrationID + "-project", "Status": run.StatusSucceeded, "Progress": 100,
		"TargetBucketS3Uri": "", "BundleS3Uri": fileURI(m.MigrationID, "project.zip"),
		"DifferencesS3Uri": fileURI(m.MigrationID, "DIFFERENCES.md")}
	kinds := m.AppliedKinds
	if kinds == nil {
		kinds = map[string]int{}
	}
	w := map[string]any{"MigrationId": m.MigrationID, "AssessmentId": m.AssessmentID, "ConnectionId": m.ConnectionID,
		"Status": m.Status, "Phase": m.Phase, "Progress": m.Progress, "StatusMessage": m.StatusMessage, "CreatedAt": m.CreatedAt,
		"Copy": cp, "Bundle": bundle, "Applied": []any{}, "Planned": m.Planned, "Differences": []string{}, "Log": []string{},
		"AppliedCount": m.AppliedCount, "AppliedKinds": kinds, "DifferenceCount": m.DifferenceCount,
		"ResultsRevision": m.ResultsRevision, "ResultsPages": m.ResultsPages}
	if m.Plan != nil {
		w["Plan"] = map[string]int{"Add": m.Plan.Add, "Import": m.Plan.Import, "Change": m.Plan.Change, "Destroy": m.Plan.Destroy}
	}
	if m.Endpoint != "" {
		w["Endpoint"] = m.Endpoint
	}
	return w
}

func getMigrationResults(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		MigrationId string
		NextToken   string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("MigrationId", in.MigrationId); err != nil {
		return nil, err
	}
	p, err := d.Jobs.GetResultsPage(ctx, accountID, in.MigrationId, in.NextToken)
	if err != nil {
		return nil, err
	}
	vols, buckets, applied := []map[string]any{}, []map[string]any{}, []map[string]any{}
	for i := range p.Volumes {
		vols = append(vols, volumeWire(&p.Volumes[i]))
	}
	for i := range p.Buckets {
		buckets = append(buckets, bucketWire(&p.Buckets[i]))
	}
	for i := range p.Applied {
		applied = append(applied, appliedWire(&p.Applied[i]))
	}
	diffs, log := p.Differences, p.Log
	if diffs == nil {
		diffs = []string{}
	}
	if log == nil {
		log = []string{}
	}
	w := map[string]any{"MigrationId": in.MigrationId, "ResultsRevision": p.Revision, "ResultsPages": p.Pages,
		"Volumes": vols, "Buckets": buckets, "Applied": applied, "Differences": diffs, "Log": log}
	if p.Next != "" {
		w["NextToken"] = p.Next
	}
	return w, nil
}

func describeMigrations(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		MigrationIds []string
		MaxResults   int
		NextToken    string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	limit, err := pageLimit(len(in.MigrationIds), in.MaxResults)
	if err != nil {
		return nil, err
	}
	var page []run.MigrationStatus
	next := ""
	if len(in.MigrationIds) > 0 {
		if page, err = d.Jobs.GetMigrations(ctx, accountID, in.MigrationIds); err != nil {
			return nil, err
		}
	} else if page, next, err = d.Jobs.PageMigrations(ctx, accountID, in.NextToken, limit); err != nil {
		return nil, err
	}
	slices.SortFunc(page, func(a, b run.MigrationStatus) int { return cmp.Compare(b.CreatedAt, a.CreatedAt) })
	out := []map[string]any{}
	for i := range page {
		out = append(out, migrationWire(&page[i]))
	}
	w := map[string]any{"Migrations": out}
	if next != "" {
		w["NextToken"] = next
	}
	return w, nil
}

func getMigrationFile(ctx context.Context, d Deps, accountID string, body []byte) (any, error) {
	var in struct {
		MigrationId string
		FileName    string
		NextToken   string
	}
	if err := decode(body, &in); err != nil {
		return nil, err
	}
	if err := required("MigrationId", in.MigrationId); err != nil {
		return nil, err
	}
	name, wire := in.FileName, in.FileName
	if name == "" || name == "project.zip" {
		name, wire = "project.zip", "spinifex-migration-"+in.MigrationId+".zip"
	}
	part, err := d.Jobs.ReadProjectFile(ctx, accountID, in.MigrationId, name, in.NextToken)
	if errors.Is(err, run.ErrNotFound) {
		return nil, awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "The migration has no file %s.", name)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"FileName": wire, "Body": part.Body, "ContentLength": part.Size}
	if part.Next != "" {
		out["NextToken"] = part.Next
	}
	return out, nil
}
