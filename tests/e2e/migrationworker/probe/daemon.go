//go:build migrationworkerprobe

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	stsv2 "github.com/aws/aws-sdk-go-v2/service/sts"
	awsv1 "github.com/aws/aws-sdk-go/aws"
	iamv1 "github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/bluebottle/pkg/sigv4"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/credential"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker/worker"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const unreadableKey = "ASIAUNREADABLE000001"

// Request is a scenario the VM script asks the daemon to run.
type Request struct {
	Name     string
	Mode     string
	Revoke   string // ok, flaky, down
	Refuse   bool   // the run refuses every credential request
	OtherRun string
}

// Result is what the daemon writes after a scenario.
type Result struct {
	Name, RunID, Err                               string
	RevokeFailed, WorkersRemain, CredentialRefused bool
	RevokeCalls                                    int
	Evicted                                        bool
	StopSeconds                                    float64
	Checks                                         []Check
}

type probeDaemon struct {
	dir, addr string
	sts       *stsdomain.STSServiceImpl
	sessions  jetstream.KeyValue
	verifier  *credverify.Verifier
	pool      *x509.CertPool
	caPEM     []byte
	reqA      stsdomain.MigrationSessionRequest
	reqB      stsdomain.MigrationSessionRequest
	launcher  *migrationworker.Launcher
	qemuPID   int
	wg        sync.WaitGroup
}

func daemonMain() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	d := &probeDaemon{dir: os.Getenv("PROBE_DIR"), addr: os.Getenv("PROBE_ADDR")}
	if d.dir == "" || d.addr == "" {
		return errors.New("PROBE_DIR and PROBE_ADDR must be set")
	}
	for _, sub := range []string{"control", "results"} {
		if err := os.MkdirAll(filepath.Join(d.dir, sub), 0o777); err != nil {
			return err
		}
	}
	if err := d.setup(ctx); err != nil {
		return err
	}
	d.launcher = &migrationworker.Launcher{Host: &migrationworker.SystemHost{}}
	found, _ := d.launcher.Host.Running(ctx)
	cleanupErr := errString(d.launcher.Cleanup(ctx))
	if err := writeJSON(filepath.Join(d.dir, "ready.json"), map[string]any{
		"DaemonPID": os.Getpid(), "QemuPID": d.qemuPID, "CleanupFound": found, "CleanupErr": cleanupErr,
	}); err != nil {
		return err
	}
	d.serve(ctx)
	d.wg.Wait()
	return nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// setup starts JetStream, the real IAM and STS, two accounts with a role
// each, the stub endpoints and an unrelated QEMU.
func (d *probeDaemon) setup(ctx context.Context) error {
	if err := clustersize.Declare(1); err != nil {
		return err
	}
	store, err := os.MkdirTemp("", "js")
	if err != nil {
		return err
	}
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: store, NoLog: true, NoSigs: true})
	if err != nil {
		return err
	}
	ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		return errors.New("embedded NATS did not start")
	}
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		return err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	key, err := iamdomain.GenerateMasterKey()
	if err != nil {
		return err
	}
	iamSvc, err := iamdomain.NewIAMServiceImpl(ctx, nc, key)
	if err != nil {
		return err
	}
	if d.sts, err = stsdomain.NewSTSServiceImpl(ctx, nc, iamSvc, key, ekscluster.NewOIDCJWKSReader(js)); err != nil {
		return err
	}
	if d.sessions, err = js.KeyValue(ctx, stsdomain.KVBucketSessionCredentials); err != nil {
		return err
	}
	d.verifier = credverify.New(iamSvc, d.sts)
	if d.reqA, err = roleIn(iamSvc, "tenant", "mig-a"); err != nil {
		return err
	}
	if d.reqB, err = roleIn(iamSvc, "other", "mig-b"); err != nil {
		return err
	}
	tlsCfg, err := d.certificates()
	if err != nil {
		return err
	}
	for _, port := range []string{gatewayPort, s3Port} {
		ln, err := tls.Listen("tcp", net.JoinHostPort(d.addr, port), tlsCfg)
		if err != nil {
			return err
		}
		go func() { _ = http.Serve(ln, http.HandlerFunc(d.gateway)) }()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(d.addr, natsPort))
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "INFO {\"server_id\":\"stub\"}\r\n")
			_ = c.Close()
		}
	}()
	d.startQemu()
	return nil
}

