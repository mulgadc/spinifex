// Package predastore is the ObjectStore for a Predastore cluster. Object and
// bucket operations are the generic S3 store. GetStatus reports the cluster
// state from a StatusSource that the caller injects, so this package does not
// import the CLI or NATS.
package predastore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
)

// ClusterStatus is the cluster state as the gateway's GetStorageStatus action
// reports it. The JSON tags are the names in that response.
type ClusterStatus struct {
	Encoding  Encoding   `json:"encoding"`
	MetaNodes []MetaNode `json:"meta_nodes"`
	BlobNodes []BlobNode `json:"blob_nodes"`
}

// Encoding is the erasure coding of the cluster.
type Encoding struct {
	Type         string `json:"type"`
	DataShards   int    `json:"data_shards"`
	ParityShards int    `json:"parity_shards"`
}

// MetaNode is one meta node and its Raft state.
type MetaNode struct {
	ID         int    `json:"id"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Healthy    bool   `json:"healthy"`
	State      string `json:"state,omitempty"`
	Leader     string `json:"leader,omitempty"`
	Term       string `json:"term,omitempty"`
	CommitIdx  string `json:"commit_index,omitempty"`
	AppliedIdx string `json:"applied_index,omitempty"`
}

// BlobNode is one blob node.
type BlobNode struct {
	ID   int    `json:"id"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// StatusSource reads the cluster state once.
type StatusSource func(context.Context) (*ClusterStatus, error)

// Cluster health values, with the text that the console badge shows.
const (
	ClusterHealthy  = "Healthy"
	ClusterDegraded = "Degraded"
	ClusterUnknown  = "Unknown"
)

// ClusterHealth is the console badge rule: every meta node must answer, and
// every node that reports Raft state must name the same, non-empty leader.
func ClusterHealth(nodes []MetaNode) string {
	if len(nodes) == 0 {
		return ClusterUnknown
	}
	leaders := map[string]struct{}{}
	for _, n := range nodes {
		if !n.Healthy {
			return ClusterDegraded
		}
		if n.State != "" {
			leaders[n.Leader] = struct{}{}
		}
	}
	if _, empty := leaders[""]; empty || len(leaders) > 1 {
		return ClusterDegraded
	}
	return ClusterHealthy
}

// Config has the fields of the node's Predastore configuration, plus the CA
// bundle and the status source.
type Config struct {
	Host         string
	Region       string
	AccessKey    string
	SecretKey    string
	CABundle     string
	StatusSource StatusSource
}

// Store is a Predastore cluster.
type Store struct {
	*s3compat.Store

	host   string
	status StatusSource
}

var _ objectprovider.ObjectStore = (*Store)(nil)

// New builds a Store. It sends no request.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.StatusSource == nil {
		return nil, fmt.Errorf("%w: a StatusSource is required", objectprovider.ErrInvalidArgument)
	}
	if cfg.AccessKey == "" {
		return nil, fmt.Errorf("%w: Predastore credentials are required", objectprovider.ErrInvalidArgument)
	}
	s3store, err := s3compat.New(ctx, s3compat.Config{
		Endpoint:  cfg.Host,
		Region:    cfg.Region,
		CABundle:  cfg.CABundle,
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
	})
	if err != nil {
		return nil, err
	}
	return &Store{Store: s3store, host: cfg.Host, status: cfg.StatusSource}, nil
}

// GetStatus makes one call to the StatusSource and no S3 request.
func (s *Store) GetStatus(ctx context.Context, _ objectprovider.GetStatusRequest) (*objectprovider.Status, error) {
	return ReadStatus(ctx, s.host, s.status), nil
}

// source is a StatusSource that reports a nil cluster as an error.
func source(read StatusSource) StatusSource {
	return func(ctx context.Context) (*ClusterStatus, error) {
		cluster, err := read(ctx)
		if err == nil && cluster == nil {
			err = errors.New("status source returned no cluster status")
		}
		return cluster, err
	}
}

// ReadStatus is the status of the cluster at endpoint, from one call to read.
// It needs no Predastore credentials. A read error is HealthUnavailable with a
// fixed message, because the error text can hold a URL. A cluster that is not
// healthy is HealthDegraded.
func ReadStatus(ctx context.Context, endpoint string, read StatusSource) *objectprovider.Status {
	status := &objectprovider.Status{Provider: "predastore", Endpoint: displayEndpoint(endpoint)}
	start := time.Now()
	cluster, err := source(read)(ctx)
	status.Latency = time.Since(start)
	if err != nil {
		status.Health = objectprovider.HealthUnavailable
		status.Details = []objectprovider.StatusSection{{
			Title:  "Error",
			Fields: []objectprovider.StatusField{{Name: "Error", Value: "the status source failed"}},
		}}
		return status
	}

	health := ClusterHealth(cluster.MetaNodes)
	status.Health = objectprovider.HealthDegraded
	if health == ClusterHealthy {
		status.Health = objectprovider.HealthHealthy
	}
	status.Details = clusterSections(cluster, health)
	return status
}

// displayEndpoint removes user information, the query and the fragment from
// the endpoint, so that a status never shows a credential. A value with no
// scheme is read as https, and a value with no host is shown as "endpoint".
func displayEndpoint(endpoint string) string {
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "endpoint"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// clusterSections formats cells as the storage status command prints them:
// "-" for an empty value, and Healthy or Unreachable for a meta node.
func clusterSections(cluster *ClusterStatus, health string) []objectprovider.StatusSection {
	encoding := "-"
	if cluster.Encoding.Type != "" {
		encoding = fmt.Sprintf("%s RS(%d,%d)", cluster.Encoding.Type, cluster.Encoding.DataShards, cluster.Encoding.ParityShards)
	}
	summary := objectprovider.StatusSection{
		Title: "Predastore",
		Fields: []objectprovider.StatusField{
			{Name: "Encoding", Value: encoding},
			{Name: "Meta Nodes", Value: strconv.Itoa(len(cluster.MetaNodes))},
			{Name: "Blob Nodes", Value: strconv.Itoa(len(cluster.BlobNodes))},
			{Name: "Cluster Health", Value: health},
		},
	}

	meta := &objectprovider.StatusTable{Columns: []string{"NODE", "HOST", "PORT", "HEALTH", "STATE", "LEADER", "TERM", "COMMIT INDEX", "APPLIED INDEX"}}
	for _, n := range cluster.MetaNodes {
		nodeHealth := "Unreachable"
		if n.Healthy {
			nodeHealth = "Healthy"
		}
		meta.Rows = append(meta.Rows, []string{
			strconv.Itoa(n.ID), n.Host, strconv.Itoa(n.Port), nodeHealth,
			orDash(n.State), orDash(n.Leader), orDash(n.Term), orDash(n.CommitIdx), orDash(n.AppliedIdx),
		})
	}

	blob := &objectprovider.StatusTable{Columns: []string{"NODE", "HOST", "PORT"}}
	for _, n := range cluster.BlobNodes {
		blob.Rows = append(blob.Rows, []string{strconv.Itoa(n.ID), n.Host, strconv.Itoa(n.Port)})
	}

	return []objectprovider.StatusSection{
		summary,
		{Title: "Meta Nodes", Table: meta},
		{Title: "Blob Nodes", Table: blob},
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
