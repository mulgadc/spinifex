package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/mulgadc/spinifex/spinifex/runtime/formation"
)

// installEnvPath is where `setup.sh --admin-email` records the address.
const installEnvPath = "/etc/spinifex/install.env"

// emailEnv names the variable the ISO and scripted installs set.
const emailEnv = "SPINIFEX_EMAIL"

// promptTries bounds the re-asks after an address that fails validation.
const promptTries = 3

// emailSources are the places init looks for the operator email, in order.
type emailSources struct {
	Flag       string
	Getenv     func(string) string
	InstallEnv string
	TOMLPath   string
	// Interactive is true only when stdin is a terminal.
	Interactive bool
	In          io.Reader
	Out         io.Writer
}

// resolveOperatorEmail returns the email from --email, then SPINIFEX_EMAIL,
// then install.env, then the existing spinifex.toml, then a prompt on a TTY.
// No source gives "", and init continues without an email.
func resolveOperatorEmail(src emailSources) (string, error) {
	if v := strings.TrimSpace(src.Flag); v != "" {
		if err := admin.ValidateEmail(v); err != nil {
			return "", fmt.Errorf("--email: %w", err)
		}
		return v, nil
	}
	if src.Getenv != nil {
		if v := strings.TrimSpace(src.Getenv(emailEnv)); v != "" {
			if err := admin.ValidateEmail(v); err != nil {
				return "", fmt.Errorf("%s: %w", emailEnv, err)
			}
			return v, nil
		}
	}
	if src.InstallEnv != "" {
		v, err := readEnvFileValue(src.InstallEnv, emailEnv)
		if err != nil {
			return "", err
		}
		if v != "" {
			if err := admin.ValidateEmail(v); err != nil {
				return "", fmt.Errorf("%s in %s: %w", emailEnv, src.InstallEnv, err)
			}
			return v, nil
		}
	}
	if src.TOMLPath != "" {
		if v := strings.TrimSpace(admin.ReadOperatorEmail(src.TOMLPath)); v != "" && admin.ValidateEmail(v) == nil {
			return v, nil
		}
	}
	if !src.Interactive || src.In == nil || src.Out == nil {
		return "", nil
	}
	return promptOperatorEmail(src.In, src.Out), nil
}

func promptOperatorEmail(in io.Reader, out io.Writer) string {
	reader := bufio.NewReader(in)
	for range promptTries {
		_, _ = fmt.Fprint(out, "Admin email for cluster activation and security advisories (Enter to skip): ")
		line, err := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return ""
		}
		if verr := admin.ValidateEmail(line); verr == nil {
			return line
		}
		_, _ = fmt.Fprintf(out, "%q is not a valid email address.\n", line)
		if err != nil {
			return ""
		}
	}
	_, _ = fmt.Fprintln(out, "Continuing without an email. The console asks for one before sign-in.")
	return ""
}

// readEnvFileValue returns the value of key in a KEY=VALUE file. A missing
// file is "".
func readEnvFileValue(path, key string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	value := ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		value = v
	}
	return value, nil
}

// clusterActivation returns the cluster id and mode to write. A re-init keeps
// both from an existing spinifex.toml: the mode is an install-time choice, so
// a later init without the opt-out does not turn call home back on.
func clusterActivation(tomlPath string, noTelemetry bool) (string, activation.Mode, error) {
	mode := activation.ModeRequired
	if noTelemetry {
		mode = activation.ModeOff
	}
	if tomlPath != "" {
		if sec := admin.ReadOperatorSection(tomlPath); activation.ValidClusterID(sec.ClusterID) {
			switch m := activation.Mode(sec.Activation); m {
			case activation.ModeOff, activation.ModeRequired:
				mode = m
			}
			return sec.ClusterID, mode, nil
		}
	}
	id, err := activation.NewClusterID()
	return id, mode, err
}

// initSendsCallHome reports whether init calls home: never for a cluster in
// mode off, and not when this run turns call home off.
func initSendsCallHome(op formation.OperatorInfo, noTelemetry bool) bool {
	return !noTelemetry && activation.Mode(op.Activation) != activation.ModeOff
}

// telemetryDisabled reports whether --no-telemetry or SPX_NO_TELEMETRY=1
// turns call home off.
func telemetryDisabled(flag bool, getenv func(string) string) bool {
	return flag || getenv("SPX_NO_TELEMETRY") == "1"
}

// telemetryNode is the node part of a call home payload.
type telemetryNode struct {
	Region, AZ, Node string
	Nodes            int
	BindIP           string
}

