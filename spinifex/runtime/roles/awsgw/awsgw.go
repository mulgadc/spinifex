// Package awsgw runs the AWS gateway service: the TLS, SigV4-authenticated
// endpoint that routes AWS API calls to the service handlers over NATS.
package awsgw

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/zoneid"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/mulgadc/spinifex/spinifex/operator/consolebranding"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/accountadmission"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/policyauth"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/registryadapt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/bluebottle/pkg/ratelimit"
	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	acmawsapi "github.com/mulgadc/spinifex/spinifex/domains/acm/awsapi"
	admissionquota "github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/domains/ecr"
	ecrauth "github.com/mulgadc/spinifex/spinifex/domains/ecr/auth"
	awsapi "github.com/mulgadc/spinifex/spinifex/domains/ecr/awsapi"
	ecrregistry "github.com/mulgadc/spinifex/spinifex/domains/ecr/registry"
	ecsawsapi "github.com/mulgadc/spinifex/spinifex/domains/ecs/awsapi"
	eksawsapi "github.com/mulgadc/spinifex/spinifex/domains/eks/awsapi"
	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	elbv2awsapi "github.com/mulgadc/spinifex/spinifex/domains/elbv2/awsapi"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	iamawsapi "github.com/mulgadc/spinifex/spinifex/domains/iam/awsapi"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	lambdafunction "github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochreawsapi "github.com/mulgadc/spinifex/spinifex/domains/ochre/awsapi"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsawsapi "github.com/mulgadc/spinifex/spinifex/domains/rds/awsapi"
	route53awsapi "github.com/mulgadc/spinifex/spinifex/domains/route53/awsapi"
	quotasawsapi "github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	sqsworkerapi "github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi/worker"
	sqsrelay "github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	sqsservicestate "github.com/mulgadc/spinifex/spinifex/domains/sqs/servicestate"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	ssmawsapi "github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	stsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sts/awsapi"
	taggingawsapi "github.com/mulgadc/spinifex/spinifex/domains/tagging/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/reconciler"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"
	ingresshttp "github.com/mulgadc/spinifex/spinifex/ingress/http"
	accountlifecycle "github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	operatoradmin "github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/mulgadc/spinifex/spinifex/runtime/daemon"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/hostedlab"
	"github.com/nats-io/nats.go/jetstream"
	toml "github.com/pelletier/go-toml/v2"
)

// startInstanceStatus starts the read-only informer over the live instance
// record space and pairs it with node liveness. The describe path still serves
// from the fan-out and KV; only status synthesis reads the cache. Without it a
// node that stops answering takes its instances out of DescribeInstanceStatus
// entirely, so a dead host reads as no host.
func startInstanceStatus(ctx context.Context, js jetstream.JetStream) ec2instanceapi.StatusSynthesis {
	records := instancecache.New(js, instancecache.Config{
		Bucket:            kvstore.Config{Name: daemon.InstanceStateBucket, History: 1},
		Prefix:            daemon.InstanceRecordPrefix,
		VisibleToCaller:   ec2instance.IsInstanceVisibleToCaller,
		FallbackAccountID: awsidentifiers.GlobalAccountID,
	})
	go records.Run(ctx)
	return ec2instanceapi.StatusSynthesis{
		Records:  records,
		Liveness: instancecache.NewLiveness(js, kvstore.Config{Name: daemon.ClusterStateBucket, History: 1}),
	}
}

var serviceName = "awsgw"

// OIDCJWKSReader is wired into STS here, not beside its own definition in
// domains/eks/cluster, because domains/eks/cluster must not import domains/sts.
// The concrete IAM service is the one holder of the quiesce and fenced-delete
// capabilities; the shared IAMService interface carries neither.
var _ accountlifecycle.IAMBackend = (*iamdomain.IAMServiceImpl)(nil)

var _ stsdomain.ClusterJWKSResolver = (*ekscluster.OIDCJWKSReader)(nil)

var _ rdsawsapi.InstanceTypes = (*ec2instanceapi.InstanceTypeAvailability)(nil)

// AccountStatusReader also serves as the quota override seal's TERMINATING
// precondition, wired here because domains/iam must not import
// domains/admission/quota.
var _ admissionquota.AccountTerminationChecker = (*iamdomain.AccountStatusReader)(nil)

// Version and Commit are set by the cmd package before Start() to pass
// build-time ldflags to the gateway without creating an import cycle.
var (
	version = "dev"
	commit  = "unknown"
)

// SetBuildInfo sets the build-time version and commit for the gateway.
// Call before Start().
func SetBuildInfo(v, c string) {
	version = v
	commit = c
}

// Service runs the AWS gateway: the TLS, SigV4-authenticated endpoint that
// routes AWS API calls to the service handlers over NATS.
type Service struct {
	Config *config.ClusterConfig
}

// New returns the gateway service. cfg must be a *config.ClusterConfig;
// anything else errors.
func New(cfg any) (svc *Service, err error) {
	c, ok := cfg.(*config.ClusterConfig)
	if !ok {
		return nil, fmt.Errorf("invalid config type for awsgw service")
	}
	svc = &Service{
		Config: c,
	}
	return svc, nil
}

func (svc *Service) Start() (int, error) {
	if err := hostprocess.WritePidFileTo(svc.Config.NodeBaseDir(), serviceName, os.Getpid()); err != nil {
		return 0, fmt.Errorf("write pid file: %w", err)
	}
	err := launchService(svc.Config)
	if err != nil {
		return 0, err
	}

	return os.Getpid(), nil
}

// awsgwTOML is the top-level structure of awsgw.toml used to extract the
// ratelimit and quota sections. Other fields are parsed elsewhere (e.g. region,
// debug).
type awsgwTOML struct {
	Ratelimit ratelimit.Config      `toml:"ratelimit"`
	Quota     admissionquota.Limits `toml:"quota"`
	Signup    signupConfig          `toml:"signup"`
}

// signupConfig is the [signup] section governing /admin/CreateAccount.
// MaxAccounts is a pointer so an absent key can take the default while an
// explicit 0 still means uncapped.
type signupConfig struct {
	MaxAccounts *int `toml:"max_accounts"`
}

// defaultSignupMaxAccounts caps self-service account creation when [signup] is
// absent. A cluster that never opted in is unreachable anyway — the endpoint
// needs a principal — so the default costs nothing and bounds the damage a
// leaked signup key can do.
const defaultSignupMaxAccounts = 128

// resolveSignupMaxAccounts applies the default to an absent key.
func resolveSignupMaxAccounts(cfg signupConfig) int {
	if cfg.MaxAccounts == nil {
		return defaultSignupMaxAccounts
	}
	return *cfg.MaxAccounts
}

