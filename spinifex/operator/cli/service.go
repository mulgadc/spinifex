package cli

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mulgadc/bluebottle/pkg/otelsetup"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/dns"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instance/state"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock"
	"github.com/mulgadc/spinifex/spinifex/runtime/daemon"
	"github.com/mulgadc/spinifex/spinifex/runtime/hostedlab"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/nats"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/northstar"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/ocibsd"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/predastore"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/qemunbdd"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/qmpcollector"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/spinifexui"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/vpcd"
	"github.com/mulgadc/spinifex/spinifex/runtime/service"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var serviceCmd = &cobra.Command{
	Use:   "service",
	Short: "Manage Spinifex services",
}

// initTelemetry installs the JSON slog default (trace-stamping) and the OTel
// providers for a service process. The returned func flushes exporters and
// must be deferred; with no OTLP endpoint configured both are no-ops.
func initTelemetry(serviceName string, debug bool) func() {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	otelsetup.SetDefaultJSONLogger(serviceName, level)

	shutdown, err := otelsetup.Init(context.Background(), serviceName,
		otelsetup.WithEnvironmentFallback("SPINIFEX_CI_ENV"))
	if err != nil {
		slog.Warn("otel init", "service", serviceName, "error", err)
		return func() {}
	}
	return func() {
		if err := shutdown(context.Background()); err != nil {
			slog.Warn("otel shutdown", "service", serviceName, "error", err)
		}
	}
}

var predastoreCmd = &cobra.Command{
	Use:   "predastore",
	Short: "Manage the predastore service",
}

var viperblockCmd = &cobra.Command{
	Use:   "viperblock",
	Short: "Manage the viperblock service",
}

var natsCmd = &cobra.Command{
	Use:   "nats",
	Short: "Manage the nats service",
}

var spinifexCmd = &cobra.Command{
	Use:   "spinifex",
	Short: "Manage the spinifex service",
}

var awsgwCmd = &cobra.Command{
	Use:   "awsgw",
	Short: "Manage the awsgw (AWS gateway) service",
}

var vpcdCmd = &cobra.Command{
	Use:   "vpcd",
	Short: "Manage the vpcd (VPC daemon) service",
}

var spinifexUICmd = &cobra.Command{
	Use:     "spinifex-ui",
	Aliases: []string{"ui", "spinifexui"},
	Short:   "Manage the spinifex-ui service",
}

// predastoreBind is the local predastore bind host, port and host_id derived
// directly from spinifex.toml.
type predastoreBind struct {
	Host   string
	Port   int
	HostID int
}

// derivePredastoreBind reads this node's [nodes.<node>.predastore] section
// straight from viper's raw values (populated by the config.LoadConfig call
// that must precede it), not from clusterConfig.Nodes[...].Predastore.Host —
// LoadConfig rewrites 0.0.0.0 to 127.0.0.1 there for the local node, a
// normalization for callers that DIAL predastore, not for the address
// predastore itself binds to.
//
// host_id resolves to 0 when spinifex.toml omits the key. That names no
// [[host]] of the predastore topology, so the start command rejects it rather
// than substituting one.
func derivePredastoreBind(clusterConfig *config.ClusterConfig) (predastoreBind, error) {
	node := clusterConfig.Node
	bindKey := "nodes." + node + ".predastore.host"
	raw := viper.GetString(bindKey)
	if raw == "" {
		return predastoreBind{}, fmt.Errorf("nodes.%s.predastore.host not set in cluster config", node)
	}

	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return predastoreBind{}, fmt.Errorf("parse nodes.%s.predastore.host %q: %w", node, raw, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return predastoreBind{}, fmt.Errorf("parse nodes.%s.predastore.host port %q: %w", node, portStr, err)
	}

	return predastoreBind{Host: host, Port: port, HostID: clusterConfig.Nodes[node].Predastore.HostID}, nil
}

var predastoreStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the predastore service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Add your start logic here
		fmt.Println("Starting predastore service...")

		// Get the port from the flags
		port := viper.GetInt("predastore-port")
		host := viper.GetString("predastore-host")
		basePath := viper.GetString("predastore-base-path")
		hostID := viper.GetInt("predastore-host-id")

		// Derive bind host/port/host-id from spinifex.toml when its path is
		// known and the caller hasn't explicitly overridden them — replaces
		// predastore-start.sh, which used to do this derivation and exec us.
		if cfgFile := viper.GetString("config"); cfgFile != "" {
			clusterConfig, err := config.LoadConfig(cfgFile)
			if err != nil {
				return fmt.Errorf("load cluster config file: %w", err)
			}
			bind, err := derivePredastoreBind(clusterConfig)
			if err != nil {
				return fmt.Errorf("derive predastore bind config: %w", err)
			}
			if !viper.IsSet("predastore-host") {
				host = bind.Host
			}
			if !viper.IsSet("predastore-port") {
				port = bind.Port
			}
			if !viper.IsSet("predastore-host-id") {
				hostID = bind.HostID
			}
		}

		// Required, no default: the host id selects the [[host]] of the
		// predastore topology this process runs, and nothing can guess it.
		if hostID <= 0 {
			return fmt.Errorf("host id is not set (--host-id, SPINIFEX_PREDASTORE_HOST_ID or host_id in spinifex.toml)")
		}

		configPath := viper.GetString("predastore-config-path")

		if configPath == "" {
			return fmt.Errorf("config path is not set")
		}

		tlsCert := viper.GetString("predastore-tls-cert")

		if tlsCert == "" {
			return fmt.Errorf("TLS cert is not set")
		}

		tlsKey := viper.GetString("predastore-tls-key")

		if tlsKey == "" {
			return fmt.Errorf("TLS key is not set")
		}

		encryptionKeyFile := viper.GetString("predastore-encryption-key-file")

		if encryptionKeyFile == "" {
			return fmt.Errorf("encryption key file is not set")
		}

		defer initTelemetry("predastore", false)()

		service, err := service.New("predastore", &predastore.Config{
			Port:       port,
			Host:       host,
			BasePath:   basePath,
			ConfigPath: configPath,
			TlsCert:    tlsCert,
			TlsKey:     tlsKey,

			EncryptionKeyFile: encryptionKeyFile,

			HostID: hostID,
		})

		if err != nil {
			return fmt.Errorf("create predastore service: %w", err)
		}

		if _, err := service.Start(); err != nil {
			return fmt.Errorf("start predastore service: %w", err)
		}

		fmt.Println("Predastore service started", service)
		return nil
	},
}

