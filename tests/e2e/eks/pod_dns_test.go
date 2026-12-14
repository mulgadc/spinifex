//go:build e2e

package eks

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

// podDNSPublicName is a public name every pod already pulls images from.
const podDNSPublicName = "public.ecr.aws"

// runPodResolvesVPCPrivateName proves that pod DNS reaches the VPC resolver: a
// pod resolves a worker's compute.internal name to its private address, which
// only the VPC resolver knows, and still resolves a public name.
func runPodResolvesVPCPrivateName(t *testing.T, c *harness.AWSClient, env *harness.Env, artifacts string, fx *clusterFixture) {
	nodeRoleArn, _ := ensureNodeRole(t, c, fx)
	const nodegroup = "pod-dns-e2e-ng"
	createWorkerNodegroup(t, c, fx, nodegroup, nodeRoleArn, nil)

	worker := nodegroupWorker(t, c, fx, nodegroup, func(w *ec2.Instance) error {
		if aws.StringValue(w.PrivateDnsName) == "" || aws.StringValue(w.PrivateIpAddress) == "" {
			return fmt.Errorf("worker %s has no private DNS name or address yet", aws.StringValue(w.InstanceId))
		}
		return nil
	})
	privateName := aws.StringValue(worker.PrivateDnsName)
	privateIP := aws.StringValue(worker.PrivateIpAddress)
	t.Logf("worker %s: %s -> %s", aws.StringValue(worker.InstanceId), privateName, privateIP)

	kc := harness.NewKubectl(t, writeKubeconfig(t, artifacts, fx.Cluster), getTokenEnv(t, env))
	const podName = "pod-dns-e2e"
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: default
spec:
  restartPolicy: Never
  nodeSelector:
    eks.amazonaws.com/nodegroup: %[2]s
  containers:
  - name: dns
    image: public.ecr.aws/docker/library/busybox:1.36
    command: ["sleep", "3600"]
`, podName, nodegroup)
	path := filepath.Join(artifacts, "pod-dns.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
	t.Cleanup(func() {
		_, _ = kc.Run(60*time.Second, "delete", "-f", path, "--ignore-not-found", "--wait=false")
	})
	harness.OnFailure(t, func() {
		out, _ := kc.Run(30*time.Second, "-n", "default", "exec", podName, "--", "cat", "/etc/resolv.conf")
		harness.DumpFile(t, artifacts, "pod-dns-resolv.txt", []byte(out))
		out, _ = kc.Run(45*time.Second, "-n", "kube-system", "get", "configmap", "coredns", "-o", "yaml")
		harness.DumpFile(t, artifacts, "pod-dns-coredns.txt", []byte(out))
	})
	out, err := kc.Run(60*time.Second, "apply", "-f", path)
	require.NoErrorf(t, err, "apply pod:\n%s", out)
	waitPodReady(t, kc, podName)

	lookup := func(name, want string) error {
		out, err := kc.Run(30*time.Second, "-n", "default", "exec", podName, "--", "nslookup", name)
		if err != nil {
			return fmt.Errorf("nslookup %s: %v\n%s", name, err, out)
		}
		addrs := answerAddrs(out)
		if len(addrs) == 0 {
			return fmt.Errorf("nslookup %s returned no address:\n%s", name, out)
		}
		if want != "" && !slices.Contains(addrs, want) {
			return fmt.Errorf("nslookup %s did not return %s:\n%s", name, want, out)
		}
		return nil
	}
	harness.Phase(t, "Resolving %s from the pod", privateName)
	harness.EventuallyErr(t, func() error { return lookup(privateName, privateIP) }, 90*time.Second, 10*time.Second)
	harness.Phase(t, "Resolving %s from the pod", podDNSPublicName)
	harness.EventuallyErr(t, func() error { return lookup(podDNSPublicName, "") }, 90*time.Second, 10*time.Second)
}

// answerAddrs returns the answer addresses of busybox nslookup output. The
// server line carries a port, so it is not a plain IP and is skipped.
func answerAddrs(out string) []string {
	var addrs []string
	for line := range strings.Lines(out) {
		addr, ok := strings.CutPrefix(strings.TrimSpace(line), "Address:")
		if addr = strings.TrimSpace(addr); ok && net.ParseIP(addr) != nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}