// wireServiceRegistry builds gw.Services from regs and validates it against
// the legacy dispatch table before the gateway ever serves a request.
func wireServiceRegistry(gw *pipeline.Config, regs ...dispatch.Registration) error {
	b := dispatch.NewBuilder()
	for _, reg := range regs {
		if err := b.Register(reg); err != nil {
			return err
		}
	}
	// S3 is served by the object store, not this gateway; its clients still
	// expect S3's error body when a request for it is rejected here.
	if err := b.DeclareScope("s3", dispatch.ServiceTraits{XMLErrorShape: dispatch.XMLErrorShapeS3, PayloadBody: true}); err != nil {
		return err
	}
	gw.Services = b.Build()
	return gw.ValidateServices()
}

// loadAWSGWConfig reads and parses awsgw.toml once, returning the [ratelimit] and
// [quota] sections together. Both sections default to their zero value (a
// disabled no-op) when absent, so a config without either block stays valid.
func loadAWSGWConfig(path string) (awsgwTOML, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return awsgwTOML{}, fmt.Errorf("read awsgw config %s: %w", path, err)
	}
	var cfg awsgwTOML
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return awsgwTOML{}, fmt.Errorf("parse awsgw config %s: %w", path, err)
	}
	return cfg, nil
}

// brandingRefreshInterval is how often each gateway rereads the console
// branding, well inside the one minute a change may take to show.
const brandingRefreshInterval = 10 * time.Second

// openAccountUsageBucket opens (or idempotently creates) the gateway-owned
// per-account vCPU usage bucket. History is 1: each account key holds a single
// CAS-updated integer counter, so no revision beyond the latest is worth keeping.
func openAccountUsageBucket(ctx context.Context, js jetstream.KeyValueManager) (jetstream.KeyValue, error) {
	return kvstore.GetOrCreateBucket(ctx, js, admissionquota.KVBucketAccountUsage, 1)
}

// openAccountQuotaBucket opens (or idempotently creates) the per-account quota
// override bucket. History is 1: each key holds the current override set, and
// no earlier revision of a limit is worth keeping.
func openAccountQuotaBucket(ctx context.Context, js jetstream.KeyValueManager) (jetstream.KeyValue, error) {
	return kvstore.GetOrCreateBucket(ctx, js, admissionquota.KVBucketAccountQuota, 1)
}