// initCallHome is the call home payload of `spx admin init`.
func initCallHome(op formation.OperatorInfo, n telemetryNode, externalMode string) admin.TelemetryPayload {
	return admin.TelemetryPayload{
		MachineID: admin.ReadMachineID(), Event: "init", ClusterID: op.ClusterID,
		Region: n.Region, AZ: n.AZ, Node: n.Node, Nodes: n.Nodes, BindIP: n.BindIP,
		Version: Version, ExternalMode: externalMode, Email: op.Email,
	}
}

// joinCallHome is the call home payload of `spx admin join`. It carries no
// email: the cluster email is the one init sent.
func joinCallHome(op formation.OperatorInfo, n telemetryNode) admin.TelemetryPayload {
	return admin.TelemetryPayload{
		MachineID: admin.ReadMachineID(), Event: "join", ClusterID: op.ClusterID,
		Region: n.Region, AZ: n.AZ, Node: n.Node, Nodes: n.Nodes, BindIP: n.BindIP,
		Version: Version,
	}
}

// joinOperator is the cluster id and mode from the formation response. An
// init node that predates activation sends none; the gateway then seeds the
// record with a new id.
func joinOperator(resp *formation.StatusResponse) formation.OperatorInfo {
	if resp.Operator == nil || !activation.ValidClusterID(resp.Operator.ClusterID) {
		return formation.OperatorInfo{}
	}
	op := *resp.Operator
	if activation.Mode(op.Activation) != activation.ModeOff {
		op.Activation = string(activation.ModeRequired)
	}
	if op.Email != "" && activation.ValidateEmail(op.Email) != nil {
		op.Email = ""
	}
	return op
}

// initOperator is the [operator] block of the init node. Formation hands the
// same block to every joining node, so whichever gateway seeds the activation
// record first seeds it with the init email.
func initOperator(clusterID string, mode activation.Mode, email string) formation.OperatorInfo {
	return formation.OperatorInfo{ClusterID: clusterID, Activation: string(mode), Email: email}
}

// formationHTTPClient is the client join uses against the formation server.
func formationHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}, //nolint:gosec // G402: KNOWN SECURITY GAP, not a false positive. The formation trust bootstrap does not authenticate the server, so the join token and returned cluster secrets are exposed to interception. Remove once formation TLS is authenticated by a pinned key/certificate or an out-of-band CA.
		},
	}
}

// waitFormationStatus polls the formation status until it is complete,
// calling wait between polls.
func waitFormationStatus(client *http.Client, statusURL, joinToken string, wait func(formation.StatusResponse)) (formation.StatusResponse, error) {
	for {
		req, err := http.NewRequest(http.MethodGet, statusURL, nil)
		if err != nil {
			return formation.StatusResponse{}, fmt.Errorf("create status request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+joinToken)
		resp, err := client.Do(req)
		if err != nil {
			return formation.StatusResponse{}, fmt.Errorf("poll formation status: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return formation.StatusResponse{}, fmt.Errorf("read status response: %w", err)
		}
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusUnauthorized:
			return formation.StatusResponse{}, errors.New("join token rejected by formation server (expired or invalid)")
		default:
			return formation.StatusResponse{}, fmt.Errorf("unexpected status %d from formation server", resp.StatusCode)
		}
		var st formation.StatusResponse
		if err := json.Unmarshal(body, &st); err != nil {
			return formation.StatusResponse{}, fmt.Errorf("parse status response: %w", err)
		}
		if st.Complete {
			return st, nil
		}
		wait(st)
	}
}

// joinEmail is the email a joining node writes: the init email from the
// formation response, else its own --email or existing value.
func joinEmail(op formation.OperatorInfo, local string) string {
	if op.Email != "" {
		return op.Email
	}
	return local
}

// callHomeInit sends the init call home in the background on wg, unless the
// cluster is in mode off or this run turns call home off.
func callHomeInit(wg *sync.WaitGroup, op formation.OperatorInfo, noTelemetry bool, n telemetryNode, externalMode string) {
	if !initSendsCallHome(op, noTelemetry) {
		return
	}
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		admin.SendTelemetry(ctx, initCallHome(op, n, externalMode))
	})
}

// callHomeJoin reads the [operator] block from the formation response, sends
// the join call home with its cluster id in the background on wg unless call
// home is off, and returns the block for the node's config.
func callHomeJoin(wg *sync.WaitGroup, resp *formation.StatusResponse, noTelemetry bool, n telemetryNode) formation.OperatorInfo {
	op := joinOperator(resp)
	n.Nodes = resp.Expected
	if noTelemetry || activation.Mode(op.Activation) == activation.ModeOff {
		return op
	}
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		admin.SendTelemetry(ctx, joinCallHome(op, n))
	})
	return op
}
