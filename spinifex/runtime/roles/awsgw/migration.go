package awsgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// migrationHTTPTimeout bounds one outbound call to AWS.
const migrationHTTPTimeout = 15 * time.Second

// migrationJobHTTPTimeout bounds one call of a copy, which can move a block
// or an object part.
const migrationJobHTTPTimeout = 5 * time.Minute

// migrationEnv is where the jobs reach this cluster. Empty fields disable
// the jobs; the connection actions still work.
type migrationEnv struct {
	NATS       *nats.Conn
	STS        run.LocalSessions
	NodeID     string
	Region     string
	GatewayURL string
	S3URL      string
	CAPath     string
	WorkDir    string
}

// migrationRegistration serves the connection actions. A gateway that cannot
// open the migration CA still starts; the actions then answer unavailable.
func migrationRegistration(ctx context.Context, js jetstream.JetStream, masterKey []byte, env migrationEnv) migrationawsapi.Deps {
	svc, kv, err := migrationConnections(ctx, js, masterKey)
	if err != nil {
		slog.WarnContext(ctx, "AWS migration connections unavailable", "err", err)
		return migrationawsapi.Deps{}
	}
	deps := migrationawsapi.Deps{Connections: svc}
	jobs, err := migrationJobs(ctx, svc, kv, env)
	if err != nil {
		slog.WarnContext(ctx, "AWS migration jobs unavailable", "err", err)
		return deps
	}
	deps.Jobs = jobs
	return deps
}

func migrationConnections(ctx context.Context, js jetstream.JetStream, masterKey []byte) (*connect.Service, jetstream.KeyValue, error) {
	kv, err := connect.OpenBucket(ctx, js)
	if err != nil {
		return nil, nil, fmt.Errorf("open migration bucket: %w", err)
	}
	ca, err := connect.LoadOrCreateCA(ctx, kv, masterKey, time.Now())
	if err != nil {
		return nil, nil, err
	}
	iss, err := issuer.New(ca.Cert, ca.Key(), ca.ClusterID, nil)
	if err != nil {
		return nil, nil, err
	}
	httpc := &http.Client{Timeout: migrationHTTPTimeout}
	return &connect.Service{
		Store:    &connect.KVStore{KV: kv},
		CA:       ca,
		Issuer:   iss,
		Sessions: &issuer.Client{HTTP: httpc},
		Identity: &connect.STSReader{HTTP: httpc},
	}, kv, nil
}

func migrationJobs(ctx context.Context, svc *connect.Service, kv jetstream.KeyValue, env migrationEnv) (*run.Service, error) {
	if env.NATS == nil || env.STS == nil || env.GatewayURL == "" || env.S3URL == "" || env.WorkDir == "" {
		return nil, fmt.Errorf("gateway or S3 endpoint unknown")
	}
	caPEM, err := os.ReadFile(env.CAPath)
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("cluster CA %s holds no certificate", env.CAPath)
	}
	local := &http.Client{Timeout: migrationJobHTTPTimeout, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, MaxIdleConnsPerHost: 32}}
	remote := &http.Client{Timeout: migrationJobHTTPTimeout, Transport: &http.Transport{MaxIdleConnsPerHost: 32}}
	cache := issuer.NewCache(svc.Issuer, svc.Sessions, svc, nil)
	return &run.Service{
		Store:       &run.Store{KV: kv},
		Connections: svc,
		AWS:         cache,
		Local:       env.STS,
		Volumes:     &providerVolumes{provider: ebsprovider.NewNATSProvider(env.NATS, 30*time.Second), nodeID: env.NodeID},
		Tofu:        &run.ExecRunner{},
		Background:  ctx,
		Config: run.Config{
			Region: env.Region,
			Endpoints: generate.Endpoints{EC2: env.GatewayURL, ELBv2: env.GatewayURL, IAM: env.GatewayURL,
				STS: env.GatewayURL, S3: env.S3URL},
			GuestS3Endpoint: env.S3URL,
			CAPath:          env.CAPath,
			CAPEM:           caPEM,
			WorkDir:         env.WorkDir,
			HTTP:            local,
			AWSHTTP:         remote,
		},
	}, nil
}

// migrationWorkDir is where the generated projects are applied.
func migrationWorkDir(baseDir string) string {
	if d := os.Getenv("SPINIFEX_BASE_DIR"); d != "" {
		return filepath.Join(d, "migration")
	}
	if baseDir != "" {
		return filepath.Join(baseDir, "migration")
	}
	return ""
}

// providerVolumes publishes a volume on this node through the EBS provider.
type providerVolumes struct {
	provider ebsprovider.EBSProvider
	nodeID   string
}

var _ run.Volumes = (*providerVolumes)(nil)

func (v *providerVolumes) Publish(ctx context.Context, accountID, volumeID string) (string, error) {
	pub, err := v.provider.PublishVolume(ebsprovider.WithAccountID(ctx, accountID), ebsprovider.PublishVolumeRequest{
		Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: v.nodeID})
	if err != nil {
		return "", err
	}
	if pub == nil || pub.Export.Kind != ebsprovider.ExportKindNBD || pub.Export.NBD == nil {
		return "", fmt.Errorf("volume %s is not served over NBD", volumeID)
	}
	return pub.Export.NBD.NBDURI, nil
}

func (v *providerVolumes) Unpublish(ctx context.Context, accountID, volumeID string) error {
	_, err := v.provider.UnpublishVolume(ebsprovider.WithAccountID(ctx, accountID), ebsprovider.UnpublishVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: v.nodeID})
	return err
}