func launchService(config *config.ClusterConfig) error {
	nodeConfig := config.Nodes[config.Node]

	natsConn, err := natsmsg.ConnectNATSWithRetry(netaddr.DialTarget(nodeConfig.NATS.Host), nodeConfig.NATS.ACL.Token, nodeConfig.NATS.CACert)
	if err != nil {
		return err
	}
	defer natsConn.Close()

	// The same cluster CA verifies predastore meta nodes GetStorageStatus
	// dials directly, across every host in the cluster.
	var rootCAs *x509.CertPool
	if nodeConfig.NATS.CACert != "" {
		rootCAs, err = natsmsg.LoadCertPool(nodeConfig.NATS.CACert)
		if err != nil {
			return fmt.Errorf("load cluster CA: %w", err)
		}
	}

	// Append Base dir if config has no leading path
	if nodeConfig.BaseDir != "" && !strings.HasPrefix(nodeConfig.AWSGW.Config, "/") {
		nodeConfig.AWSGW.Config = fmt.Sprintf("%s/%s", nodeConfig.BaseDir, nodeConfig.AWSGW.Config)
	}

	// Load IAM master key from disk (required for all authenticated requests)
	masterKeyPath := filepath.Join(nodeConfig.BaseDir, "config", "master.key")
	masterKey, err := masterkey.ReadShared(masterKeyPath)
	if err != nil {
		return fmt.Errorf("load IAM master key from %s: %w", masterKeyPath, err)
	}

	// Bound to the process lifetime — the server below blocks until exit, so
	// cancelling on return is sufficient to let the background goroutines drain.
	// Every bucket the gateway opens at startup hangs off it too.
	janitorCtx, cancelJanitor := context.WithCancel(context.Background())
	defer cancelJanitor()

	// Initialize IAM service with NATS KV backend (required for auth).
	// On multi-node clusters, JetStream KV requires cluster quorum which may
	// not be available yet if nodes start concurrently. Retry with backoff.
	iamService, err := iamdomain.NewIAMServiceWithRetry(janitorCtx, natsConn, masterKey)
	if err != nil {
		return fmt.Errorf("initialize IAM service: %w", err)
	}

	// STS's web-identity verification resolves EKS-published JWKS through this
	// reader; domains/eks/cluster owns the account-bucket and JWKS-key layout.
	jwksJS, err := jetstream.New(natsConn)
	if err != nil {
		return fmt.Errorf("jetstream client for OIDC JWKS resolver: %w", err)
	}
	jwksResolver := ekscluster.NewOIDCJWKSReader(jwksJS)

	// STS service shares the IAM master key (single envelope for at-rest
	// secrets + session-token HMACs) and resolves roles via IAMService.
	stsService, err := stsdomain.NewSTSServiceImpl(janitorCtx, natsConn, iamService, masterKey, jwksResolver)
	if err != nil {
		return fmt.Errorf("initialize STS service: %w", err)
	}

	// DeleteUser and DeleteRole revoke the deleted principal's sessions through STS.
	iamService.SetSessionRevoker(stsService)

	// External OIDC issuers share one verified resolver; EKS issuers stay offline.
	controlHosts := externalOIDCControlHosts(config)
	localOIDC := iamdomain.LocalOIDC{Clusters: jwksResolver, Hosts: controlHosts}
	externalOIDCCfg := externalOIDCConfig(controlHosts, externalOIDCHostAddrs(config))
	if err := hostedlab.ExternalOIDC(&externalOIDCCfg); err != nil {
		return fmt.Errorf("external OIDC: %w", err)
	}
	brandingRole, err := hostedlab.BrandingRole()
	if err != nil {
		return fmt.Errorf("hosted lab branding role: %w", err)
	}
	boundedNetworkHistory, err := hostedlab.BoundedNetworkHistory()
	if err != nil {
		return fmt.Errorf("hosted lab network history: %w", err)
	}
	externalOIDC := oidcdiscovery.New(externalOIDCCfg)
	startExternalOIDCHostRefresh(janitorCtx, externalOIDC)
	iamService.SetOIDCIssuers(localOIDC, externalOIDC)
	stsService.SetExternalOIDC(localOIDC, externalOIDC, 0)

	// Janitor sweeps expired session credentials.
	go stsService.RunJanitor(janitorCtx)

	// IMDS serves 169.254.169.254 to guest VMs from vpcd, which holds the network
	// capabilities the hardened awsgw sandbox can't grant. awsgw stays the home of
	// STS + IAM, answering the IMDS handler's control-plane RPCs over NATS.
	if _, err := stsService.SubscribeIMDSResponder(natsConn); err != nil {
		return fmt.Errorf("subscribe IMDS STS responder: %w", err)
	}
	if _, err := iamService.SubscribeIMDSResponders(natsConn); err != nil {
		return fmt.Errorf("subscribe IMDS IAM responders: %w", err)
	}

	// Expose the in-process STS presigned-URL verify over NATS for the
	// in-cluster eks-token-webhook (STS is gateway-local, not otherwise on the
	// bus). Bound to the process lifetime via natsConn.Close on return.
	tokenVerifySub, err := registerEKSTokenVerify(natsConn, stsService)
	if err != nil {
		return fmt.Errorf("subscribe EKS token verify: %w", err)
	}
	defer func() {
		if err := tokenVerifySub.Unsubscribe(); err != nil {
			slog.Warn("EKS token verify: unsubscribe failed", "err", err)
		}
	}()

	// First boot: consume bootstrap.json → seed IAM users into NATS KV → delete file.
	// Check data directory first (production: /var/lib/spinifex/awsgw/), then
	// awsgw subdir (dev: ~/spinifex/awsgw/), then legacy config dir.
	bootstrapPath := findBootstrapFile(nodeConfig.BaseDir)
	data, err := iamdomain.LoadBootstrapData(bootstrapPath)
	switch {
	case err == nil:
		slog.Info("Bootstrap file found, seeding IAM users")
		if err := iamService.SeedBootstrap(data); err != nil {
			return fmt.Errorf("seed bootstrap from bootstrap.json: %w", err)
		}
		if err := os.Remove(bootstrapPath); err != nil {
			slog.Warn("Failed to delete bootstrap file", "path", bootstrapPath, "err", err)
		} else {
			slog.Info("Bootstrap complete, bootstrap.json deleted")
		}
	case os.IsNotExist(err):
		// No bootstrap file — normal after first boot
	default:
		return fmt.Errorf("load bootstrap from %s: %w", bootstrapPath, err)
	}

	// Load the awsgw config once: [ratelimit] throttling and [quota] per-account
	// service quotas. A load error leaves both at their zero value (disabled).
	awsgwTomlPath := filepath.Join(nodeConfig.BaseDir, "config", "awsgw", "awsgw.toml")
	awsgwCfg, err := loadAWSGWConfig(awsgwTomlPath)
	if err != nil {
		slog.Warn("Failed to load awsgw config, throttling and quotas disabled", "err", err)
	}
	throttleCfg := awsgwCfg.Ratelimit
	quotaCfg := awsgwCfg.Quota
	signupMaxAccounts := resolveSignupMaxAccounts(awsgwCfg.Signup)

	// OCI Distribution v2 registry: blob/manifest bytes stream straight to
	// predastore from the gateway; repo/tag/manifest metadata and in-progress
	// uploads are owned by the daemon and reached over NATS request/reply. The
	// /v2 auth bridge resolves the per-request account from a verified token.
	objStore := objectstore.NewS3ObjectStoreFromConfig(
		netaddr.DialTarget(nodeConfig.Predastore.Host),
		nodeConfig.Predastore.Region,
		nodeConfig.Predastore.AccessKey,
		nodeConfig.Predastore.SecretKey,
	)
	ecrMeta := ecr.NewNATSMetaStore(natsConn)
	ecrRegistry := ecrregistry.NewRegistry(objStore, ecrMeta, config.Bootstrap.AccountID)

	// Lifecycle expiry sweep applies each repo's stored lifecycle policy and
	// deletes the expired set via the registry GC path. It runs here (not the
	// daemon) because only the gateway holds the object store. Bound to the same
	// lifetime context as the STS janitor.
	lifecycleSweeper := ecrregistry.NewLifecycleSweeper(
		ecrRegistry, activeAccountIDs(iamService), ecrregistry.DefaultLifecycleSweepInterval)
	go lifecycleSweeper.Run(janitorCtx)

	// Lambda code copies live in a Regional system bucket reached through a
	// scoped role session. Nothing is provisioned until the store is first used.
	lambdaCodeStore, err := newLambdaCodeStore(codeStoreWiring{
		Region:          nodeConfig.Region,
		Node:            config.Node,
		Endpoint:        netaddr.DialTarget(nodeConfig.Predastore.Host),
		PresignEndpoint: lambdaPresignEndpoint(nodeConfig.Predastore.Host, nodeConfig.AdvertiseIP),
		SigningRegion:   nodeConfig.Predastore.Region,
		RootAccessKey:   nodeConfig.Predastore.AccessKey,
		RootSecretKey:   nodeConfig.Predastore.SecretKey,
	}, iamService, stsService)
	if err != nil {
		return err
	}
	lambdaKey, err := masterkey.New(masterKey)
	if err != nil {
		return fmt.Errorf("lambda environment key: %w", err)
	}
	// Built but routed only in test-link builds: Lambda stays out of the public
	// router until its runtime image exists.
	lambdaMappings := lambdaMappingStore(natsConn)
	lambdaEventSources := newESMRuntime(lambdaMappings, stsService, nodeConfig.Region)
	lambdaDeps := lambdaawsapi.Deps{
		Meta: lambdafunction.NewNATSClient(natsConn),
		Codes: func(ctx context.Context) (lambdaawsapi.CodeStore, error) {
			store, err := lambdaCodeStore.Store(ctx)
			if err != nil {
				return nil, err
			}
			return store, nil
		},
		Roles:  iamdomain.NewRoleResolver(iamService),
		Trusts: lambdaRoleTrusts(iamService),
		AEAD:   lambdaKey.AEAD,
		Exec:   lambdaTestExecutor(natsConn, config.Node, lambdaCodeStore, stsService, lambdaKey.AEAD),
		Mappings: func(ctx context.Context) (lambdaawsapi.MappingStore, error) {
			return lambdaMappings(ctx)
		},
		Sources: lambdaEventSources.sources(),
	}
	lambdaControlPlane := lambdaawsapi.NewRegistration(lambdaDeps)

	// ECR auth bridge: load (or first-run create) the ES256 signing key from the
	// cluster-replicated awsgw-keys KV bucket, then build the token issuer
	// (GetAuthorizationToken) and verifier (/v2 Authorization). The bridge reads
	// and rotates its keys under the janitor lifetime context.
	js, err := jetstream.New(natsConn)
	if err != nil {
		return fmt.Errorf("jetstream client: %w", err)
	}
	signingKey, verifyKeys, err := ecrauth.LoadOrCreateSigningKey(janitorCtx, js, masterKey)
	if err != nil {
		return fmt.Errorf("ECR auth bridge: load signing key: %w", err)
	}
	ecrAudience := "ecr." + nodeConfig.Region + "." + config.AWS.ServicesDomain

	// The ECR registry is served on this gateway's own host:port; advertise both so
	// docker login/tag/push reach it without DNS — the account comes from the auth
	// token. Prefer a concrete AWSGW bind host; when it is unspecified (0.0.0.0/::)
	// fall back to AdvertiseIP, the off-host dial target carried in the server cert
	// SANs (the same host EKS workers dial), so the returned URI resolves without
	// DNS. Only when neither is concrete does the per-account parity name apply.
	registryHost, registryPort := ecr.RegistryAddress(nodeConfig.AWSGW.Host, nodeConfig.AdvertiseIP)
	ecrEndpoint := awsapi.RepositoryEndpoint{
		Region:         nodeConfig.Region,
		ServicesDomain: config.AWS.ServicesDomain,
		RegistryHost:   registryHost,
		RegistryPort:   registryPort,
	}

	// Bedrock provider credentials: per-account keys live in the
	// bedrock-credentials KV bucket; OCHRE_ANTHROPIC_API_KEY seeds an optional
	// platform-wide default so accounts work before onboarding their own key.
	bedrockPlatformDefaults := map[string]string{}
	if key := os.Getenv("OCHRE_ANTHROPIC_API_KEY"); key != "" {
		bedrockPlatformDefaults["anthropic"] = key
	}
	bedrockCredentials := ochre.NewCredentialStore(js, masterKey, bedrockPlatformDefaults)

	// Bedrock self-host weights: a model's serving spec (VRAM, instance type,
	// vLLM args) ships in-tree, but which staged snapshot serves it is
	// deployment-local state. tieredCatalog/GetFoundationModel read this
	// through the package-level resolver rather than a parameter, since they
	// are called from gateway/bedrock.go's fixed-arity route table.
	ochre.SetWeightsResolver(ochre.NewWeightsStore(js))

	// Bedrock model access: grants live in the bedrock-model-access KV bucket
	// and are deny-by-default, so a fresh deployment serves no models until an
	// operator grants them (spx admin ochre access grant).
	bedrockAccess := ochre.NewModelAccessStore(js)

	// Deny-by-default would otherwise leave a fresh install with a catalog
	// nobody can see, so seed the platform admin account — the operator's own
	// account, created by spx admin init — with the full catalog on first
	// start. Tenant accounts are unaffected and still begin with no access.
	// Best-effort: the gateway must serve even if this fails, and because the
	// marker is written only on success, the next start retries.
	if seeded, err := bedrockAccess.SeedAccountGrants(context.Background(), awsidentifiers.DefaultAccountID(), ochre.CatalogModelIDs()); err != nil {
		slog.Warn("Bedrock model access: seeding admin grants failed, will retry on next start",
			"accountID", awsidentifiers.DefaultAccountID(), "err", err)
	} else if seeded {
		slog.Info("Bedrock model access: seeded admin account with the model catalog",
			"accountID", awsidentifiers.DefaultAccountID(), "models", len(ochre.CatalogModelIDs()))
	}

	// Bedrock self-host endpoints: OCHRE_VLLM_ENDPOINTS pins a modelId=baseURL
	// pair to a fixed address, and anything not pinned resolves through the
	// daemon's endpoint registry, which launches a serving VM on first use.
	// OCHRE_COLD_START_WAIT optionally holds a cold call that long rather than
	// returning ModelNotReadyException at once. Unset (the default) keeps the
	// fail-fast contract: cold start is minutes, which no client retry spans.
	bedrockEndpoints := parseBedrockEndpoints(os.Getenv("OCHRE_VLLM_ENDPOINTS"))
	bedrockEndpointSvc := ochre.NewNATSEndpointService(natsConn)
	bedrockEndpointResolver := ochre.NewDynamicEndpointResolver(
		bedrockEndpointSvc, bedrockEndpoints, 0,
		ochre.WithColdStartWait(parseColdStartWait(os.Getenv("OCHRE_COLD_START_WAIT"))))

	// Guardrail topicPolicy's semantic match reuses this same endpoint
	// resolver (the one every self-hosted model, including the embedding
	// model, already resolves through) rather than standing up a second one.
	//
	// A pinned OCHRE_VLLM_ENDPOINTS entry for the embedding model bypasses
	// the daemon's own readiness lifecycle entirely (DynamicEndpointResolver
	// resolves it from the static map before ever asking svc), so on
	// restart awsgw has no signal that the co-resident TEI hasn't bound its
	// port yet. Pass that one base URL through as a warm-up target so
	// NewEmbedder background-probes it and fails closed cleanly instead of
	// dialing a connection-refused port.
	var bedrockEmbedderWarmupEndpoints []string
	if baseURL, ok := bedrockEndpoints[ochre.DefaultEmbeddingModel]; ok {
		bedrockEmbedderWarmupEndpoints = append(bedrockEmbedderWarmupEndpoints, baseURL)
	}
	bedrockEmbedder := ochre.NewEmbedder(bedrockEndpointResolver, bedrockEmbedderWarmupEndpoints...)

	// Bedrock provisioned throughput: commitment metadata lives in the
	// bedrock-provisioned KV bucket (gateway control plane), while the pinned
	// endpoint it commits to is requested through the same NATS endpoint
	// service the dynamic resolver above uses, via an adapter satisfying
	// the narrow EndpointProvisioner.
	bedrockProvisioned := ochre.NewProvisionedStore(js, nodeConfig.Region,
		ochre.NewProvisionedEndpointAdapter(bedrockEndpointSvc))

	// Bedrock guardrails: control-plane CRUD only at this stage — the record
	// stores the full policy config so a later stage's filter engine and
	// inference enforcement can read it back, but nothing enforces it yet.
	bedrockGuardrails := ochre.NewGuardrailStore(js, nodeConfig.Region)

	// bedrock-agent knowledge-base + data-source resource metadata: gateway-
	// owned (D-arch), opened directly against JetStream the same way the
	// bedrock stores above are, rather than a second NATS hop through the
	// daemon. bedrockAgentVector forwards CreateIndex/Ingest/DescribeJob/
	// ListJobs/etc to .9's daemon-side VectorService over NATS.
	bedrockAgentKB := ochrevector.NewKBStore(js)
	bedrockAgentDataSources := ochrevector.NewDataSourceStore(js)
	bedrockAgentVector := ochrevector.NewNATSVectorService(natsConn)

	// Bedrock invocation records: every Converse/InvokeModel call (streaming
	// or not) is published to the invocation stream, then fanned out by
	// deliveryConsumer to any account with a configured destination bucket
	// and a metadata-only log line. bedrockLoggingConfig separately gates
	// whether the record written to that bucket includes body text.
	bedrockLoggingConfig := ochre.NewLoggingConfigStore(js)
	if _, err := ochre.EnsureInvocationStream(janitorCtx, js); err != nil {
		return fmt.Errorf("bedrock: ensure invocation stream: %w", err)
	}
	deliveryConsumer, err := ochre.EnsureDeliveryConsumer(janitorCtx, js)
	if err != nil {
		return fmt.Errorf("bedrock: ensure invocation delivery consumer: %w", err)
	}
	bedrockRecorder := ochre.NewStreamRecorder(js, bedrockLoggingConfig)
	go ochre.NewDeliveryConsumer(objStore, bedrockLoggingConfig).Run(janitorCtx, deliveryConsumer)

	// Bedrock usage/cost metering: a second durable consumer on the same
	// invocation stream (LimitsPolicy retention lets both see every message)
	// updates per-account/model/period counters, deduping on RequestID so
	// at-least-once redelivery never double-counts. bedrockPrices resolves
	// KV price overrides over the catalog's in-tree defaults.
	bedrockUsage := ochre.NewUsageStore(js)
	bedrockPrices := ochre.NewPriceStore(js)
	usageConsumer, err := ochre.EnsureUsageConsumer(janitorCtx, js)
	if err != nil {
		return fmt.Errorf("bedrock: ensure usage metering consumer: %w", err)
	}
	go ochre.NewUsageConsumer(bedrockUsage, bedrockPrices).Run(janitorCtx, usageConsumer)

	// nodeIDs is the configured cluster node set, in the same namespace as the
	// daemon reply header, so a fan-out's completeness can be judged by
	// responder identity rather than by count.
	nodeIDs := slices.Collect(maps.Keys(config.Nodes))

	ecrIssuer := ecrauth.NewIssuer(signingKey, ecrAudience)
	ecrVerifier := ecrauth.NewVerifier(verifyKeys, ecrAudience)
	credentials := credverify.New(iamService, stsService)
	admission := accountadmission.New(iamService)
	ecrBridge, err := ecrregistry.NewBridge(registryadapt.Config(ecrregistry.BridgeConfig{
		Registry:  ecrRegistry,
		Verifier:  ecrVerifier,
		Issuer:    ecrIssuer,
		Admission: admission,
		Region:    nodeConfig.Region,
	}, credentials, policyauth.New(iamService)))
	if err != nil {
		return fmt.Errorf("ECR registry bridge: %w", err)
	}
	registryHosts := ingresshttp.NewHostMatcher(config.AWS.ServicesDomain, "dkr", "ecr")
	nodes := &NodeDiscovery{NATS: natsConn, Expected: len(config.Nodes)}
	go nodes.Run(janitorCtx)
	// Every gateway keeps its own copy of the console branding, so the public
	// route never waits on NATS. The bucket opens lazily, so a branding store
	// that is down cannot stop the gateway.
	branding := &operatoradmin.ConsoleBranding{
		Store: consolebranding.Store{KV: &consolebranding.LazyBucket{JS: js}},
		Cache: &consolebranding.Cache{},
	}
	go branding.Cache.Run(janitorCtx, branding.Store, brandingRefreshInterval)
	brandingRoutes := consolebranding.Handler{Cache: branding.Cache}
	// The daemon creates the cluster config bucket; the gateway seeds the
	// activation record once it exists and keeps a copy for the header.
	activationSvc := &activation.Service{
		Store:   activation.Store{Open: kvstore.NewBucket(js, kvstore.Config{Name: daemon.ClusterConfigBucket, AttachOnly: true}).KV},
		API:     activation.NewClient(),
		Version: version,
	}
	go activationSvc.Run(janitorCtx, activation.Seed{
		ClusterID: config.Operator.ClusterID, Email: config.Operator.Email, Activation: config.Operator.Activation,
	})
	publicRoutes := PublicRoutes(ekscluster.NewOIDCPublisher(jwksJS), registryHosts.Middleware(ecrBridge.Handler()), brandingRoutes, activation.NewHandler(activationSvc))

	ecrControlPlane := awsapi.NewRegistration(awsapi.Deps{
		Registry:           awsapi.NewRegistryActionService(ecrRegistry, ecrRegistry, ecrRegistry, ecrRegistry),
		LifecyclePreview:   awsapi.NewLifecyclePreviewActionService(ecrMeta, ecrRegistry),
		Repository:         awsapi.NewRepositoryActionService(ecrMeta, ecrEndpoint),
		AuthorizationToken: awsapi.NewAuthorizationTokenActionService(ecrIssuer, ecrEndpoint),
		NATS:               natsConn,
	})
	acmControlPlane := acmawsapi.NewRegistration(acmawsapi.Deps{NATS: natsConn})
	route53ControlPlane := route53awsapi.NewRegistration(route53awsapi.Deps{NATS: natsConn})

	// Parameter Store: parameters live in the spinifex-ssm-parameters KV bucket, read and
	// written in process like the bedrock credential store, with SecureString
	// values sealed under the deployment master key.
	ssmStore, err := ssm.Open(janitorCtx, js, masterKey)
	if err != nil {
		return fmt.Errorf("awsgw: open SSM parameter store: %w", err)
	}
	ssmControlPlane := ssmawsapi.NewRegistration(ssmawsapi.Deps{Parameters: ssmStore})
	taggingControlPlane := taggingawsapi.NewRegistration(taggingawsapi.Deps{
		Aggregator: newTaggingAggregator(natsConn, nodeConfig.Region),
	})
	// Rotate the ECR signing key on a 30-day cadence, retaining the previous keys
	// until their tokens expire. The rotator keeps the issuer/verifier current as
	// keys roll. Bound to the same lifetime context as the STS janitor.
	keyRotator, err := ecrauth.NewRotator(janitorCtx, js, masterKey, ecrIssuer, ecrVerifier)
	if err != nil {
		return fmt.Errorf("ECR auth bridge: signing-key rotator: %w", err)
	}
	go keyRotator.Run(janitorCtx)

	var throttler *ratelimit.Throttler
	if throttleCfg.Enabled {
		throttler = ratelimit.New(throttleCfg)
		defer throttler.Stop()
	}

	// Per-account service quotas. Only the enabled path opens the gateway-owned
	// usage KV bucket, leaving existing default-off gateways untouched; a disabled
	// config builds a no-op Service whose Exempt short-circuits every check.
	var usageBucket, quotaOverrides jetstream.KeyValue
	if quotaCfg.Enabled {
		usageBucket, err = openAccountUsageBucket(janitorCtx, js)
		if err != nil {
			return fmt.Errorf("init account usage bucket: %w", err)
		}
		quotaOverrides, err = openAccountQuotaBucket(janitorCtx, js)
		if err != nil {
			return fmt.Errorf("init account quota bucket: %w", err)
		}
	}
	quotaSvc := admissionquota.New(quotaCfg, usageBucket)
	quotaSvc.SetOverrides(quotaOverrides)

	// Seal precondition: the quota owner's only fact from IAM, read directly
	// rather than through the gateway's cached IAMService, so a seal sees a
	// TERMINATING flip the moment IAM commits it.
	quotaSvc.SetAccountTerminationChecker(iamdomain.NewAccountStatusReader(js))
	// SealAccountOverrides opens the override bucket itself when this
	// gateway's quotas are disabled, so the seal subject works regardless of
	// quotaCfg.Enabled and never touches the bucket at startup.
	quotaSvc.SetJetStream(js)

	quotaSealSub, err := registerQuotaOverrideSeal(natsConn, quotaSvc)
	if err != nil {
		return fmt.Errorf("subscribe quota override seal: %w", err)
	}
	defer func() {
		if err := quotaSealSub.Unsubscribe(); err != nil {
			slog.Warn("Quota override seal: unsubscribe failed", "err", err)
		}
	}()

	// Served whatever the gateway's [quota] setting: the claim is about this
	// binary's override writers, not about whether quotas are enabled.
	quotaSealCapSub, err := registerQuotaOverrideSealCapability(natsConn, config.Node)
	if err != nil {
		return fmt.Errorf("subscribe quota override seal capability: %w", err)
	}
	if quotaSealCapSub != nil {
		defer func() {
			if err := quotaSealCapSub.Unsubscribe(); err != nil {
				slog.Warn("Quota override seal capability: unsubscribe failed", "err", err)
			}
		}()
	}

	// Bedrock token quota reads the stream-fed usage counters built above,
	// independent of whether the standing-infra dimensions are enabled.
	quotaSvc.SetBedrockUsage(bedrockUsage)

	// Composed after the quota service and the instance cache it consumes.
	// Without the status synthesis a node that stops answering takes its
	// instances out of DescribeInstanceStatus entirely, so a dead host reads as
	// no host.
	zoneIDs, err := zoneid.NewResolver(js, nodeConfig.Region, nodeConfig.AZShortCode)
	if err != nil {
		return fmt.Errorf("zone id resolver: %w", err)
	}
	ec2ControlPlane := newEC2Registration(ec2Wiring{
		NATS:           natsConn,
		IAM:            iamService,
		Quota:          quotaSvc,
		ActiveNodes:    nodes.ActiveNodes,
		ExpectedNodes:  len(config.Nodes),
		NodeIDs:        nodeIDs,
		AZ:             nodeConfig.AZ,
		ZoneIDs:        zoneIDs,
		RegistryHost:   registryHost,
		RegistryPort:   registryPort,
		InstanceStatus: startInstanceStatus(janitorCtx, js),
	})
	serviceQuotasControlPlane := quotasawsapi.NewRegistration(quotasawsapi.Deps{Limits: serviceQuotaLimits(quotaSvc)})
	// Composed after the quota service because ELBv2 enforces and reports the
	// load balancer cap through it.
	elbv2ControlPlane := elbv2awsapi.NewRegistration(elbv2awsapi.Deps{NATS: natsConn, Quota: quotaSvc})
	rdsControlPlane := rdsawsapi.NewRegistration(rdsawsapi.Deps{
		NATS: natsConn,
		InstanceTypes: ec2instanceapi.InstanceTypeAvailability{
			NATS:    natsConn,
			NodeIDs: func() []string { return nodeIDs },
		},
		Quota: quotaSvc,
	})
	iamControlPlane := iamawsapi.NewRegistration(iamawsapi.Deps{
		IAM: iamService,
		CountInstanceProfileAssociations: func(ctx context.Context, accountID, profileARN string) (int, error) {
			return ec2instanceapi.CountInstanceProfileAssociations(ctx, natsConn, nodes.DiscoverNow(ctx), accountID, profileARN)
		},
	})
	ecsControlPlane := ecsawsapi.NewRegistration(ecsawsapi.Deps{NATS: natsConn, Roles: iamdomain.NewRoleResolver(iamService)})
	eksControlPlane := eksawsapi.NewRegistration(eksawsapi.Deps{NATS: natsConn, Roles: iamdomain.NewRoleResolver(iamService)})
	bedrockControlPlane := ochreawsapi.NewRegistration(ochreawsapi.Deps{
		Credentials: bedrockCredentials,
		Endpoints:   bedrockEndpointResolver,
		Access:      bedrockAccess,
		Recorder:    bedrockRecorder,
		Logging:     bedrockLoggingConfig,
		Provisioned: bedrockProvisioned,
		Guardrails:  bedrockGuardrails,
		Embedder:    bedrockEmbedder,
		KB:          bedrockAgentKB,
		DataSources: bedrockAgentDataSources,
		Vector:      bedrockAgentVector,
		Quota:       quotaSvc,
	})
	migrationEnvironment := migrationEnv{
		NATS: natsConn, STS: stsService, NodeID: config.Node, Region: nodeConfig.Region,
		GatewayURL: lambdaPresignEndpoint(nodeConfig.AWSGW.Host, nodeConfig.AdvertiseIP),
		S3URL:      lambdaPresignEndpoint(nodeConfig.Predastore.Host, nodeConfig.AdvertiseIP),
		CAPath:     nodeConfig.NATS.CACert, WorkDir: migrationWorkDir(nodeConfig.BaseDir),
		ConnectTemplateURL: nodeConfig.Migration.ConnectTemplateURL,
		Objects:            objStore, Bucket: nodeConfig.Predastore.Bucket,
		Roster: capability.Roster{Gateways: config.NodesRunning("awsgw"), Daemons: config.NodesRunning("daemon")},
	}
	migrationDeps, migrationControlPlanes := migrationSetup(janitorCtx, js, masterKey, nodeConfig.Migration.Enabled, migrationEnvironment)
	migrationCleanup := startMigrationCleanup(janitorCtx, js, migrationDeps, migrationEnvironment)
	// Served whatever the gateway's [migration] setting, so a disabled gateway
	// still answers the probe of an enabled one.
	migrationCapSub, err := capability.Serve(natsConn, migrationv1.RoleGateway, config.Node,
		migrationGatewayWiring(nodeConfig.Migration.Enabled, migrationDeps, migrationCleanup).For(migrationv1.RoleGateway))
	if err != nil {
		return fmt.Errorf("subscribe migration capability: %w", err)
	}
	if migrationCapSub != nil {
		defer func() {
			if err := migrationCapSub.Unsubscribe(); err != nil {
				slog.Warn("Migration capability: unsubscribe failed", "err", err)
			}
		}()
	}
	stsDeps := stsawsapi.Deps{STS: stsService, IAM: iamService}
	stsControlPlane := stsawsapi.NewRegistration(stsDeps)
	// The relay hands queued SQS work to the worker polling this gateway; the
	// gate answers ServiceUnavailable until an operator enables SQS.
	sqsGate := &sqsservicestate.Gate{JS: js, Region: nodeConfig.Region, TTL: 2 * time.Second}
	sqsRelay := &sqsrelay.Relay{Admit: sqsGate.Open}
	sqsControlPlane := sqsRegistrations(sqsRelay, registryHost, registryPort)
	// Set once the gateway is composed, so status reports the registry it serves.
	var composedServices *dispatch.Registry
	// The bounded history is seeded from retained tests at start, so its reads
	// never list them.
	networkTests := operatoradmin.NewKVNetworkTests(js)
	if boundedNetworkHistory {
		defer networkTests.WithBoundedHistory().StartIndexSeed(janitorCtx)()
	}
	operatorAdminDeps := operatorDeps(iamService, config, operatoradmin.Deps{
		Version:     version,
		Commit:      commit,
		NATS:        natsConn,
		RootCAs:     rootCAs,
		ActiveNodes: nodes.ActiveNodes,
		ModelAccess: bedrockAccess,
		Credentials: bedrockCredentials,
		Access:      bedrockAccess,

		NetworkTests:           networkTests,
		Quota:                  quotaSvc,
		Branding:               branding,
		Activation:             activationSvc,
		BrandingRoleARN:        brandingRole,
		BucketStore:            objStore,
		SignupMaxAccounts:      signupMaxAccounts,
		Region:                 nodeConfig.Region,
		SQSWorkerPolling:       sqsRelay.WorkerPresent,
		SQSTenantAPIRegistered: func() bool { return sqsServed(composedServices) },
	})
	cleanupRetry := newStartupRetry(time.Now, time.Sleep)
	operatorAdminDeps = withPlatformCleaner(operatorAdminDeps, cleanupRetry, func() (accountlifecycle.PlatformCleaner, error) {
		return platformCleaner(janitorCtx, &nodeConfig, natsConn, js, operatorAdminDeps.NodeIDs)
	})
	operatorAdminDeps = withComputeCleaners(operatorAdminDeps, cleanupRetry, func() (accountlifecycle.ComputeStage, accountlifecycle.StorageStage, error) {
		return computeCleaners(janitorCtx, &nodeConfig, natsConn, js, operatorAdminDeps.NodeIDs, objStore)
	})
	operatorControlPlane := operatoradmin.NewRegistration(operatorAdminDeps)
	// Every gateway scans for account deletions whose holder died; the fenced
	// takeover makes any number of them safe.
	defer operatorAdminDeps.StartDeletionResumer(janitorCtx)()
	// The SQS worker's internal surface binds its buckets per request and never
	// creates them, so it refuses every caller until a worker launch has.
	sqsWorkerDeps := sqsworkerapi.JetStreamDeps(js)
	sqsWorkerDeps.Work = sqsRelay
	sqsWorkerControlPlane := sqsworkerapi.NewRegistration(sqsWorkerDeps)
	gw, err := composeGateway(gatewayInputs{
		Debug:        nodeConfig.AWSGW.Debug,
		Region:       nodeConfig.Region,
		NATS:         natsConn,
		IAM:          iamService,
		Credentials:  credentials,
		Admission:    admission,
		PublicRoutes: publicRoutes,
		PreAuth:      []dispatch.PreAuth{stsawsapi.NewPreAuth(stsDeps)},
	}, slices.Concat([]dispatch.Registration{ecrControlPlane, acmControlPlane, route53ControlPlane, serviceQuotasControlPlane, ssmControlPlane, taggingControlPlane, elbv2ControlPlane, rdsControlPlane, iamControlPlane, stsControlPlane, operatorControlPlane, ecsControlPlane, eksControlPlane, bedrockControlPlane, sqsWorkerControlPlane}, migrationControlPlanes, []dispatch.Registration{ec2ControlPlane}, sqsControlPlane, lambdaTestRoutes(lambdaControlPlane))...)
	if err != nil {
		return fmt.Errorf("awsgw: %w", err)
	}
	composedServices = gw.Services
	gw.Throttler = throttler

	// Leader-locked vCPU reconcile: the only path that lowers the counter,
	// recomputing it from the running-plus-stopped sweep so out-of-band
	// terminations free quota. Started only when quotas are enabled so default-off
	// gateways spin no ticker.
	if quotaCfg.Enabled {
		holder, _ := os.Hostname()
		lease := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(js), admissionquota.KeyReconcile, holder)
		go runQuotaReconcile(janitorCtx, quotaSvc, lease, js, activeAccountIDs(iamService), len(config.Nodes))
	}

	// Bedrock RPM enforcement is local and immediate (never gated on
	// quotaCfg.Enabled); this loop only pushes a periodic observability
	// snapshot to KV and is itself a no-op when the RPM dimension is
	// disabled.
	go quotaSvc.RunBedrockRPMSync(janitorCtx, js)

	handler := gw.SetupRoutes()
	lambdaEventSources.start(janitorCtx, handler, lambdaDeps, sqsEndpoint(registryHost, registryPort))

	// Load TLS certificate
	cert, err := tls.LoadX509KeyPair(nodeConfig.AWSGW.TLSCert, nodeConfig.AWSGW.TLSKey)
	if err != nil {
		return fmt.Errorf("load TLS cert: %w", err)
	}

	// WriteTimeout is deliberately absent: it is a total deadline rather than an
	// idle one, so any value below the RDS command channel's 20s long poll kills
	// every poll mid-flight and strands agents on a channel no command reaches.
	server := &http.Server{
		Addr:              nodeConfig.AWSGW.Host,
		Handler:           activationSvc.Header(handler),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			Certificates:     []tls.Certificate{cert},
			NextProtos:       []string{"h2", "http/1.1"},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: tlsconfig.Curves,
		},
	}

	stopSignals := make(chan os.Signal, 1)
	signal.Notify(stopSignals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(stopSignals)

	slog.Info("AWS Gateway listening", "addr", nodeConfig.AWSGW.Host)
	if err := serveUntilStopped(server, stopSignals, migrationDeps, gatewayExitWait); err != nil {
		slog.Error("Failed to start TLS listener", "err", err)
		os.Exit(1)
	}

	return nil
}