// Repeat for viperblock.
var viperblockStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the viperblock service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting viperblock service...")

		cfgFile := viper.GetString("config")

		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}

		fmt.Println("Loading config from:", cfgFile)

		// TODO: Support ENV vars, CLI, otherwise revert to config.LoadConfig()
		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		// A reinstalled unit can outlive its mask on a node with another
		// provider, which would answer the same subjects.
		if err := requireEBSProvider(clusterConfig, config.EBSProviderViperblockd); err != nil {
			return err
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		natsHost := viper.GetString("nats-host")

		if natsHost != "" {
			fmt.Println("Overwriting natsHost:", natsHost)
			nodeConfig.NATS.Host = natsHost
		}

		s3Host := viper.GetString("s3-host")

		if s3Host != "" {
			fmt.Println("Overwriting s3host:", s3Host)
			nodeConfig.Predastore.Host = s3Host
		}

		s3Bucket := viper.GetString("s3-bucket")

		if s3Bucket != "" {
			fmt.Println("Overwriting s3bucket:", s3Bucket)
			nodeConfig.Predastore.Bucket = s3Bucket
		}

		s3Region := viper.GetString("s3-region")

		if s3Region != "" {
			fmt.Println("Overwriting s3Region:", s3Region)
			nodeConfig.Predastore.Region = s3Region
		}

		accessKey := viper.GetString("access-key")
		if accessKey != "" {
			fmt.Println("Overwriting access-key: ****")
			nodeConfig.Predastore.AccessKey = accessKey
		}

		secretKey := viper.GetString("secret-key")
		if secretKey != "" {
			fmt.Println("Overwriting secret-key: ****")
			nodeConfig.Predastore.SecretKey = secretKey
		}

		baseDir := viper.GetString("base-dir")
		if baseDir != "" {
			fmt.Println("Overwriting base-dir:", baseDir)
			nodeConfig.Predastore.BaseDir = baseDir
		}

		// Apply changes back to cluster config
		clusterConfig.Nodes[clusterConfig.Node] = nodeConfig

		pluginPath := viper.GetString("plugin-path")

		if pluginPath == "" {
			err := fmt.Errorf("plugin-path must be defined")
			slog.Error(err.Error())
			return err
		}

		// Check plugin path exists
		if _, err := os.Stat(pluginPath); os.IsNotExist(err) {
			err := fmt.Errorf("plugin-path does not exist: %s", pluginPath)
			slog.Error(err.Error())
			return err
		}

		// Resolve sharded WAL setting: default false unless explicitly set to true
		shardWAL := false
		if nodeConfig.Viperblock.ShardWAL != nil {
			shardWAL = *nodeConfig.Viperblock.ShardWAL
		}

		// Resolve chunk GC setting: default false unless explicitly set to true.
		// GC is not a per-volume toggle — flipping it on applies to every VB this
		// node constructs (nbdkit plugin + volume service).
		gcEnabled := false
		if nodeConfig.Viperblock.GCEnabled != nil {
			gcEnabled = *nodeConfig.Viperblock.GCEnabled
		}

		readCache := nodeConfig.Viperblock.ReadCacheEnabled()

		encryptionKeyFile := nodeConfig.Viperblock.EncryptionKeyFile
		if envKey := viper.GetString("viperblock-encryption-key-file"); envKey != "" {
			encryptionKeyFile = envKey
		}

		debug := viper.GetBool("viperblock-debug")

		defer initTelemetry("viperblockd", debug)()

		service, err := service.New("viperblock", &viperblock.Config{
			NatsHost:              nodeConfig.NATS.Host,
			NatsPeers:             clusterConfig.NATSPeers(clusterConfig.Node),
			NatsToken:             nodeConfig.NATS.ACL.Token,
			NatsCACert:            nodeConfig.NATS.CACert,
			PluginPath:            pluginPath,
			S3Host:                nodeConfig.Predastore.Host,
			Bucket:                nodeConfig.Predastore.Bucket,
			Region:                nodeConfig.Predastore.Region,
			AccessKey:             nodeConfig.Predastore.AccessKey,
			SecretKey:             nodeConfig.Predastore.SecretKey,
			BaseDir:               nodeConfig.Predastore.BaseDir,
			NodeName:              clusterConfig.Node,
			ShardWAL:              shardWAL,
			GCEnabled:             gcEnabled,
			CompactMaxBytesPerSec: nodeConfig.Viperblock.CompactMaxBytesPerSec,
			WALBaseDir:            nodeConfig.Viperblock.WALBaseDir,
			ReadCache:             readCache,
			ReadCacheDir:          nodeConfig.Viperblock.ReadCacheDir,
			EncryptionKeyFile:     encryptionKeyFile,
			Threads:               nodeConfig.EBS.ResolvedThreads(),
			CacheSizeMB:           nodeConfig.EBS.ResolvedCacheSizeMB(),
			Debug:                 debug,
		})

		// Exit non-zero, or systemd records a clean stop and Restart=on-failure
		// never fires. Startup here can fail for reasons that clear on their own —
		// during formation the JetStream bucket has no leader yet — and a node that
		// silently keeps a dead EBS provider fails every volume request with "no
		// responders" until someone restarts it by hand.
		if err != nil {
			return fmt.Errorf("create viperblock service: %w", err)
		}

		_, err = service.Start()

		if err != nil {
			return fmt.Errorf("start viperblock service: %w", err)
		}

		fmt.Println("Viperblock service started")
		return nil
	},
}

// requireEBSProvider refuses to start a provider service on a node whose
// configured provider is another one; an unset provider is viperblockd.
func requireEBSProvider(clusterConfig *config.ClusterConfig, want string) error {
	if got := clusterConfig.Nodes[clusterConfig.Node].EBS.ResolvedProvider(); got != want {
		return fmt.Errorf("[nodes.%s.ebs] provider is %q, not %q", clusterConfig.Node, got, want)
	}
	return nil
}

