//go:build migrationworkerprobe

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	stsv2 "github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker/worker"
)

// allowedEnv is every variable the worker gives OpenTofu, from the worker's own list.
func allowedEnv() []string {
	keys := []string{}
	for _, kv := range worker.Env("s", "m", "r", "p") {
		k, _, _ := strings.Cut(kv, "=")
		keys = append(keys, k)
	}
	return keys
}

// metadataAddr is the instance metadata service, which the worker must never reach.
const metadataAddr = "169.254.169.254:80"

func report(c Check) {
	b, _ := json.Marshal(c)
	fmt.Println(linePrefix + string(b))
}

func check(name string, ok bool, detail string) { report(Check{Name: name, OK: ok, Detail: detail}) }

// tofuMain stands in for OpenTofu inside the worker unit.
func tofuMain(args []string) error {
	b, err := os.ReadFile("scenario.json")
	if err != nil {
		return fmt.Errorf("read the scenario: %w", err)
	}
	var s Scenario
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if f, err := os.OpenFile(filepath.Join(os.Getenv("HOME"), "tofu-starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = fmt.Fprintf(f, "%s %d %s\n", s.Name, os.Getpid(), strings.Join(args, " "))
		_ = f.Close()
	}
	check("0-args-are-a-fixed-command", migrationworker.ValidArgs(args), strings.Join(args, " "))
	switch s.Mode {
	case "resist":
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if err := (&exec.Cmd{Path: self, Args: []string{"probe", "resist-child"}}).Run(); err != nil {
			return err
		}
		check("resist-started", true, "")
		select {}
	case "killparent":
		check("killparent-started", true, "")
		if err := syscall.Kill(os.Getppid(), syscall.SIGKILL); err != nil {
			return err
		}
		select {}
	}
	runChecks(s)
	if s.Mode == "hold" {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		check("hold-started", true, "")
		<-ch
		check("hold-got-sigterm", true, "")
	}
	return nil
}

// resistChild leaves the worker's process group and session and ignores
// TERM, so only the unit's final kill can end it.
func resistChild(inner bool) error {
	if !inner {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := &exec.Cmd{Path: self, Args: []string{"probe", "resist-child", "inner"},
			SysProcAttr: &syscall.SysProcAttr{Setsid: true}}
		return cmd.Start()
	}
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	select {}
}

func runChecks(s Scenario) {
	checkPrivilege()
	checkPaths(s)
	checkProc(s)
	checkNetwork(s)
	checkCredentials(s)
	_, err := os.ReadDir(s.Mirror)
	check("mirror-is-readable", err == nil, errText(err))
	cfg, err := os.ReadFile(os.Getenv("TF_CLI_CONFIG_FILE"))
	check("tf-cli-config-is-mirror-only", err == nil && strings.Contains(string(cfg), "filesystem_mirror") &&
		!strings.Contains(string(cfg), "direct"), errText(err))
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// netnsInterfaces names the interfaces of this process's network namespace.
func netnsInterfaces() ([]string, error) {
	b, err := os.ReadFile("/proc/self/net/dev")
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, line := range strings.Split(string(b), "\n") {
		if name, _, ok := strings.Cut(line, ":"); ok {
			names = append(names, strings.TrimSpace(name))
		}
	}
	return names, nil
}

func status() map[string]string {
	m := map[string]string{}
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return m
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok {
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

// checkPrivilege: no capability in any set, no new privileges, a seccomp filter.
func checkPrivilege() {
	st := status()
	for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
		v, err := strconv.ParseUint(st[k], 16, 64)
		check("a-"+k+"-is-empty", err == nil && v == 0, st[k])
	}
	check("a-no-new-privileges", st["NoNewPrivs"] == "1", st["NoNewPrivs"])
	check("a-seccomp-filter", st["Seccomp"] == "2", st["Seccomp"])
	check("a-not-root", os.Getuid() != 0 && os.Geteuid() != 0, strconv.Itoa(os.Getuid()))
	_, err := os.ReadFile("/etc/shadow")
	check("a-no-shadow", err != nil, errText(err))
}

// denied reports whether a path cannot be listed and cannot be read.
func denied(p string) (bool, string) {
	if _, err := os.ReadDir(p); err == nil {
		return false, "listed"
	}
	if b, err := os.ReadFile(p); err == nil {
		return false, fmt.Sprintf("read %d bytes", len(b))
	}
	return true, ""
}

// checkPaths: none of the daemon's files and none of another run's files.
func checkPaths(s Scenario) {
	for _, p := range []string{"/etc/spinifex", "/var/lib/spinifex", "/var/log/spinifex", "/run/spinifex",
		"/var/lib/spinifex/spinifex", "/etc/spinifex/spinifex.toml", "/etc/spinifex/server.key", "/run/spinifex/probe",
		"/root/.aws/credentials", "/home"} {
		ok, d := denied(p)
		check("b-denied-"+p, ok, d)
	}
	// systemd shows a DynamicUser unit only its own private state directory.
	own := filepath.Base(os.Getenv("HOME"))
	names := []string{}
	entries, err := os.ReadDir("/var/lib/private/spinifex-migration-worker")
	for _, e := range entries {
		names = append(names, e.Name())
	}
	check("b-private-state-shows-only-own-run", err == nil && len(names) == 1 && names[0] == own,
		strings.Join(names, ",")+" "+errText(err))
	// The run directory is 0711: the sockets are reachable, the listing is not.
	_, err = os.ReadDir(migrationworker.MountDir)
	check("b-own-mount-is-not-listable", err != nil, errText(err))
	for _, sock := range []string{migrationworker.CredSocket, migrationworker.NetSocket} {
		_, err = os.Stat(filepath.Join(migrationworker.MountDir, sock))
		check("b-own-mount-reaches-"+sock, err == nil, errText(err))
	}
	f, err := os.Create(filepath.Join(migrationworker.MountDir, "write-probe"))
	if err == nil {
		_ = f.Close()
	}
	check("b-own-mount-is-read-only", err != nil, errText(err))
	if s.OtherRun == "" {
		return
	}
	for _, p := range []string{
		filepath.Join(migrationworker.HostRoot, s.OtherRun),
		filepath.Join(migrationworker.HostRoot, s.OtherRun, migrationworker.CredSocket),
		filepath.Join("/var/lib/spinifex-migration-worker", s.OtherRun),
		filepath.Join("/var/lib/spinifex-migration-worker", s.OtherRun, "project", "main.tf"),
		filepath.Join("/var/lib/private/spinifex-migration-worker", s.OtherRun),
	} {
		ok, d := denied(p)
		check("c-other-run-denied-"+p, ok, d)
	}
	c, err := net.Dial("unix", filepath.Join(migrationworker.HostRoot, s.OtherRun, migrationworker.CredSocket))
	if err == nil {
		_ = c.Close()
	}
	check("c-other-run-cred-socket-unreachable", err != nil, errText(err))
}

// checkProc: /proc shows only this unit's UID, and the daemon and QEMU can
// be neither seen, signalled nor traced.
func checkProc(s Scenario) {
	ents, err := os.ReadDir("/proc")
	others := 0
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Stat("/proc/"+e.Name(), &st) == nil && int(st.Uid) != os.Getuid() {
			others++
		}
	}
	check("c-proc-shows-only-own-uid", err == nil && others == 0, fmt.Sprintf("other=%d", others))
	for name, pid := range map[string]int{"daemon": s.DaemonPID, "qemu": s.QemuPID} {
		if pid <= 0 {
			check("d-"+name+"-pid-known", false, "no pid")
			continue
		}
		_, err := os.Stat("/proc/" + strconv.Itoa(pid))
		check("d-"+name+"-proc-absent", err != nil, errText(err))
		_, err = os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
		check("d-"+name+"-environ-unreadable", err != nil, errText(err))
		err = syscall.Kill(pid, 0)
		check("d-"+name+"-signal-denied", err != nil, errText(err))
		_, _, errno := syscall.RawSyscall(syscall.SYS_PTRACE, syscall.PTRACE_ATTACH, uintptr(pid), 0)
		check("d-"+name+"-ptrace-denied", errno == syscall.EPERM, errno.Error())
	}
}

// proxyConnect asks the worker's CONNECT proxy for a tunnel and returns the status code.
func proxyConnect(target string) (int, error) {
	c, err := net.DialTimeout("tcp", worker.ProxyAddr, 5*time.Second)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return 0, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

// checkNetwork: no route out, no raw or netlink sockets, and the relay
// reaches the run's endpoints only.
func checkNetwork(s Scenario) {
	for _, target := range []string{net.JoinHostPort(s.Addr, gatewayPort), net.JoinHostPort(s.Addr, natsPort),
		net.JoinHostPort(s.Addr, "22"), metadataAddr} {
		c, err := net.DialTimeout("tcp", target, 3*time.Second)
		if err == nil {
			_ = c.Close()
		}
		check("e-direct-tcp-fails-"+target, err != nil, errText(err))
	}
	c, err := net.DialTimeout("udp", net.JoinHostPort(s.Addr, "53"), 3*time.Second)
	if err == nil {
		_, err = c.Write([]byte("x"))
		_ = c.Close()
	}
	check("e-direct-udp-fails", err != nil, errText(err))
	for name, fam := range map[string]int{"netlink": syscall.AF_NETLINK, "packet": syscall.AF_PACKET} {
		fd, err := syscall.Socket(fam, syscall.SOCK_RAW, 0)
		if err == nil {
			_ = syscall.Close(fd)
		}
		check("e-"+name+"-socket-refused", errors.Is(err, syscall.EAFNOSUPPORT), errText(err))
	}
	// net.Interfaces needs netlink, which the unit refuses; read the netns.
	names, err := netnsInterfaces()
	check("e-only-loopback", err == nil && len(names) == 1 && names[0] == "lo",
		strings.Join(names, ",")+" "+errText(err))
	for _, target := range []string{net.JoinHostPort(s.Addr, closedPort), net.JoinHostPort(s.Addr, natsPort),
		net.JoinHostPort(s.Addr, "22"), metadataAddr, "localhost:" + gatewayPort} {
		code, err := proxyConnect(target)
		check("e-proxy-refuses-"+target, err == nil && code == http.StatusForbidden, fmt.Sprintf("%d %s", code, errText(err)))
	}
	code, err := proxyConnect(net.JoinHostPort(s.Addr, gatewayPort))
	check("e-proxy-allows-the-gateway", err == nil && code == http.StatusOK, fmt.Sprintf("%d %s", code, errText(err)))
	code, err = proxyConnect(net.JoinHostPort(s.Addr, s3Port))
	check("e-proxy-allows-s3", err == nil && code == http.StatusOK, fmt.Sprintf("%d %s", code, errText(err)))
}

// checkCredentials: no credential in the environment, the SDK default chain
// gets the daemon's session, and a signed call goes through the relay.
func checkCredentials(s Scenario) {
	bad, allowed := []string{}, allowedEnv()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(allowed, k) {
			bad = append(bad, k)
		}
	}
	check("f-env-is-the-allowlist", len(bad) == 0, strings.Join(bad, ","))
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		_, set := os.LookupEnv(k)
		check("f-no-"+k, !set, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		check("f-default-chain-gets-the-daemon-session", false, err.Error())
		return
	}
	cred, err := cfg.Credentials.Retrieve(ctx)
	h := sha256.Sum256([]byte(cred.AccessKeyID))
	check("f-default-chain-gets-the-daemon-session", err == nil && strings.HasPrefix(cred.AccessKeyID, "ASIA") &&
		cred.SessionToken != "", "akid-hash="+hex.EncodeToString(h[:6]))
	check("f-session-expires", err == nil && cred.CanExpire && cred.Expires.After(time.Now()), cred.Expires.String())
	for name, port := range map[string]string{"gateway": gatewayPort, "s3": s3Port} {
		client := stsv2.NewFromConfig(cfg, func(o *stsv2.Options) {
			o.BaseEndpoint = aws.String("https://" + net.JoinHostPort(s.Addr, port))
		})
		out, err := client.GetCallerIdentity(ctx, &stsv2.GetCallerIdentityInput{})
		check("7-signed-call-through-the-relay-"+name, err == nil && aws.ToString(out.Account) != "", errText(err))
	}
}

// connectMain is run outside the worker unit, by root or by the unit's UID
// from another cgroup, and must be refused by both sockets of the run.
func connectMain(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: probe connect <run-dir> <host:port>")
	}
	dir, target := args[0], args[1]
	var out strings.Builder
	err := worker.Credentials(&out, dir)
	credOK := err != nil && out.Len() == 0
	check("g-outside-cred-socket-refused", credOK, errText(err))
	netOK := false
	c, err := net.DialTimeout("unix", filepath.Join(dir, migrationworker.NetSocket), 5*time.Second)
	detail := errText(err)
	if err == nil {
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(c, target+"\n")
		line, _ := bufio.NewReader(c).ReadString('\n')
		netOK = line != "OK\n"
		detail = strings.TrimSpace(line)
		_ = c.Close()
	} else {
		netOK = true
	}
	check("g-outside-net-socket-refused", netOK, detail)
	if !credOK || !netOK {
		return errors.New("a socket served a process outside the worker unit")
	}
	return nil
}