// gatewayExitWait bounds the wait for the migration exit after the listener
// closes. It is longer than the exit's own 10 s bound.
const gatewayExitWait = 20 * time.Second

// gatewayServer is the listener serveUntilStopped runs.
type gatewayServer interface {
	ListenAndServeTLS(certFile, keyFile string) error
	Close() error
}

var _ gatewayServer = (*http.Server)(nil)

// serveUntilStopped serves until a stop signal, then drains, closes the
// listener and records the migration exit. It returns after that exit, bounded
// by wait, so the caller's NATS connection is still open while it is written.
func serveUntilStopped(server gatewayServer, stop <-chan os.Signal, deps migrationawsapi.Deps, wait time.Duration) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		sig := <-stop
		slog.Info("AWS Gateway stopping", "signal", sig.String())
		drainMigrations(deps, migrationDrainTimeout)
		_ = server.Close()
		exitMigrations(deps)
	}()
	if err := server.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	select {
	case <-done:
	case <-time.After(wait):
		slog.Warn("AWS migration exit not finished before the gateway stopped", "wait_ms", otelsetup.Millis(wait))
	}
	return nil
}

// serviceQuotaLimits reads the same resolved account limits that gate
// CreateVpc and AllocateAddress. A failed read must not advertise a fallback.
func serviceQuotaLimits(s *admissionquota.Service) func(context.Context, string) (*quotasawsapi.Limits, error) {
	return func(ctx context.Context, accountID string) (*quotasawsapi.Limits, error) {
		if s.Exempt(accountID) {
			return nil, nil
		}
		_, limits, err := s.GetAccountQuota(ctx, accountID)
		if err != nil {
			return nil, err
		}
		return &quotasawsapi.Limits{VPCs: limits.VPCs, ElasticIPs: limits.EIPs}, nil
	}
}