var qemunbdCmd = &cobra.Command{
	Use:   "qemunbd",
	Short: "Manage the qemunbd service",
}

// Repeat for qemunbd. It answers the same ebs.provider.v1.* subjects as
// viperblock, so the two must never run against the same NATS cluster
// together.
var qemunbdStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the qemunbd service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting qemunbd service...")

		cfgFile := viper.GetString("config")

		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}

		fmt.Println("Loading config from:", cfgFile)

		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		natsHost := viper.GetString("nats-host")

		if natsHost != "" {
			fmt.Println("Overwriting natsHost:", natsHost)
			nodeConfig.NATS.Host = natsHost
		}

		baseDir := viper.GetString("base-dir")
		if baseDir != "" {
			fmt.Println("Overwriting base-dir:", baseDir)
			nodeConfig.Predastore.BaseDir = baseDir
		}

		// Apply changes back to cluster config
		clusterConfig.Nodes[clusterConfig.Node] = nodeConfig

		debug := viper.GetBool("qemunbd-debug")

		defer initTelemetry("qemunbdd", debug)()

		service, err := service.New("qemunbd", &qemunbdd.Config{
			NatsHost:   nodeConfig.NATS.Host,
			NatsToken:  nodeConfig.NATS.ACL.Token,
			NatsCACert: nodeConfig.NATS.CACert,
			BaseDir:    nodeConfig.Predastore.BaseDir,
			NodeName:   clusterConfig.Node,
			Debug:      debug,
		})

		if err != nil {
			return fmt.Errorf("create qemunbd service: %w", err)
		}

		_, err = service.Start()

		if err != nil {
			return fmt.Errorf("start qemunbd service: %w", err)
		}

		fmt.Println("qemunbd service started")
		return nil
	},
}

var ocibsdCmd = &cobra.Command{
	Use:   "ocibsd",
	Short: "Manage the ocibsd service",
}

// ocibsd answers the same ebs.provider.v1.* subjects as viperblock and
// qemunbd, so only the cluster's one provider may run against its NATS.
var ocibsdStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the ocibsd service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgFile := viper.GetString("config")
		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}
		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		if err := requireEBSProvider(clusterConfig, config.EBSProviderOCIBSD); err != nil {
			return err
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]
		if natsHost := viper.GetString("nats-host"); natsHost != "" {
			nodeConfig.NATS.Host = natsHost
		}
		baseDir := nodeConfig.Predastore.BaseDir
		if override := viper.GetString("base-dir"); override != "" {
			baseDir = override
		}

		debug := viper.GetBool("ocibsd-debug")
		defer initTelemetry("ocibsd", debug)()

		oci := nodeConfig.EBS.OCI
		service, err := service.New("ocibsd", &ocibsd.Config{
			BaseDir:            baseDir,
			NatsHost:           nodeConfig.NATS.Host,
			NatsToken:          nodeConfig.NATS.ACL.Token,
			NatsCACert:         nodeConfig.NATS.CACert,
			NodeName:           clusterConfig.Node,
			AvailabilityZone:   nodeConfig.AZ,
			ClusterID:          oci.ClusterID,
			CompartmentID:      oci.CompartmentID,
			AvailabilityDomain: oci.AvailabilityDomain,
			Auth:               oci.Auth,
			ConfigFile:         oci.ConfigFile,
			ConfigProfile:      oci.ConfigProfile,
			Debug:              debug,
		})
		if err != nil {
			return fmt.Errorf("create ocibsd service: %w", err)
		}
		if _, err := service.Start(); err != nil {
			return fmt.Errorf("start ocibsd service: %w", err)
		}
		return nil
	},
}

// Repeat for nats.
var natsStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the nats service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting nats service...")

		port := viper.GetInt("nats-port")
		host := viper.GetString("nats-service-host")
		debug := viper.GetBool("nats-debug")
		dataDir := viper.GetString("data-dir")
		jetStream := viper.GetBool("jetstream")

		cfgFile := viper.GetString("config")

		defer initTelemetry("nats", debug)()

		service, err := service.New("nats", &nats.Config{
			ConfigFile: cfgFile,
			Port:       port,
			Host:       host,
			Debug:      debug,
			DataDir:    dataDir,
			JetStream:  jetStream,
		})

		if err != nil {
			return fmt.Errorf("create nats service: %w", err)
		}

		if _, err = service.Start(); err != nil {
			return fmt.Errorf("start nats service: %w", err)
		}
		fmt.Println("NATS service started")
		return nil
	},
}

// Repeat for spinifex.
var spinifexStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the spinifex service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting spinifex service...")

		cfgFile := viper.GetString("config")

		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}

		// TODO: Support ENV vars, CLI, otherwise revert to config.LoadConfig()
		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		// Overwrite defaults (CLI first, config second, env third)
		baseDir := viper.GetString("base-dir")

		if baseDir != "" {
			fmt.Println("Overwriting base-dir to:", baseDir)
			nodeConfig.BaseDir = baseDir
		}

		// Overwrite defaults (CLI first, config second, env third)
		walDir := viper.GetString("wal-dir")

		if walDir != "" {
			fmt.Println("Overwriting wal-dir to:", walDir)
			nodeConfig.WalDir = walDir
		}

		// Apply changes back to cluster config
		clusterConfig.Nodes[clusterConfig.Node] = nodeConfig

		defer initTelemetry("spinifex-daemon", false)()

		daemon.SetBuildInfo(Version, Commit)
		svc, err := service.New("spinifex", clusterConfig)

		if err != nil {
			return fmt.Errorf("create spinifex service: %w", err)
		}

		// Set config path for cluster manager
		if spxSvc, ok := svc.(interface{ SetConfigPath(string) }); ok {
			spxSvc.SetConfigPath(cfgFile)
		}

		if _, err = svc.Start(); err != nil {
			return fmt.Errorf("start spinifex service: %w", err)
		}
		fmt.Println("Spinifex service started")
		return nil
	},
}

// AWS GW

var awsgwStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the awsgw service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting awsgw service...")

		cfgFile := viper.GetString("config")

		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}

		fmt.Println("Loading config from:", cfgFile)

		// TODO: Support ENV vars, CLI, otherwise revert to config.LoadConfig()
		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		// Overwrite defaults (CLI first, config second, env third)
		awsgwHost := viper.GetString("awsgw-host")
		if awsgwHost != "" {
			fmt.Println("Overwriting awsgw host to:", awsgwHost)
			nodeConfig.AWSGW.Host = awsgwHost
		}

		awsgwTlsCert := viper.GetString("awsgw-tls-cert")
		if awsgwTlsCert != "" {
			fmt.Println("Overwriting awsgw tls-cert to:", awsgwTlsCert)
			nodeConfig.AWSGW.TLSCert = awsgwTlsCert
		}

		awsgwTlsKey := viper.GetString("awsgw-tls-key")

		if awsgwTlsKey != "" {
			fmt.Println("Overwriting awsgw tls-key to:", awsgwTlsKey)
			nodeConfig.AWSGW.TLSKey = awsgwTlsKey
		}

		baseDir := viper.GetString("base-dir")

		if baseDir != "" {
			fmt.Println("Overwriting awsgw base-dir to:", baseDir)
			nodeConfig.BaseDir = baseDir
		}

		// Apply changes back to cluster config
		clusterConfig.Nodes[clusterConfig.Node] = nodeConfig

		defer initTelemetry("awsgw", viper.GetBool("awsgw-debug"))()

		awsgw.SetBuildInfo(Version, Commit)
		service, err := service.New("awsgw", clusterConfig)

		if err != nil {
			return fmt.Errorf("create awsgw service: %w", err)
		}

		if _, err = service.Start(); err != nil {
			return fmt.Errorf("start awsgw service: %w", err)
		}
		fmt.Println("AWSGW service started")
		return nil
	},
}

// consoleRegion is the region the console signs with. awsgw pins signature
// verification to this same node field, so reading it from anywhere else —
// including the cluster-wide [aws] region — would let the two drift and fail
// authentication with an opaque credential error.
func consoleRegion(clusterConfig *config.ClusterConfig) (string, error) {
	region := clusterConfig.Nodes[clusterConfig.Node].Region
	if region == "" {
		return "", fmt.Errorf("node %q has no region configured; the console cannot sign requests", clusterConfig.Node)
	}
	return region, nil
}

// consoleMigrationEnabled is the serving node's [migration] enabled setting,
// the same switch that starts the migration API in awsgw and the daemon.
func consoleMigrationEnabled(clusterConfig *config.ClusterConfig) bool {
	return clusterConfig.Nodes[clusterConfig.Node].Migration.Enabled
}

var spinifexUIStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the spinifex-ui service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting spinifex-ui service...")

		port := viper.GetInt("spinifex-ui-port")
		host := viper.GetString("spinifex-ui-host")
		tlsCert := viper.GetString("spinifex-ui-tls-cert")
		tlsKey := viper.GetString("spinifex-ui-tls-key")
		baseDir := viper.GetString("spinifex-ui-base-dir")
		ochreEnabled := viper.GetBool("spinifex-ui-ochre-enabled")

		uiConfig := &spinifexui.Config{
			Port:         port,
			Host:         host,
			TLSCert:      tlsCert,
			TLSKey:       tlsKey,
			BaseDir:      baseDir,
			OchreEnabled: ochreEnabled,
		}
		hosted, err := hostedlab.Console(tlsCert, tlsKey)
		if err != nil {
			return fmt.Errorf("spinifex-ui: %w", err)
		}
		if hosted != nil {
			// A hosted console reads only its own inputs, never the shared node configuration.
			uiConfig.Hosted, uiConfig.Region, uiConfig.ProxyCACert = hosted, hosted.Region, hosted.ProxyCACert
		} else {
			cfg, err := loadLocalConfig()
			if err != nil {
				return fmt.Errorf("load config for spinifex-ui service: %w", err)
			}
			if uiConfig.Region, err = consoleRegion(cfg); err != nil {
				return err
			}
			uiConfig.MigrationEnabled = consoleMigrationEnabled(cfg)
		}

		defer initTelemetry("spinifex-ui", false)()

		svc, err := service.New("spinifex-ui", uiConfig)

		if err != nil {
			return fmt.Errorf("create spinifex-ui service: %w", err)
		}

		if _, err = svc.Start(); err != nil {
			return fmt.Errorf("start spinifex-ui service: %w", err)
		}
		fmt.Println("spinifex-ui service started")
		return nil
	},
}

// checkLegacyWanBridgeKey fails vpcd startup if the deprecated `wan_bridge`
// TOML key or `SPINIFEX_VPCD_WAN_BRIDGE` env-var is present. There is no silent
// alias or auto-rewrite; the operator must remove the key before vpcd will start.
func checkLegacyWanBridgeKey(node, cfgFile string) error {
	legacyInTOML := viper.IsSet("nodes." + node + ".vpcd.wan_bridge")
	legacyInEnv := os.Getenv("SPINIFEX_VPCD_WAN_BRIDGE") != ""
	if !legacyInTOML && !legacyInEnv {
		return nil
	}
	source := cfgFile
	if legacyInEnv {
		source = "env SPINIFEX_VPCD_WAN_BRIDGE"
	}
	return fmt.Errorf(
		"vpcd: deprecated 'wan_bridge' key found in %s. "+
			"Remove the key entirely; vpcd auto-detects the WAN bridge (br-wan). "+
			"Then: sudo systemctl restart spinifex-vpcd",
		source,
	)
}

// configRelativePath resolves a relative certificate path against the config
// file's directory, as the daemon resolves the same keys.
func configRelativePath(cfgFile, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(filepath.Dir(cfgFile), filepath.Base(path))
}

var vpcdStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the vpcd service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting vpcd service...")

		cfgFile := viper.GetString("config")
		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}

		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}

		if err := checkLegacyWanBridgeKey(clusterConfig.Node, cfgFile); err != nil {
			slog.Error(err.Error())
			return err
		}

		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		// Map cluster-wide external pools to vpcd config
		var extPools []external.ExternalPoolConfig
		for _, p := range clusterConfig.Network.ExternalPools {
			extPools = append(extPools, external.ExternalPoolConfig{
				Name:            p.Name,
				Source:          p.Source,
				BindBridge:      p.BindBridge,
				DHCPMAC:         p.DHCPMAC,
				RangeStart:      p.RangeStart,
				RangeEnd:        p.RangeEnd,
				Gateway:         p.Gateway,
				GatewayIP:       p.GatewayIP,
				PrefixLen:       p.PrefixLen,
				DNSServers:      p.DNSServers,
				Region:          p.Region,
				AZ:              p.AZ,
				GwLrpRangeStart: p.GwLrpRangeStart,
				GwLrpRangeEnd:   p.GwLrpRangeEnd,
			})
		}

		var bootstrap *vpcd.BootstrapVPC
		if clusterConfig.Bootstrap.VpcId != "" {
			bootstrap = &vpcd.BootstrapVPC{
				AccountID:  clusterConfig.Bootstrap.AccountID,
				VpcId:      clusterConfig.Bootstrap.VpcId,
				SubnetId:   clusterConfig.Bootstrap.SubnetId,
				IgwId:      clusterConfig.Bootstrap.IgwId,
				Cidr:       clusterConfig.Bootstrap.Cidr,
				SubnetCidr: clusterConfig.Bootstrap.SubnetCidr,
			}
		}

		baseDir := viper.GetString("base-dir")
		if baseDir != "" {
			fmt.Println("Overwriting vpcd base-dir to:", baseDir)
			nodeConfig.BaseDir = baseDir
		}

		defer initTelemetry("vpcd", false)()

		svc, err := service.New("vpcd", &vpcd.Config{
			NatsHost:                nodeConfig.NATS.Host,
			NatsToken:               nodeConfig.NATS.ACL.Token,
			NatsCACert:              nodeConfig.NATS.CACert,
			Build:                   Version,
			CACert:                  nodeConfig.NATS.CACert,
			OVNNBAddr:               nodeConfig.VPCD.OVNNBAddr,
			OVNSBAddr:               nodeConfig.VPCD.OVNSBAddr,
			BaseDir:                 nodeConfig.BaseDir,
			DataDir:                 nodeConfig.DataDir,
			Debug:                   false,
			ExternalMode:            clusterConfig.Network.ExternalMode,
			ExternalPools:           extPools,
			Bootstrap:               bootstrap,
			ExternalInterface:       nodeConfig.VPCD.ExternalInterface,
			BridgeMode:              nodeConfig.VPCD.BridgeMode,
			AZ:                      nodeConfig.AZ,
			Region:                  nodeConfig.Region,
			NorthstarBaseDomain:     dns.ResolveBaseDomain(&nodeConfig),
			NorthstarInternalDomain: dns.ResolveInternalDomain(&nodeConfig),
			ServicesDomain:          clusterConfig.AWS.ServicesDomain,
			ResolverNameservers:     dns.ResolverNameserverIPs(clusterConfig),
			NATExemptCIDRs:          clusterConfig.Network.NATExemptCIDRs,
			IPSecEnabled:            clusterConfig.Network.IPSecEnabled,
			UnderlayMTU:             clusterConfig.Network.UnderlayMTU,
			BlockedWANPorts:         clusterConfig.Network.ResolvedBlockedWANPorts(),
			EgressBlockExemptVPCs:   clusterConfig.Network.EgressBlockExemptVPCs,
			IMDSHostMetaIP:          clusterConfig.Network.IMDSHostMetaIP,
			IMDSHostDNSIP:           clusterConfig.Network.IMDSHostDNSIP,
			LocalVMs:                state.NewLocalVMReader(nodeConfig.DataDir),
			OpenInstanceRecords:     state.OpenInstanceRecordLoader,
			Cluster:                 clusterConfig,
			MgmtBridge:              nodeConfig.Daemon.MgmtBridge,
			NodeTLSCert:             configRelativePath(cfgFile, nodeConfig.Daemon.TLSCert),
			NodeTLSKey:              configRelativePath(cfgFile, nodeConfig.Daemon.TLSKey),
			DNSQueryLog:             nodeConfig.VPCD.DNSQueryLog.Enabled,
			Predastore:              nodeConfig.Predastore,
		})
		if err != nil {
			return fmt.Errorf("create vpcd service: %w", err)
		}

		if _, err = svc.Start(); err != nil {
			return fmt.Errorf("start vpcd service: %w", err)
		}
		fmt.Println("vpcd service started")
		return nil
	},
}

var northstarCmd = &cobra.Command{
	Use:   "northstar",
	Short: "Manage the northstar (DNS) service",
}

// northstarStartOptions contains the command inputs that select Northstar configuration.
type northstarStartOptions struct {
	configFile      string
	configOverride  string
	baseDirOverride string
}

// northstarStarter is the service operation required by Northstar activation.
type northstarStarter interface {
	Start() (int, error)
}

// northstarStartDependencies isolates startup side effects for behavioral tests.
type northstarStartDependencies struct {
	loadConfig        func(string) (*config.ClusterConfig, error)
	bootstrapBaseZone func(string, *config.ClusterConfig) error
	newService        func(*northstar.Config) (northstarStarter, error)
}

var northstarStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the northstar service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting northstar service...")

		defer initTelemetry("northstar", false)()

		return runNorthstarStart(northstarStartOptions{
			configFile:      viper.GetString("config"),
			configOverride:  viper.GetString("northstar-config"),
			baseDirOverride: viper.GetString("base-dir"),
		}, northstarStartDependencies{
			loadConfig:        loadRequiredClusterConfig,
			bootstrapBaseZone: dns.BootstrapBaseZone,
			newService: func(cfg *northstar.Config) (northstarStarter, error) {
				return service.New("northstar", cfg)
			},
		})
	},
}

// loadRequiredClusterConfig loads the service's explicit cluster configuration.
func loadRequiredClusterConfig(path string) (*config.ClusterConfig, error) {
	if path == "" {
		return nil, fmt.Errorf("config file is not set")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat cluster config %s: %w", path, err)
	}
	clusterConfig, err := config.LoadConfig(path)
	if err != nil {
		return nil, fmt.Errorf("load cluster config %s: %w", path, err)
	}
	return clusterConfig, nil
}

