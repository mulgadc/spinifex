//go:build lambdatestlink && lambdatestlinkseam

//test:in-package reads the host's prepared files with the guest's unexported package and grant readers

package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lambdav1 "github.com/mulgadc/spinifex/contracts/lambda/v1"
	"github.com/mulgadc/spinifex/spinifex/agents/lambda/hostlink"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/execution"
	hostdaemon "github.com/mulgadc/spinifex/spinifex/runtime/compute/lambda/testlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The files a Firecracker launch boots with are read by the guest's own
// identity, grant and package readers: the configuration archive as init
// extracts it, and the package disk as the first drive.
func TestLambdaTestLinkSeam_FirecrackerPrepareIsReadByTheGuestReaders(t *testing.T) {
	code := testZip(t, map[string]string{"bootstrap": "#!/bin/sh\n"})
	sum := sha256.Sum256(code)
	g := execution.Grant{GrantID: "g-7", AttemptID: "0123456789ab", EnvironmentID: "env-x", Generation: 3, Node: "node1"}
	req := hostdaemon.Request{Grant: g, AttemptID: g.AttemptID, RequestID: "r", Region: "ap-southeast-2",
		AccountID: "123456789012", FunctionID: "fn1", RevisionID: "rev1", Handler: "bootstrap.handler",
		TimeoutMs: 3000, CodeSize: int64(len(code)), CodeSHA256: hex.EncodeToString(sum[:])}
	d := &hostdaemon.Daemon{HostIP: "127.0.0.1", Firecracker: "/test/firecracker"}
	dir := filepath.Join(t.TempDir(), "attempt")
	closeListener, err := d.PrepareAttempt(req, code, dir, "tap0", "02:00:00:00:00:01", "10.0.0.2")
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeListener() })

	b, err := os.ReadFile(filepath.Join(dir, "firecracker.json"))
	require.NoError(t, err)
	var fc struct {
		Drives []struct {
			Path string `json:"path_on_host"`
		} `json:"drives"`
	}
	require.NoError(t, json.Unmarshal(b, &fc))
	require.Len(t, fc.Drives, 2)

	root := filepath.Join(t.TempDir(), "cfg")
	untar(t, fc.Drives[1].Path, root)
	fwCfgDir := filepath.Join(root, "by_name", lambdav1.FwCfgPrefix)
	id, err := hostlink.LoadIdentity(fwCfgDir)
	require.NoError(t, err)
	assert.Equal(t, lambdav1.Scope("ap-southeast-2/123456789012/fn1/env-x/3"), id.Scope)

	grant, err := readGrant(fwCfgDir)
	require.NoError(t, err)
	first := hostlink.Request{GrantID: g.GrantID, AttemptID: g.AttemptID, DeadlineMs: time.Now().Add(time.Minute).UnixMilli()}
	require.NoError(t, checkBinding(id.Scope, grant, first, time.Now()))

	spec, err := readPackageSpec(fwCfgDir)
	require.NoError(t, err)
	assert.Equal(t, req.Handler, spec.handler)
	disk, err := os.Open(fc.Drives[0].Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	task := t.TempDir()
	require.NoError(t, unpack(disk, spec, task, devLimits))
	bootstrap, err := os.ReadFile(filepath.Join(task, "bootstrap"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n", string(bootstrap))
}

// untar extracts archive under root as the runtime image's init does.
func untar(t *testing.T, archive, root string) {
	t.Helper()
	f, err := os.Open(archive)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return
		}
		require.NoError(t, err)
		require.False(t, strings.Contains(h.Name, ".."), h.Name)
		p := filepath.Join(root, h.Name)
		if h.Typeflag == tar.TypeDir {
			require.NoError(t, os.MkdirAll(p, 0o700))
			continue
		}
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, data, 0o600))
	}
}