// runQuotaReconcile drives the per-account vCPU reconcile off changes to the
// instance record space rather than a ticker: a change to one instance costs
// that one account's recompute, and the resync sweeps every account as the
// backstop. Each pass is guarded by lease, the quota reconcile leader lease, so
// exactly one gateway sweeps at a time across a multi-gateway deployment. The
// lease is distinct from vpcd's so the two loops never block each other. It
// runs until ctx is cancelled.
func runQuotaReconcile(ctx context.Context, quota *admissionquota.Service, lease *kvsync.Lease,
	js jetstream.JetStream, accounts admissionquota.AccountLister, replicas int) {
	cfg := kvstore.Config{Name: daemon.InstanceStateBucket, History: 1}
	list := admissionquota.RecordVCPULister(
		kvstore.New[vm.InstanceRecord](js, cfg), daemon.InstanceRecordPrefix)

	// Leadership is taken per pass rather than held, matching the other
	// reconcile loops: the lock keeps two gateways off the same counters, it is
	// not what keeps this loop alive.
	underLeader := func(run func() error) error {
		release, elected := reconcile.AcquireLeader(ctx, lease)
		if !elected {
			return nil
		}
		defer release()
		return run()
	}

	reconciler.Run(ctx, reconciler.Config{
		Name:    "quota",
		Sources: []reconciler.Source{reconciler.Fixed(kvstore.NewBucket(js, cfg), daemon.InstanceRecordPrefix+"*")},
		// No revisit deadline either way: a counter only moves when an instance
		// record does, and that is a KV write the watch already sees.
		Reconcile: func(ctx context.Context) (time.Duration, error) {
			return 0, underLeader(func() error { return quota.Reconcile(ctx, accounts, list) })
		},
		ReconcileKey: func(ctx context.Context, accountID string) (time.Duration, error) {
			return 0, underLeader(func() error { return quota.ReconcileAccount(ctx, accountID, list) })
		},
		KeyFor: quotaKeyFor,
		Resync: admissionquota.ReconcileInterval,
	})
}