func roleIn(iamSvc *iamdomain.IAMServiceImpl, account, session string) (stsdomain.MigrationSessionRequest, error) {
	acct, err := iamSvc.CreateAccount(account)
	if err != nil {
		return stsdomain.MigrationSessionRequest{}, err
	}
	out, err := iamSvc.CreateRole(acct.AccountID, &iamv1.CreateRoleInput{RoleName: awsv1.String("migration-target"),
		AssumeRolePolicyDocument: awsv1.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"` +
			migrationv1.ServicePrincipal + `"},"Action":"sts:AssumeRole"}]}`)})
	if err != nil {
		return stsdomain.MigrationSessionRequest{}, err
	}
	return stsdomain.MigrationSessionRequest{AccountID: acct.AccountID, RoleARN: awsv1.StringValue(out.Role.Arn),
		RoleID: awsv1.StringValue(out.Role.RoleId), SessionName: "spinifex-" + session, JobID: session, ClaimEpoch: 1}, nil
}

// certificates makes a CA and a server certificate for the VM address.
func (d *probeDaemon) certificates() (*tls.Config, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "probe CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: d.addr},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IPAddresses: []net.IP{net.ParseIP(d.addr)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	d.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	d.pool = x509.NewCertPool()
	d.pool.AddCert(ca)
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, nil
}