// runNorthstarStart starts configured Northstar nodes and cleanly skips nodes where it is optional.
func runNorthstarStart(options northstarStartOptions, deps northstarStartDependencies) error {
	clusterConfig, err := deps.loadConfig(options.configFile)
	if err != nil {
		return err
	}

	nodeConfig, ok := clusterConfig.Nodes[clusterConfig.Node]
	if !ok {
		return fmt.Errorf("node %q not found in cluster config", clusterConfig.Node)
	}

	configPath := resolveNorthstarConfigPath(nodeConfig.Northstar.ConfigPath, options.configOverride)
	if options.configOverride != "" {
		fmt.Println("Overwriting northstar config path to:", options.configOverride)
	}
	if configPath == "" {
		// An absent path disables this optional service and must not trigger systemd restarts.
		slog.Info("northstar is not configured on this node; skipping service start")
		return nil
	}

	baseDir := nodeConfig.BaseDir
	if options.baseDirOverride != "" {
		baseDir = options.baseDirOverride
	}

	// Seed the default_domain base zone before the read-only daemon starts.
	// The S3 polling path remains the backstop when this best-effort seed fails.
	if err := deps.bootstrapBaseZone(configPath, clusterConfig); err != nil {
		slog.Warn("northstar base zone bootstrap failed (continuing)", "error", err)
	}

	svc, err := deps.newService(&northstar.Config{
		ConfigPath: configPath,
		BasePath:   baseDir,
		NodeName:   clusterConfig.Node,
		NatsHost:   nodeConfig.NATS.Host,
		NatsToken:  nodeConfig.NATS.ACL.Token,
		NatsCACert: nodeConfig.NATS.CACert,
	})
	if err != nil {
		return fmt.Errorf("create northstar service: %w", err)
	}

	if _, err := svc.Start(); err != nil {
		return fmt.Errorf("start northstar service: %w", err)
	}
	fmt.Println("northstar service started")
	return nil
}

// resolveNorthstarConfigPath applies the explicit override before the node config.
func resolveNorthstarConfigPath(nodePath, override string) string {
	if override != "" {
		return override
	}
	return nodePath
}

var qmpCollectorCmd = &cobra.Command{
	Use:   "qmp-collector",
	Short: "Manage the qmp-collector (guest metrics) service",
}

var qmpCollectorStartCmd = &cobra.Command{
	Use:           "start",
	Short:         "Start the qmp-collector service",
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting qmp-collector service...")

		cfgFile := viper.GetString("config")
		if cfgFile == "" {
			return fmt.Errorf("config file is not set")
		}
		clusterConfig, err := config.LoadConfig(cfgFile)
		if err != nil {
			return fmt.Errorf("load config file: %w", err)
		}
		nodeConfig := clusterConfig.Nodes[clusterConfig.Node]

		defer initTelemetry("qmp-collector", false)()

		svc, err := service.New("qmp-collector", &qmpcollector.Config{
			NatsHost:   nodeConfig.NATS.Host,
			NatsToken:  nodeConfig.NATS.ACL.Token,
			NatsCACert: nodeConfig.NATS.CACert,
			BaseDir:    nodeConfig.BaseDir,
			NodeName:   clusterConfig.Node,
		})
		if err != nil {
			return fmt.Errorf("create qmp-collector service: %w", err)
		}
		if _, err = svc.Start(); err != nil {
			return fmt.Errorf("start qmp-collector service: %w", err)
		}
		fmt.Println("qmp-collector service started")
		return nil
	},
}

// registerPredastoreNamespacedFlags defines predastore's host, base-path and
// config-path flags and binds them to viper. It must only run once (from
// init()); pflag panics on a redefined flag.
func registerPredastoreNamespacedFlags() {
	predastoreCmd.PersistentFlags().String("host", "0.0.0.0", "Predastore (S3) host")
	predastoreCmd.PersistentFlags().String("base-path", "", "Directory holding the predastore service pid file")
	predastoreCmd.PersistentFlags().String("config-path", "", "Predastore (S3) config path")
	bindPredastoreNamespacedEnv()
}

// bindPredastoreNamespacedEnv uses "predastore-"-prefixed viper keys so each
// key's AutomaticEnv-derived name matches its explicit BindEnv target. Viper
// checks AutomaticEnv first, so a bare key resolves SPINIFEX_HOST instead.
func bindPredastoreNamespacedEnv() {
	mustBindEnv("predastore-host", "SPINIFEX_PREDASTORE_HOST")
	mustBindPFlag("predastore-host", predastoreCmd.PersistentFlags(), "host")

	mustBindEnv("predastore-base-path", "SPINIFEX_PREDASTORE_BASE_PATH")
	mustBindPFlag("predastore-base-path", predastoreCmd.PersistentFlags(), "base-path")

	mustBindEnv("predastore-config-path", "SPINIFEX_PREDASTORE_CONFIG_PATH")
	mustBindPFlag("predastore-config-path", predastoreCmd.PersistentFlags(), "config-path")
}

// bindPredastoreCollisionEnv namespaces predastore's port, tls-cert, tls-key,
// encryption-key-file and host-id keys, which nats and awsgw also bind bare.
// Each derived env name now matches its own BindEnv target.
func bindPredastoreCollisionEnv() {
	mustBindEnv("predastore-port", "SPINIFEX_PREDASTORE_PORT")
	mustBindPFlag("predastore-port", predastoreCmd.PersistentFlags(), "port")

	mustBindEnv("predastore-tls-cert", "SPINIFEX_PREDASTORE_TLS_CERT")
	mustBindPFlag("predastore-tls-cert", predastoreCmd.PersistentFlags(), "tls-cert")

	mustBindEnv("predastore-tls-key", "SPINIFEX_PREDASTORE_TLS_KEY")
	mustBindPFlag("predastore-tls-key", predastoreCmd.PersistentFlags(), "tls-key")

	mustBindEnv("predastore-encryption-key-file", "SPINIFEX_PREDASTORE_ENCRYPTION_KEY_FILE")
	mustBindPFlag("predastore-encryption-key-file", predastoreCmd.PersistentFlags(), "encryption-key-file")

	mustBindEnv("predastore-host-id", "SPINIFEX_PREDASTORE_HOST_ID")
	mustBindPFlag("predastore-host-id", predastoreCmd.PersistentFlags(), "host-id")
}