// quotaKeyFor maps an instance record update onto the account whose counter it
// dirties, which is quota's unit of work: fifty instances changing in one
// account are one recompute. A delete carries no value to read the account
// from, so it reports ok=false and the loop falls back to a whole-set pass —
// which is also the pass that lowers the counter for the instance that went.
func quotaKeyFor(entry jetstream.KeyValueEntry) ([]string, bool) {
	if entry.Operation() != jetstream.KeyValuePut {
		return nil, false
	}
	accountID, ok := admissionquota.AccountForRecord(entry.Value())
	if !ok {
		return nil, false
	}
	return []string{accountID}, true
}

// accountLister is the slice of IAMService the lifecycle sweeper needs.
type accountLister interface {
	ListAccounts() ([]*iamdomain.Account, error)
}

// activeAccountIDs adapts IAMService.ListAccounts into the account-ID enumerator
// the ECR lifecycle sweeper expects, including only ACTIVE accounts.
func activeAccountIDs(iam accountLister) func() ([]string, error) {
	return func() ([]string, error) {
		accounts, err := iam.ListAccounts()
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(accounts))
		for _, acct := range accounts {
			if acct.Status == iamdomain.AccountStatusActive {
				ids = append(ids, acct.AccountID)
			}
		}
		return ids, nil
	}
}