// gateway verifies SigV4 with the real verifier and answers GetCallerIdentity.
func (d *probeDaemon) gateway(w http.ResponseWriter, r *http.Request) {
	sig, err := sigv4.Parse(r)
	if err != nil {
		http.Error(w, "<ErrorResponse><Error><Code>IncompleteSignature</Code></Error></ErrorResponse>", http.StatusForbidden)
		return
	}
	authed, f := d.verifier.Authenticate(credential.Request{AccessKeyID: sig.Credential.AccessKeyID,
		SecurityToken: r.Header.Get("X-Amz-Security-Token")}, func(secret string) error {
		_, err := sig.Verify(secret, region, sig.Credential.Service)
		return err
	})
	if f != nil {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, "<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>denied</Message></Error><RequestId>1</RequestId></ErrorResponse>", f.Code)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>`+
		`<Arn>arn:aws:sts::%[1]s:assumed-role/migration-target/probe</Arn><UserId>probe</UserId><Account>%[1]s</Account>`+
		`</GetCallerIdentityResult><ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></GetCallerIdentityResponse>`, authed.AccountID)
}

// startQemu starts one QEMU in the daemon's cgroup, unless one from an
// earlier start of this daemon still runs.
func (d *probeDaemon) startQemu() {
	pidFile := filepath.Join(d.dir, "qemu.pid")
	if b, err := os.ReadFile(pidFile); err == nil {
		var pid int
		if _, err := fmt.Sscan(string(b), &pid); err == nil && syscall.Kill(pid, 0) == nil {
			d.qemuPID = pid
			return
		}
	}
	qemu, err := exec.LookPath("qemu-system-x86_64")
	if err != nil {
		return
	}
	cmd := exec.Command(qemu, "-machine", "none", "-accel", "qtest", "-qtest", "null", "-display", "none",
		"-nodefaults", "-monitor", "none", "-serial", "none")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return
	}
	d.qemuPID = cmd.Process.Pid
	_ = os.WriteFile(pidFile, []byte(fmt.Sprint(d.qemuPID)), 0o644)
	go func() { _ = cmd.Wait() }()
}

// serve runs each scenario that the VM script asks for, until the daemon stops.
func (d *probeDaemon) serve(ctx context.Context) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		reqs, _ := filepath.Glob(filepath.Join(d.dir, "control", "*.req"))
		for _, p := range reqs {
			b, err := os.ReadFile(p)
			_ = os.Remove(p)
			var req Request
			if err != nil || json.Unmarshal(b, &req) != nil || req.Name == "" {
				continue
			}
			d.wg.Go(func() { d.scenario(ctx, req) })
		}
	}
}

func akidHash(akid string) string {
	h := sha256.Sum256([]byte(akid))
	return hex.EncodeToString(h[:6])
}

// scenario runs one OpenTofu command through the real launcher and checks
// the result from the daemon side.
func (d *probeDaemon) scenario(ctx context.Context, req Request) {
	runID := migrationworker.NewRunID()
	res := Result{Name: req.Name, RunID: runID}
	_ = writeJSON(filepath.Join(d.dir, "results", req.Name+".start.json"), res)

	other, err := d.sts.AssumeRoleForMigration(ctx, d.reqB, func(context.Context) error { return nil })
	if err != nil {
		res.Err = "unrelated session: " + err.Error()
		_ = writeJSON(filepath.Join(d.dir, "results", req.Name+".json"), res)
		return
	}
	if _, err := d.sessions.Put(ctx, unreadableKey, []byte("{not json")); err != nil {
		res.Err = "unreadable record: " + err.Error()
		_ = writeJSON(filepath.Join(d.dir, "results", req.Name+".json"), res)
		return
	}

	var mu sync.Mutex
	var issued []aws.Credentials
	reqA := d.reqA
	reqA.JobID = "mig-" + req.Name
	issue := func(ctx context.Context) (aws.Credentials, error) {
		c, err := d.sts.AssumeRoleForMigration(ctx, reqA, func(context.Context) error { return nil })
		if err != nil {
			return aws.Credentials{}, err
		}
		cred := aws.Credentials{AccessKeyID: awsv1.StringValue(c.AccessKeyId), SecretAccessKey: awsv1.StringValue(c.SecretAccessKey),
			SessionToken: awsv1.StringValue(c.SessionToken), CanExpire: true, Expires: awsv1.TimeValue(c.Expiration)}
		mu.Lock()
		issued = append(issued, cred)
		mu.Unlock()
		return cred, nil
	}
	live := func(context.Context) error {
		if req.Refuse {
			return errors.New("the account is sealed")
		}
		return nil
	}
	revoke := func(ctx context.Context, keys []string) error {
		mu.Lock()
		res.RevokeCalls++
		n := res.RevokeCalls
		mu.Unlock()
		switch {
		case req.Revoke == "down", req.Revoke == "flaky" && n <= 2:
			return errors.New("the session store is down")
		}
		return d.sts.RevokeMigrationSessionKeys(ctx, keys)
	}
	scen := Scenario{Name: req.Name, Mode: req.Mode, Addr: d.addr, DaemonPID: os.Getpid(), QemuPID: d.qemuPID,
		OtherRun: req.OtherRun, Mirror: worker.MirrorDir}
	sb, _ := json.Marshal(scen)
	endpoints := []string{net.JoinHostPort(d.addr, gatewayPort), net.JoinHostPort(d.addr, s3Port)}
	var lines []string
	job := migrationworker.Job{RunID: runID, Args: []string{"init", "-input=false", "-no-color", "-json"}, Region: region,
		Files: map[string][]byte{"main.tf": []byte("terraform {}\n"), "scenario.json": sb}, CAPEM: d.caPEM,
		Endpoints: endpoints, Issue: issue, Live: live, Revoke: revoke,
		Line: func(l string) {
			mu.Lock()
			lines = append(lines, l)
			mu.Unlock()
		}}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var stopMu sync.Mutex
	var stopStart time.Time
	cancel := func() {
		stopMu.Lock()
		if stopStart.IsZero() {
			stopStart = time.Now()
		}
		stopMu.Unlock()
		cancelRun()
	}
	go d.watchUnit(runCtx, req.Name, runID, cancel)
	err = d.launcher.Run(runCtx, job)
	stopMu.Lock()
	if !stopStart.IsZero() {
		res.StopSeconds = time.Since(stopStart).Seconds()
	}
	stopMu.Unlock()
	res.Err = errString(err)
	res.RevokeFailed = errors.Is(err, run.ErrRevokeFailed)
	res.WorkersRemain = errors.Is(err, run.ErrWorkersRemain)
	res.CredentialRefused = errors.Is(err, migrationworker.ErrCredentialRefused)
	// The eviction record is written only when the stop emptied the unit and revoked.
	if err == nil || (!res.RevokeFailed && !res.WorkersRemain) {
		res.Evicted = true
		_ = os.WriteFile(filepath.Join(d.dir, "results", req.Name+".evicted"), []byte(time.Now().Format(time.RFC3339Nano)), 0o644)
	}

	mu.Lock()
	defer mu.Unlock()
	hashes := map[string]bool{}
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l, linePrefix); ok {
			var c Check
			if json.Unmarshal([]byte(rest), &c) == nil {
				res.Checks = append(res.Checks, c)
				if h, ok := strings.CutPrefix(c.Detail, "akid-hash="); ok && c.Name == "f-default-chain-gets-the-daemon-session" {
					hashes[h] = true
				}
			}
		}
	}
	vctx := context.WithoutCancel(ctx)
	for i, c := range issued {
		if hashes[akidHash(c.AccessKeyID)] {
			res.Checks = append(res.Checks, Check{Name: "f-worker-key-was-issued-by-the-daemon", OK: true})
		}
		_, err := d.signedCall(vctx, c)
		ok := err != nil
		if req.Revoke != "ok" && req.Revoke != "" && !res.Evicted {
			ok = true // a failed revoke is the case under test; the key may still work
		}
		res.Checks = append(res.Checks, Check{Name: fmt.Sprintf("8-revoked-key-%d-fails-a-signed-call", i), OK: ok, Detail: errString(err)})
	}
	acct, err := d.signedCall(vctx, aws.Credentials{AccessKeyID: awsv1.StringValue(other.AccessKeyId),
		SecretAccessKey: awsv1.StringValue(other.SecretAccessKey), SessionToken: awsv1.StringValue(other.SessionToken)})
	res.Checks = append(res.Checks, Check{Name: "8-unrelated-session-still-works", OK: err == nil && acct == d.reqB.AccountID, Detail: errString(err)})
	_, err = d.sessions.Get(vctx, unreadableKey)
	res.Checks = append(res.Checks, Check{Name: "8-unreadable-record-untouched", OK: err == nil, Detail: errString(err)})
	_ = writeJSON(filepath.Join(d.dir, "results", req.Name+".json"), res)
}

// watchUnit writes the unit's identity once it runs, and cancels the run when
// the VM script writes <name>.release, as a seal or a lost claim would.
func (d *probeDaemon) watchUnit(ctx context.Context, name, runID string, cancel func()) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	written := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !written {
			if u, err := d.launcher.Host.Unit(ctx, runID); err == nil && u.ActiveState == "active" && u.MainPID > 0 {
				_ = writeJSON(filepath.Join(d.dir, "results", name+".unit.json"), u)
				written = true
			}
		}
		if _, err := os.Stat(filepath.Join(d.dir, "control", name+".release")); err == nil {
			cancel()
			return
		}
	}
}

// signedCall makes one SigV4 call to the stub gateway and returns the account.
func (d *probeDaemon) signedCall(ctx context.Context, c aws.Credentials) (string, error) {
	client := stsv2.New(stsv2.Options{Region: region, Credentials: credentials.StaticCredentialsProvider{Value: c},
		BaseEndpoint: aws.String("https://" + net.JoinHostPort(d.addr, gatewayPort)),
		HTTPClient:   &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: d.pool, MinVersion: tls.VersionTLS12}}}})
	out, err := client.GetCallerIdentity(ctx, &stsv2.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Account), nil
}