// bindNatsCollisionEnv namespaces nats's port, host and debug keys, which
// awsgw also binds bare. The host key is "nats-service-host": rootCmd already
// owns "nats-host" for its cluster-wide override, so reusing it would clobber.
func bindNatsCollisionEnv() {
	mustBindEnv("nats-port", "SPINIFEX_NATS_PORT")
	mustBindPFlag("nats-port", natsCmd.PersistentFlags(), "port")

	mustBindEnv("nats-service-host", "SPINIFEX_NATS_HOST")
	mustBindPFlag("nats-service-host", natsCmd.PersistentFlags(), "host")

	mustBindEnv("nats-debug", "SPINIFEX_NATS_DEBUG")
	mustBindPFlag("nats-debug", natsCmd.PersistentFlags(), "debug")
}

// bindAwsgwCollisionEnv namespaces awsgw's host, tls-cert, tls-key and debug
// viper keys, which predastore and/or nats also bind bare. Each
// AutomaticEnv-derived name now matches its own explicit BindEnv target.
func bindAwsgwCollisionEnv() {
	mustBindEnv("awsgw-host", "SPINIFEX_AWSGW_HOST")
	mustBindPFlag("awsgw-host", awsgwCmd.PersistentFlags(), "host")

	mustBindEnv("awsgw-tls-cert", "SPINIFEX_AWSGW_TLS_CERT")
	mustBindPFlag("awsgw-tls-cert", awsgwCmd.PersistentFlags(), "tls-cert")

	mustBindEnv("awsgw-tls-key", "SPINIFEX_AWSGW_TLS_KEY")
	mustBindPFlag("awsgw-tls-key", awsgwCmd.PersistentFlags(), "tls-key")

	mustBindEnv("awsgw-debug", "SPINIFEX_AWSGW_DEBUG")
	mustBindPFlag("awsgw-debug", awsgwCmd.PersistentFlags(), "debug")
}

// bindViperblockEnv binds viperblock's S3 and plugin flags. The lookups must
// target viperblockCmd, which declares them; a predastoreCmd lookup yields nil
// and BindPFlag drops it silently, hiding both the flag and its default.
func bindViperblockEnv() {
	mustBindEnv("s3-host", "SPINIFEX_VIPERBLOCK_S3_HOST")
	mustBindPFlag("s3-host", viperblockCmd.PersistentFlags(), "s3-host")

	mustBindEnv("s3-bucket", "SPINIFEX_VIPERBLOCK_S3_BUCKET")
	mustBindPFlag("s3-bucket", viperblockCmd.PersistentFlags(), "s3-bucket")

	mustBindEnv("s3-region", "SPINIFEX_VIPERBLOCK_S3_REGION")
	mustBindPFlag("s3-region", viperblockCmd.PersistentFlags(), "s3-region")

	mustBindEnv("plugin-path", "SPINIFEX_VIPERBLOCK_PLUGIN_PATH")
	mustBindPFlag("plugin-path", viperblockCmd.PersistentFlags(), "plugin-path")
}