// findBootstrapFile returns the first existing bootstrap.json candidate path,
// or the primary path if none exist.
func findBootstrapFile(baseDir string) string {
	candidates := []string{
		filepath.Join(baseDir, "bootstrap.json"),
		filepath.Join(baseDir, "awsgw", "bootstrap.json"),
		filepath.Join(baseDir, "config", "bootstrap.json"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return candidates[0]
}

// parseBedrockEndpoints parses a comma-separated list of modelId=baseURL pairs
// into a map for the bedrock self-host endpoint resolver. Malformed or empty
// entries are skipped. Returns nil for empty input.
// parseColdStartWait reads OCHRE_COLD_START_WAIT as a Go duration. An
// unparseable or negative value is logged and ignored rather than fatal: a
// typo in an optional tuning knob must not stop the gateway from serving.
func parseColdStartWait(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		slog.Warn("awsgw: ignoring malformed OCHRE_COLD_START_WAIT", "value", raw, "err", err)
		return 0
	}
	return d
}

func parseBedrockEndpoints(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	endpoints := map[string]string{}
	index := 0
	for pair := range strings.SplitSeq(raw, ",") {
		index++
		modelID, baseURL, ok := strings.Cut(pair, "=")
		modelID = strings.TrimSpace(modelID)
		baseURL = strings.TrimSpace(baseURL)
		if !ok || modelID == "" || baseURL == "" {
			// The entry is not logged: its URL can carry credentials.
			slog.Warn("awsgw: skipping malformed OCHRE_VLLM_ENDPOINTS entry", "position", index)
			continue
		}
		endpoints[modelID] = baseURL
	}
	if len(endpoints) == 0 {
		return nil
	}
	return endpoints
}

// operatorDeps binds the concrete IAM service, the only holder of the quiesce
// and fenced-delete capabilities, and the configured node sets onto the /admin
// dependencies. A missing Termination would answer every account deletion with
// InternalError.
func operatorDeps(iamService *iamdomain.IAMServiceImpl, config *config.ClusterConfig, d operatoradmin.Deps) operatoradmin.Deps {
	d.IAM = iamService
	d.Termination = iamService
	return withClusterNodes(d, config)
}

// withClusterNodes sets the configured node sets teardown reaches: the
// daemon on every node, and the gateway only on nodes that run awsgw. An
// empty gateway set would fail every account termination closed. NodeID names
// this gateway as the holder of a deletion job.
func withClusterNodes(d operatoradmin.Deps, config *config.ClusterConfig) operatoradmin.Deps {
	d.NodeID = config.Node
	d.ExpectedNodes = len(config.Nodes)
	d.NodeIDs = slices.Sorted(maps.Keys(config.Nodes))
	d.GatewayNodeIDs = config.NodesRunning("awsgw")
	return d
}
