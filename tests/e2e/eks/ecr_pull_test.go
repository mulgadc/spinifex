//go:build e2e

package eks

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ecr"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

const (
	ecrPullSourceImage = "public.ecr.aws/docker/library/busybox:1.36"
	ecrPullOnlyPolicy  = "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly"
)

// runPodPullsFromECR pushes an image to the account's ECR repository and runs
// it in a pod with no imagePullSecret. The kubelet must pull it with the node
// role, which has only the ECR pull-only policy, as on AWS.
func runPodPullsFromECR(t *testing.T, c *harness.AWSClient, env *harness.Env, artifacts string, fx *clusterFixture) {
	repo := strings.ToLower(fx.ClusterName) + "-ecr-pull"
	out, err := c.ECR.CreateRepository(&ecr.CreateRepositoryInput{RepositoryName: aws.String(repo)})
	require.NoError(t, err, "create-repository %s", repo)
	t.Cleanup(func() { harness.DeleteECRRepositoryBestEffort(c, repo) })
	uri := aws.StringValue(out.Repository.RepositoryUri)
	host, _, _ := strings.Cut(uri, "/")
	ref := uri + ":v1"
	t.Logf("repository URI: %s", uri)

	harness.Phase(t, "Pushing %s to %s", ecrPullSourceImage, ref)
	// Outside the artifact tree, which a failed run uploads: it holds the token.
	// The file is written, not made by docker login, which can store the token
	// in the user's credential helper.
	cfgDir := t.TempDir()
	auth := base64.StdEncoding.EncodeToString([]byte("AWS:" + harness.ECRGetLoginPassword(t, c)))
	cfg := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, auth)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfg), 0o600))
	docker := harness.NewDocker(t, cfgDir)
	// The workers have the runner's architecture; DOCKER_DEFAULT_PLATFORM must not change it.
	for _, args := range [][]string{
		{"pull", "--platform", "linux/" + runtime.GOARCH, ecrPullSourceImage},
		{"tag", ecrPullSourceImage, ref},
		{"push", ref},
	} {
		dout, derr := docker.Run(5*time.Minute, args...)
		require.NoErrorf(t, derr, "docker %s: %s", args[0], dout)
	}

	nodeRoleArn, nodeRoleName := ensureNodeRole(t, c, fx)
	_, err = c.IAM.AttachRolePolicy(&iam.AttachRolePolicyInput{
		RoleName: aws.String(nodeRoleName), PolicyArn: aws.String(ecrPullOnlyPolicy),
	})
	require.NoError(t, err, "attach %s to %s", ecrPullOnlyPolicy, nodeRoleName)
	t.Cleanup(func() {
		_, _ = c.IAM.DetachRolePolicy(&iam.DetachRolePolicyInput{
			RoleName: aws.String(nodeRoleName), PolicyArn: aws.String(ecrPullOnlyPolicy),
		})
	})

	// SPINIFEX_EKS_ECR_INSTANCE_TYPE runs this worker on another type, such as
	// gb10.large, so the pull is also shown on a container guest worker.
	var types []string
	if it := os.Getenv("SPINIFEX_EKS_ECR_INSTANCE_TYPE"); it != "" {
		types = []string{it}
	}
	const nodegroup = "ecr-pull-e2e-ng"
	createWorkerNodegroup(t, c, fx, nodegroup, nodeRoleArn, nil, types...)

	kc := harness.NewKubectl(t, writeKubeconfig(t, artifacts, fx.Cluster), getTokenEnv(t, env))
	const podName = "ecr-pull-e2e"
	manifestPath := filepath.Join(artifacts, "ecr-pull-pod.yaml")
	require.NoError(t, os.WriteFile(manifestPath, []byte(ecrPullPodManifest(podName, ref, nodegroup)), 0o600))
	t.Cleanup(func() {
		_, _ = kc.Run(60*time.Second, "delete", "-f", manifestPath, "--ignore-not-found", "--wait=false")
	})
	harness.OnFailure(t, func() {
		dump, _ := kc.Run(45*time.Second, "-n", "default", "describe", "pod", podName)
		harness.DumpFile(t, artifacts, "ecr-pull-pod-describe.txt", []byte(dump))
	})

	harness.Phase(t, "Running a pod from %s with no imagePullSecret", ref)
	kout, err := kc.Run(60*time.Second, "apply", "-f", manifestPath)
	require.NoErrorf(t, err, "apply ecr pull pod:\n%s", kout)
	waitPodReady(t, kc, podName)
}

// ecrPullPodManifest renders a pod pinned to nodegroup that runs image and
// names no imagePullSecret, so only the node's credential provider can pull it.
// It tolerates the GPU taint, so it also runs on a GPU worker.
func ecrPullPodManifest(pod, image, nodegroup string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  nodeSelector:
    eks.amazonaws.com/nodegroup: %s
  tolerations:
  - key: nvidia.com/gpu
    operator: Exists
    effect: NoSchedule
  containers:
  - name: main
    image: %s
    imagePullPolicy: Always
    command: ["sh", "-c", "sleep 3600"]
`, pod, nodegroup, image)
}
