package nbd

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestBuildArgs_TCPTransport(t *testing.T) {
	cfg := &NBDKitConfig{
		Port:       10809,
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/usr/lib/nbdkit/plugins/vb.so",
		UseTCP:     true,
		Size:       1073741824,
		Volume:     "vol-abc123",
		Bucket:     "my-bucket",
		Region:     "us-east-1",
		AccessKey:  "AKIA123",
		SecretKey:  "secret",
		BaseDir:    "/data",
		Host:       "localhost:9000",
		CacheSize:  256,
		ShardWAL:   true,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []string{
		"-f",
		"--pidfile", "/tmp/nbd.pid",
		"--filter=blocksize-policy",
		"-p", "10809",
		"/usr/lib/nbdkit/plugins/vb.so",
		"blocksize-minimum=1",
		"blocksize-preferred=4096",
		"blocksize-maximum=33554432",
		"size=1073741824",
		"volume=vol-abc123",
		"bucket=my-bucket",
		"region=us-east-1",
		"base_dir=/data",
		"host=localhost:9000",
		"cache_size=256",
		"shardwal=true",
		"gc_enabled=false",
	}

	assertArgs(t, expected, args)
}

func TestBuildArgs_UnixSocketTransport(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/usr/lib/nbdkit/plugins/vb.so",
		UseTCP:     false,
		Size:       536870912,
		Volume:     "vol-def456",
		Bucket:     "bucket-2",
		Region:     "eu-west-1",
		AccessKey:  "AKIA456",
		SecretKey:  "topsecret",
		BaseDir:    "/mnt/data",
		Host:       "10.0.0.1:9000",
		CacheSize:  128,
		ShardWAL:   false,
		GCEnabled:  true,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []string{
		"-f",
		"--pidfile", "/tmp/nbd.pid",
		"--filter=blocksize-policy",
		"--unix", "/tmp/nbd.sock",
		"/usr/lib/nbdkit/plugins/vb.so",
		"blocksize-minimum=1",
		"blocksize-preferred=4096",
		"blocksize-maximum=33554432",
		"size=536870912",
		"volume=vol-def456",
		"bucket=bucket-2",
		"region=eu-west-1",
		"base_dir=/mnt/data",
		"host=10.0.0.1:9000",
		"cache_size=128",
		"shardwal=false",
		"gc_enabled=true",
	}

	assertArgs(t, expected, args)
}

func TestBuildArgs_SocketTransport_MissingSocket(t *testing.T) {
	cfg := &NBDKitConfig{
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/usr/lib/nbdkit/plugins/vb.so",
		UseTCP:     false,
		Socket:     "", // empty socket path
	}

	_, err := cfg.buildArgs()
	if err == nil {
		t.Fatal("expected error for missing socket path, got nil")
	}

	want := "socket path is required when not using TCP transport"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestBuildArgs_Verbose(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/usr/lib/nbdkit/plugins/vb.so",
		Verbose:    true,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// -v should appear right after plugin path
	pluginIdx := slices.Index(args, cfg.PluginPath)
	if pluginIdx < 0 {
		t.Fatal("plugin path not found in args")
	}
	if pluginIdx+1 >= len(args) || args[pluginIdx+1] != "-v" {
		t.Errorf("expected -v after plugin path, got args: %v", args)
	}
}

func TestBuildArgs_NotVerbose(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/usr/lib/nbdkit/plugins/vb.so",
		Verbose:    false,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, arg := range args {
		if arg == "-v" {
			t.Error("expected -v to be absent when Verbose=false")
		}
	}
}

func TestBuildArgs_TCPPortValue(t *testing.T) {
	tests := []struct {
		port int
		want string
	}{
		{10809, "10809"},
		{0, "0"},
		{65535, "65535"},
	}

	for _, tt := range tests {
		t.Run("port_"+tt.want, func(t *testing.T) {
			cfg := &NBDKitConfig{
				UseTCP:     true,
				Port:       tt.port,
				PidFile:    "/tmp/nbd.pid",
				PluginPath: "/plugin.so",
			}

			args, err := cfg.buildArgs()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			pIdx := slices.Index(args, "-p")
			if pIdx < 0 || pIdx+1 >= len(args) {
				t.Fatal("-p flag not found in args")
			}
			if args[pIdx+1] != strconv.Itoa(tt.port) {
				t.Errorf("port = %q, want %q", args[pIdx+1], tt.want)
			}
		})
	}
}

func TestBuildArgs_ArgOrdering(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		Verbose:    true,
		Volume:     "vol-test",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// -f must be first
	if args[0] != "-f" {
		t.Errorf("first arg = %q, want -f", args[0])
	}

	// --pidfile before transport args
	pidIdx := slices.Index(args, "--pidfile")
	unixIdx := slices.Index(args, "--unix")
	pluginIdx := slices.Index(args, cfg.PluginPath)
	verboseIdx := slices.Index(args, "-v")
	volumeIdx := slices.Index(args, "volume=vol-test")

	if pidIdx < 0 || unixIdx < 0 || pluginIdx < 0 || verboseIdx < 0 || volumeIdx < 0 {
		t.Fatalf("missing expected args in: %v", args)
	}

	// Order: -f, --pidfile, transport, plugin, -v, plugin-args
	if pidIdx >= unixIdx {
		t.Error("--pidfile should come before --unix")
	}
	if unixIdx >= pluginIdx {
		t.Error("--unix should come before plugin path")
	}
	if pluginIdx >= verboseIdx {
		t.Error("plugin path should come before -v")
	}
	if verboseIdx >= volumeIdx {
		t.Error("-v should come before plugin args")
	}
}

// TestBuildArgs_NoCredentialsInArgv pins the credential-exposure fix: argv
// must carry neither an access_key=/secret_key= flag nor the raw credential
// values anywhere, since argv is world-readable via /proc/<pid>/cmdline.
func TestBuildArgs_NoCredentialsInArgv(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		AccessKey:  "AKIASECRETVALUE",
		SecretKey:  "topsecretvalue",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, arg := range args {
		if strings.HasPrefix(arg, "access_key=") || strings.HasPrefix(arg, "secret_key=") {
			t.Errorf("argv must not contain a credential flag, got: %q in %v", arg, args)
		}
		if strings.Contains(arg, cfg.AccessKey) || strings.Contains(arg, cfg.SecretKey) {
			t.Errorf("argv must not contain a credential value, got: %q in %v", arg, args)
		}
	}
}

// TestBuildCmd_CredentialsInEnv pins that credentials reach the nbdkit child
// via cmd.Env instead of argv, and that cmd.Args stays free of them.
func TestBuildCmd_CredentialsInEnv(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		AccessKey:  "AKIAENVTEST",
		SecretKey:  "supersecretenv",
	}

	cmd, err := cfg.buildCmd()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantAccess := accessKeyEnv + "=" + cfg.AccessKey
	wantSecret := secretKeyEnv + "=" + cfg.SecretKey

	if !slices.Contains(cmd.Env, wantAccess) {
		t.Errorf("cmd.Env missing %q, got: %v", wantAccess, cmd.Env)
	}
	if !slices.Contains(cmd.Env, wantSecret) {
		t.Errorf("cmd.Env missing %q, got: %v", wantSecret, cmd.Env)
	}

	for _, arg := range cmd.Args {
		if strings.Contains(arg, cfg.AccessKey) || strings.Contains(arg, cfg.SecretKey) {
			t.Errorf("cmd.Args must not contain a credential value, got: %q", arg)
		}
	}
}

func TestBuildArgs_EncryptionKeyFileForwarded(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:            "/tmp/nbd.sock",
		PidFile:           "/tmp/nbd.pid",
		PluginPath:        "/plugin.so",
		EncryptionKeyFile: "/etc/spinifex/viperblock/encryption.key",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "encryption_key_file=/etc/spinifex/viperblock/encryption.key"
	if slices.Index(args, want) < 0 {
		t.Errorf("expected %q in args, got: %v", want, args)
	}
}

func TestBuildArgs_EncryptionKeyFileOmittedWhenEmpty(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, arg := range args {
		if len(arg) >= 19 && arg[:19] == "encryption_key_file" {
			t.Errorf("encryption_key_file must be absent when unset, got: %q", arg)
		}
	}
}

func TestBuildArgs_GCEnabledForwarded(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		GCEnabled:  true,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if slices.Index(args, "gc_enabled=true") < 0 {
		t.Errorf("expected gc_enabled=true in args, got: %v", args)
	}
}

func TestBuildArgs_GCEnabledDefaultFalse(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if slices.Index(args, "gc_enabled=false") < 0 {
		t.Errorf("expected gc_enabled=false (default off) in args, got: %v", args)
	}
}

func TestBuildArgs_ThreadsForwarded(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		Threads:    32,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	idx := slices.Index(args, "-t")
	if idx < 0 {
		t.Fatalf("expected -t in args, got: %v", args)
	}
	if args[idx+1] != "32" {
		t.Errorf("-t value = %q, want 32", args[idx+1])
	}
}

// TestBuildArgs_ThreadsOmittedWhenUnset pins that an unset value leaves nbdkit
// on its own default rather than passing -t 0, which nbdkit would reject.
func TestBuildArgs_ThreadsOmittedWhenUnset(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if slices.Index(args, "-t") >= 0 || slices.Index(args, "--threads") >= 0 {
		t.Errorf("expected no thread flag when unset, got: %v", args)
	}
}

// TestBuildArgs_ThreadsPrecedesPluginPath pins -t as a server option: nbdkit
// treats everything after the plugin path as plugin arguments.
func TestBuildArgs_ThreadsPrecedesPluginPath(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		Threads:    64,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	threadsIdx := slices.Index(args, "-t")
	pluginIdx := slices.Index(args, cfg.PluginPath)
	if threadsIdx < 0 || pluginIdx < 0 {
		t.Fatalf("missing expected args in: %v", args)
	}
	if threadsIdx >= pluginIdx {
		t.Error("-t should come before the plugin path")
	}
}

func assertArgs(t *testing.T, expected, got []string) {
	t.Helper()
	if len(expected) != len(got) {
		t.Fatalf("args length = %d, want %d\ngot:  %v\nwant: %v", len(got), len(expected), got, expected)
	}
	for i := range expected {
		if expected[i] != got[i] {
			t.Errorf("args[%d] = %q, want %q", i, got[i], expected[i])
		}
	}
}

// TestBuildArgs_ReadOnly checks -r reaches nbdkit before the plugin path, so
// it is parsed as an nbdkit flag rather than a plugin parameter.
func TestBuildArgs_ReadOnly(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
		ReadOnly:   true,
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	readOnlyIdx := slices.Index(args, "-r")
	if readOnlyIdx < 0 {
		t.Fatalf("expected -r in args, got: %v", args)
	}
	if pluginIdx := slices.Index(args, "/plugin.so"); readOnlyIdx > pluginIdx {
		t.Errorf("-r must precede the plugin path, got: %v", args)
	}
}

func TestBuildArgs_ReadOnlyOmittedByDefault(t *testing.T) {
	cfg := &NBDKitConfig{
		Socket:     "/tmp/nbd.sock",
		PidFile:    "/tmp/nbd.pid",
		PluginPath: "/plugin.so",
	}

	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if slices.Index(args, "-r") >= 0 {
		t.Errorf("-r must be absent unless ReadOnly is set, got: %v", args)
	}
}

// An older plugin refuses an unknown parameter, so fallback_hosts is sent
// only when there is a list to send.
func TestBuildArgs_FallbackHosts(t *testing.T) {
	base := NBDKitConfig{Socket: "/tmp/nbd.sock", PidFile: "/tmp/nbd.pid", PluginPath: "/plugin.so"}

	with := base
	with.FallbackHosts = []string{"https://10.10.8.4:8443", "https://192.168.1.14:8443"}
	args, err := with.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "fallback_hosts=https://10.10.8.4:8443,https://192.168.1.14:8443"
	if slices.Index(args, want) < 0 {
		t.Errorf("expected %q in args, got: %v", want, args)
	}

	args, err = base.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "fallback_hosts") {
			t.Errorf("fallback_hosts must be absent when the list is empty, got: %q", arg)
		}
	}
}

// TestBuildArgs_CompactMaxBytesPerSecOnlyWhenSet: a set rate reaches the
// plugin; an unset one is left out so the plugin keeps its default.
func TestBuildArgs_CompactMaxBytesPerSecOnlyWhenSet(t *testing.T) {
	cfg := &NBDKitConfig{Socket: "/tmp/nbd.sock", PidFile: "/tmp/nbd.pid", PluginPath: "/plugin.so"}
	args, err := cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "compact_max_bytes_per_sec=") {
			t.Errorf("unset rate was forwarded: %s", a)
		}
	}

	cfg.CompactMaxBytesPerSec = 4 << 20
	args, err = cfg.buildArgs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if slices.Index(args, "compact_max_bytes_per_sec=4194304") < 0 {
		t.Errorf("expected compact_max_bytes_per_sec=4194304 in args, got: %v", args)
	}
}