func init() {
	viper.SetEnvPrefix("SPINIFEX") // Prefix for environment variables
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))

	viper.AutomaticEnv() // Read environment variables automatically

	rootCmd.AddCommand(serviceCmd)

	serviceCmd.AddCommand(predastoreCmd)

	// Predastore Port
	predastoreCmd.PersistentFlags().Int("port", 8443, "Predastore (S3) port")

	// Predastore host, config-path (namespaced viper keys —
	// see registerPredastoreNamespacedFlags doc comment)
	registerPredastoreNamespacedFlags()

	// Predastore TLS Cert
	predastoreCmd.PersistentFlags().String("tls-cert", "", "Predastore (S3) TLS certificate")

	// Predastore TLS Key
	predastoreCmd.PersistentFlags().String("tls-key", "", "Predastore (S3) TLS key")

	// Predastore at-rest encryption master key (per node; mode 0600)
	predastoreCmd.PersistentFlags().String("encryption-key-file", "", "Path to this node's 32-byte AES-256 master key file (required)")

	// Predastore host ID: which [[host]] of the predastore topology this
	// process runs. Required, and it must name a host the predastore config
	// declares; the default 0 names none. Set it via spinifex.toml's host_id,
	// SPINIFEX_PREDASTORE_HOST_ID or --host-id.
	predastoreCmd.PersistentFlags().Int("host-id", 0, "Predastore cluster host ID, naming a [[host]] in the predastore config (required)")

	// Namespaced viper keys for port/tls-cert/tls-key/encryption-key-file/host-id
	// (see bindPredastoreCollisionEnv doc comment)
	bindPredastoreCollisionEnv()

	predastoreCmd.AddCommand(predastoreStartCmd)

	serviceCmd.AddCommand(viperblockCmd)

	// These override spinifex.toml only when set, and the start command tests them
	// for emptiness to decide that. A non-empty default would make the override
	// unconditional, discarding the configured value on every start.
	viperblockCmd.PersistentFlags().String("s3-host", "", "Predastore (S3) host URI")
	viperblockCmd.PersistentFlags().String("s3-bucket", "", "Predastore (S3) bucket")
	viperblockCmd.PersistentFlags().String("s3-region", "", "Predastore (S3) region")
	viperblockCmd.PersistentFlags().String("plugin-path", "/opt/spinifex/lib/nbdkit-viperblock-plugin.so", "Pathname to the nbdkit viperblockplugin")
	bindViperblockEnv()

	// Viperblock at-rest encryption master key (shared with other on-node
	// services via group ownership; mode 0640 or stricter). Distinct viper
	// key from predastore's encryption-key-file so the two BindPFlag calls
	// don't collide globally.
	viperblockCmd.PersistentFlags().String("encryption-key-file", "", "Path to the 32-byte AES-256 master key file for at-rest encryption (empty disables encryption)")
	mustBindEnv("viperblock-encryption-key-file", "SPINIFEX_VIPERBLOCK_ENCRYPTION_KEY_FILE")
	mustBindPFlag("viperblock-encryption-key-file", viperblockCmd.PersistentFlags(), "encryption-key-file")

	viperblockCmd.PersistentFlags().Bool("debug", false, "Viperblock (EBS) debug logging")
	mustBindEnv("viperblock-debug", "SPINIFEX_VIPERBLOCK_DEBUG")
	mustBindPFlag("viperblock-debug", viperblockCmd.PersistentFlags(), "debug")

	viperblockCmd.AddCommand(viperblockStartCmd)

	serviceCmd.AddCommand(qemunbdCmd)

	qemunbdCmd.PersistentFlags().Bool("debug", false, "qemunbd (EBS) debug logging")
	mustBindEnv("qemunbd-debug", "SPINIFEX_QEMUNBD_DEBUG")
	mustBindPFlag("qemunbd-debug", qemunbdCmd.PersistentFlags(), "debug")

	qemunbdCmd.AddCommand(qemunbdStartCmd)

	serviceCmd.AddCommand(ocibsdCmd)

	ocibsdCmd.PersistentFlags().Bool("debug", false, "ocibsd (EBS) debug logging")
	mustBindEnv("ocibsd-debug", "SPINIFEX_OCIBSD_DEBUG")
	mustBindPFlag("ocibsd-debug", ocibsdCmd.PersistentFlags(), "debug")

	ocibsdCmd.AddCommand(ocibsdStartCmd)

	// Nats
	serviceCmd.AddCommand(natsCmd)

	natsCmd.AddCommand(natsStartCmd)

	// Add NATS flags
	natsCmd.PersistentFlags().Int("port", 4222, "NATS server port")
	natsCmd.PersistentFlags().String("host", "0.0.0.0", "NATS server host")
	natsCmd.PersistentFlags().Bool("debug", false, "Enable debug logging")

	// Namespaced viper keys for port/host/debug (see bindNatsCollisionEnv doc comment)
	bindNatsCollisionEnv()

	natsCmd.PersistentFlags().String("data-dir", "", "NATS data directory")
	mustBindEnv("data-dir", "SPINIFEX_NATS_DATA_DIR")
	mustBindPFlag("data-dir", natsCmd.PersistentFlags(), "data-dir")

	natsCmd.PersistentFlags().Bool("jetstream", false, "Enable JetStream")
	mustBindEnv("jetstream", "SPINIFEX_NATS_JETSTREAM")
	mustBindPFlag("jetstream", natsCmd.PersistentFlags(), "jetstream")

	// Spinifex
	serviceCmd.AddCommand(spinifexCmd)

	spinifexCmd.AddCommand(spinifexStartCmd)

	spinifexCmd.PersistentFlags().String("wal-dir", "", "Write-ahead log (WAL) directory. Place on high-speed NVMe disk, or tmpfs for development.")
	mustBindEnv("wal-dir", "SPINIFEX_WAL_DIR")
	mustBindPFlag("wal-dir", spinifexCmd.PersistentFlags(), "wal-dir")

	// AWS GW
	serviceCmd.AddCommand(awsgwCmd)

	awsgwCmd.PersistentFlags().String("host", "0.0.0.0:9999", "AWS Gateway server host")

	// AWS GW TLS Cert
	awsgwCmd.PersistentFlags().String("tls-cert", "", "AWS Gateway TLS certificate")

	// AWS GW TLS Key
	awsgwCmd.PersistentFlags().String("tls-key", "", "AWS Gateway TLS key")

	awsgwCmd.PersistentFlags().Bool("debug", false, "AWS Gateway Debug")

	// Namespaced viper keys for host/tls-cert/tls-key/debug (see bindAwsgwCollisionEnv doc comment)
	bindAwsgwCollisionEnv()

	awsgwCmd.AddCommand(awsgwStartCmd)

	// spinifex-ui
	serviceCmd.AddCommand(spinifexUICmd)

	spinifexUICmd.PersistentFlags().Int("port", 3000, "spinifex-ui server port")
	mustBindEnv("spinifex-ui-port", "SPINIFEX_UI_PORT")
	mustBindPFlag("spinifex-ui-port", spinifexUICmd.PersistentFlags(), "port")

	spinifexUICmd.PersistentFlags().String("host", "0.0.0.0", "spinifex-ui server host")
	mustBindEnv("spinifex-ui-host", "SPINIFEX_UI_HOST")
	mustBindPFlag("spinifex-ui-host", spinifexUICmd.PersistentFlags(), "host")

	spinifexUICmd.PersistentFlags().String("tls-cert", "", "TLS certificate path")
	mustBindEnv("spinifex-ui-tls-cert", "SPINIFEX_UI_TLS_CERT")
	mustBindPFlag("spinifex-ui-tls-cert", spinifexUICmd.PersistentFlags(), "tls-cert")

	spinifexUICmd.PersistentFlags().String("tls-key", "", "TLS key path")
	mustBindEnv("spinifex-ui-tls-key", "SPINIFEX_UI_TLS_KEY")
	mustBindPFlag("spinifex-ui-tls-key", spinifexUICmd.PersistentFlags(), "tls-key")

	spinifexUICmd.PersistentFlags().String("base-dir", "", "spinifex-ui base directory for PID files and state")
	mustBindEnv("spinifex-ui-base-dir", "SPINIFEX_UI_BASE_DIR")
	mustBindPFlag("spinifex-ui-base-dir", spinifexUICmd.PersistentFlags(), "base-dir")

	spinifexUICmd.PersistentFlags().Bool("ochre-enabled", false, "enable the Ochre console")
	mustBindEnv("spinifex-ui-ochre-enabled", "SPINIFEX_UI_OCHRE_ENABLED")
	mustBindPFlag("spinifex-ui-ochre-enabled", spinifexUICmd.PersistentFlags(), "ochre-enabled")

	spinifexUICmd.AddCommand(spinifexUIStartCmd)

	// vpcd
	serviceCmd.AddCommand(vpcdCmd)

	vpcdCmd.AddCommand(vpcdStartCmd)

	// northstar
	serviceCmd.AddCommand(northstarCmd)

	northstarCmd.PersistentFlags().String("northstar-config", "", "Path to northstar.toml (overrides config file)")
	mustBindEnv("northstar-config", "SPINIFEX_NORTHSTAR_CONFIG")
	mustBindPFlag("northstar-config", northstarCmd.PersistentFlags(), "northstar-config")

	northstarCmd.AddCommand(northstarStartCmd)

	// qmp-collector
	serviceCmd.AddCommand(qmpCollectorCmd)

	qmpCollectorCmd.AddCommand(qmpCollectorStartCmd)
}
