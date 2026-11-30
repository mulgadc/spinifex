package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Check is one result of VerifyMigration.
type Check struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type stateFile struct {
	Resources []struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Instances []struct {
			Attributes map[string]any `json:"attributes"`
		} `json:"instances"`
	} `json:"resources"`
}

func (st stateFile) attrs(tfType string) []map[string]any {
	var out []map[string]any
	for _, r := range st.Resources {
		if r.Type != tfType {
			continue
		}
		for _, in := range r.Instances {
			out = append(out, in.Attributes)
		}
	}
	return out
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// Verify checks the migrated workload: instances, targets, data volumes,
// bucket contents and an HTTP answer from the load balancer.
func (s *Service) Verify(ctx context.Context, p Principal, migrationID string) ([]Check, error) {
	m, err := s.GetMigration(ctx, p.AccountID, migrationID)
	if err != nil {
		return nil, err
	}
	pending := func(id, label string) Check {
		return Check{ID: id, Label: label, Status: "pending", Detail: "The migration has not finished."}
	}
	if m.Status != StatusSucceeded {
		return []Check{pending("instances", "Instances run from their copied root volumes"), pending("targets", "Load balancer targets are healthy"),
			pending("volume", "Data volumes are attached"), pending("bucket", "Bucket object count matches the source"),
			pending("http", "The application answers through the load balancer")}, nil
	}
	raw, err := os.ReadFile(filepath.Join(s.Config.WorkDir, p.AccountID, migrationID, "terraform.tfstate"))
	if err != nil {
		return nil, fmt.Errorf("read the applied state: %w", err)
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("decode the applied state: %w", err)
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return nil, err
	}
	result := func(id, label string, ok bool, detail string) Check {
		status := "passed"
		if !ok {
			status = "failed"
		}
		return Check{ID: id, Label: label, Status: status, Detail: detail}
	}
	var checks []Check

	var ids []string
	for _, a := range st.attrs("aws_instance") {
		ids = append(ids, str(a, "id"))
	}
	running, names := 0, []string{}
	if len(ids) > 0 {
		out, err := s.localEC2(lc).DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
		if err == nil {
			for _, r := range out.Reservations {
				for _, in := range r.Instances {
					if in.State != nil && in.State.Name == "running" {
						running++
					}
					for _, t := range in.Tags {
						if aws.ToString(t.Key) == "Name" {
							names = append(names, aws.ToString(t.Value))
						}
					}
				}
			}
		}
	}
	checks = append(checks, result("instances", "Instances run from their copied root volumes", len(ids) > 0 && running == len(ids),
		fmt.Sprintf("%d of %d running: %s", running, len(ids), strings.Join(names, ", "))))

	healthy, total := 0, 0
	for _, tg := range st.attrs("aws_lb_target_group") {
		out, err := s.localELB(lc).DescribeTargetHealth(ctx, &elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(str(tg, "arn"))})
		if err != nil {
			continue
		}
		for _, d := range out.TargetHealthDescriptions {
			total++
			if d.TargetHealth != nil && d.TargetHealth.State == "healthy" {
				healthy++
			}
		}
	}
	checks = append(checks, result("targets", "Load balancer targets are healthy", total > 0 && healthy == total,
		fmt.Sprintf("%d of %d targets healthy", healthy, total)))

	att := st.attrs("aws_volume_attachment")
	var det []string
	for _, a := range att {
		det = append(det, str(a, "volume_id")+" at "+str(a, "device_name")+" on "+str(a, "instance_id"))
	}
	checks = append(checks, result("volume", "Data volumes are attached", len(att) > 0, strings.Join(det, "; ")))

	for _, b := range m.Buckets {
		n, err := s.countObjects(ctx, lc, b.TargetBucket)
		detail := fmt.Sprintf("%d of %d objects in %s", n, b.ObjectsTotal, b.TargetBucket)
		if err != nil {
			detail = err.Error()
		}
		checks = append(checks, result("bucket", "Bucket object count matches the source", err == nil && n == b.ObjectsTotal, detail))
	}

	if m.Endpoint != "" {
		c := &http.Client{Timeout: 10 * time.Second}
		url := "http://" + m.Endpoint + "/"
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := c.Do(req)
		if err != nil {
			checks = append(checks, result("http", "The application answers through the load balancer", false, err.Error()))
		} else {
			_ = resp.Body.Close()
			checks = append(checks, result("http", "The application answers through the load balancer", resp.StatusCode == http.StatusOK,
				fmt.Sprintf("HTTP %d from %s", resp.StatusCode, url)))
		}
	}
	return checks, nil
}

func (s *Service) countObjects(ctx context.Context, lc localCredentials, bucket string) (int64, error) {
	var n int64
	p := s3.NewListObjectsV2Paginator(s.localS3(lc), &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return n, err
		}
		n += int64(len(out.Contents))
	}
	return n, nil
}
