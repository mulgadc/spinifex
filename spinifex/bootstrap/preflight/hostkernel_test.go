package preflight

import (
	"crypto/md5"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kernelFixture builds a root whose /proc reports the given kernel release,
// with the given os-release ID and VERSION_ID, and the given dpkg package
// entries ("name=version"). Each dpkg entry carries the full booted-build
// identity: an md5sums entry for the boot binary, a matching on-disk
// boot/vmlinuz-<release>, and a .list install record older than the (stubbed)
// boot time. An empty release writes no osrelease file, the unreadable-host
// case.
func kernelFixture(t *testing.T, release, id, versionID string, dpkg ...string) string {
	t.Helper()
	root := t.TempDir()
	stubBootTime(t, 1_700_000_000)
	if release != "" {
		writeKernelFile(t, root, "proc/sys/kernel/osrelease", release)
	}
	if id != "" {
		writeKernelFile(t, root, "etc/os-release", "ID="+id+"\nVERSION_ID="+versionID+"\n")
	}
	for _, entry := range dpkg {
		name, version, _ := strings.Cut(entry, "=")
		writeKernelFile(t, root, "var/lib/dpkg/status",
			"Package: "+name+"\nStatus: install ok installed\nVersion: "+version+"\n\n")
		body := "fake-kernel-binary-" + release
		sum := fmt.Sprintf("%x", md5.Sum([]byte(body)))
		writeKernelFile(t, root, "var/lib/dpkg/info/"+name+".md5sums",
			sum+"  boot/vmlinuz-"+release+"\n")
		writeKernelFile(t, root, "boot/vmlinuz-"+release, body)
		list := filepath.Join(root, "var/lib/dpkg/info/"+name+".list")
		require.NoError(t, os.WriteFile(list, nil, 0o644))
		before := time.Unix(1_700_000_000-3600, 0)
		require.NoError(t, os.Chtimes(list, before, before))
	}
	return root
}

// stubBootTime pins the boot-time seam for one test.
func stubBootTime(t *testing.T, btime int64) {
	t.Helper()
	old := bootTime
	bootTime = func() (int64, error) { return btime, nil }
	t.Cleanup(func() { bootTime = old })
}

func writeKernelFile(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

// stubRPMKernels replaces the rpm database seam for one test.
func stubRPMKernels(t *testing.T, kernels []rpmKernel) {
	t.Helper()
	old := rpmKernels
	rpmKernels = func() ([]rpmKernel, error) { return kernels, nil }
	t.Cleanup(func() { rpmKernels = old })
}

func TestUpstreamCarriesFix(t *testing.T) {
	for _, tc := range []struct {
		rel    string
		ok     bool
		series string
		floor  string
	}{
		{"6.12.113", true, "6.12", "6.12.113"},
		{"6.12.112", false, "6.12", "6.12.113"},
		{"6.1.190-1", true, "6.1", "6.1.190"},
		{"6.6.159", true, "6.6", "6.6.159"},
		{"5.15.223", true, "5.15", "5.15.223"},
		{"7.2.11", true, "7.2", "7.2.11"},
		{"7.2.10", false, "7.2", "7.2.11"},
		{"7.3.0", true, "7.3", "7.3"},
		{"7.4.1-custom", true, "7.4", "7.3"},
		{"6.8.0-52-generic", false, "6.8", ""},
		{"6.18.0-5.9", false, "6.18", "6.18.57"},
		{"6.18.57", true, "6.18", "6.18.57"},
		{"6.19.0", false, "6.19", ""},
		{"7.3.0-rc1", false, "", ""},
		{"6.12.113-rc0", false, "", ""},
	} {
		ok, series, floor := upstreamCarriesFix(tc.rel)
		assert.Equal(t, tc.ok, ok, "release %s", tc.rel)
		if tc.series != "" {
			assert.Equal(t, tc.series, series, "release %s series", tc.rel)
		}
		if tc.floor != "" {
			assert.Equal(t, tc.floor, floor, "release %s floor", tc.rel)
		}
	}
}

func TestDpkgVersionCompare(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int // sign of compare(a, b)
	}{
		{"1.0", "1.0", 0},
		{"1.0~rc1", "1.0", -1},
		{"1.0", "1.0a", -1},
		{"1.0a", "1.0~rc1", 1},
		{"6.8.0-52.53", "6.8.0-52.53~22.04.1", 1},
		{"6.8.0-53.55~22.04.2", "6.8.0-52.53~22.04.1", 1},
		{"5.15.0-151.161", "5.15.0-151.160", 1},
		{"5.15.0-151.161", "5.15.0-152.161", -1},
		{"6.12.113-1", "6.12.113-1", 0},
		{"2.0", "10.0", -1},
		{"1.10", "1.9", 1},
		{"6.8.0+52.53", "6.8.0-52.53", -1},
		{"1.0a", "1.0+", -1},
		{"1.0sprite", "1.0+sprite", -1},
	} {
		got := dpkgVersionCompare(tc.a, tc.b)
		assert.Equal(t, tc.want, sign(got), "compare(%s, %s)", tc.a, tc.b)
		assert.Equal(t, -tc.want, sign(dpkgVersionCompare(tc.b, tc.a)), "compare(%s, %s) antisymmetric", tc.b, tc.a)
	}
}

func TestRpmVersionCompare(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"6.12.0-100.12.1.el10uek", "6.12.0-100.12.1", 1},
		{"6.12.0-100.11.1.el10uek", "6.12.0-100.12.1", -1},
		{"6.12.0-100.12.1.el10uek", "6.12.0-100.12.1.el10uek", 0},
		{"1.0", "1.0.1", -1},
		{"1.0", "1.0a", -1},
		{"2.1", "2.1.1", -1},
		{"1.02", "1.2", 0}, // equal numerically despite the leading zero
		{"a1", "a2", -1},
	} {
		got := rpmVersionCompare(tc.a, tc.b)
		assert.Equal(t, tc.want, sign(got), "compare(%s, %s)", tc.a, tc.b)
	}
}

func sign(i int) int {
	switch {
	case i < 0:
		return -1
	case i > 0:
		return 1
	default:
		return 0
	}
}

func TestCheckHostKernel_UpstreamRelease(t *testing.T) {
	// A mainline or upstream-stable release verifies on its own, without any
	// distro evidence at all.
	root := kernelFixture(t, "6.12.113", "", "")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Equal(t, "host-kernel", r.Kind)
	assert.Contains(t, r.Detail, "6.12-series fix floor 6.12.113")

	root = kernelFixture(t, "7.4.1-custom", "ubuntu", "24.04")
	r = checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "a release past the mainline floor verifies without a package db")
}

func TestCheckHostKernel_UbuntuFloor(t *testing.T) {
	// Ubuntu 24.04: the package version identifies the exact build, and the
	// recorded floor is the advisory's first fixed one.
	root := kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-52.53")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "linux-image-6.8.0-52-generic 6.8.0-52.53")
	assert.Contains(t, r.Detail, "CVE-2026-99999")

	root = kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-51.52")
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "predates the ubuntu generic floor 6.8.0-52.53")
	assert.Contains(t, r.Detail, kernelFixCommit)
}

func TestCheckHostKernel_UbuntuHWE(t *testing.T) {
	// Ubuntu 22.04 running the HWE 6.8 kernel: the floor carries the jammy
	// backport suffix, and dpkg ordering reads it below the plain build.
	root := kernelFixture(t, "6.8.0-52-generic", "ubuntu", "22.04",
		"linux-image-6.8.0-52-generic=6.8.0-52.53~22.04.1")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "linux-hwe-6.8")

	// A jammy 5.15 GA kernel finds the 5.15 floor, not the 6.8 one.
	root = kernelFixture(t, "5.15.0-151-generic", "ubuntu", "22.04",
		"linux-image-5.15.0-151-generic=5.15.0-151.161")
	r = checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)

	root = kernelFixture(t, "5.15.0-151-generic", "ubuntu", "22.04",
		"linux-image-5.15.0-151-generic=5.15.0-150.160")
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
}

func TestCheckHostKernel_DebianUpstreamPart(t *testing.T) {
	// Debian-family kernels are verified from their package version's
	// upstream part against the upstream floors.
	root := kernelFixture(t, "6.12.0-5-amd64", "debian", "13",
		"linux-image-6.12.0-5-amd64=6.12.113-1")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "carries upstream 6.12.113")

	root = kernelFixture(t, "6.12.0-5-amd64", "debian", "13",
		"linux-image-6.12.0-5-amd64=6.12.30-1")
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "predates every release known to carry the fix")
}

func TestCheckHostKernel_OracleUEK(t *testing.T) {
	// Oracle Linux: the running kernel is matched against the rpm database by
	// VERSION-RELEASE, and compared with rpmvercmp against the UEK floor.
	stubRPMKernels(t, []rpmKernel{{name: "kernel-uek", version: "6.12.0-100.12.1.el10uek"}})
	root := kernelFixture(t, "6.12.0-100.12.1.el10uek.x86_64", "ol", "10.2")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "kernel-uek 6.12.0-100.12.1.el10uek")
	assert.Contains(t, r.Detail, "Oracle Linux ELBA")

	// An installed build below the floor fails, with the floor named.
	oldRoot := kernelFixture(t, "6.12.0-100.11.1.el10uek.x86_64", "ol", "10.2")
	stubRPMKernels(t, []rpmKernel{{name: "kernel-uek", version: "6.12.0-100.11.1.el10uek"}})
	r = checkHostKernel(oldRoot)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "predates the ol kernel-uek floor")

	// An installed kernel that does not match the running one fails the
	// lookup rather than verifying the wrong package.
	stubRPMKernels(t, []rpmKernel{{name: "kernel", version: "5.14.0-1.el10"}})
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "no installed rpm kernel matches")
}

func TestCheckHostKernel_FloorMatchesKernelFlavor(t *testing.T) {
	// The floor speaks for the kernel family its advisory covered: the noble
	// NVIDIA 6.17 floor does not verify a generic 6.17 kernel, and the UEK
	// floor does not verify the RHCK.
	root := kernelFixture(t, "6.17.0-1022-nvidia", "ubuntu", "24.04",
		"linux-image-6.17.0-1022-nvidia=6.17.0-1022.22")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)

	generic := kernelFixture(t, "6.17.0-9-generic", "ubuntu", "24.04",
		"linux-image-6.17.0-9-generic=6.17.0-9.10")
	r = checkHostKernel(generic)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "flavor generic")

	rhck := kernelFixture(t, "5.14.0-1.el10.x86_64", "ol", "10.2")
	stubRPMKernels(t, []rpmKernel{{name: "kernel", version: "5.14.0-1.el10"}})
	r = checkHostKernel(rhck)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "flavor kernel",
		"the RHCK is its own rpm family, and no floor is recorded for it")
}

func TestCheckHostKernel_UnreadableRelease(t *testing.T) {
	root := kernelFixture(t, "", "ubuntu", "24.04")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "cannot read the running kernel's release")
}

func TestCheckHostKernel_UnknownDistro(t *testing.T) {
	// A distro with no recorded floor fails with the action that records one,
	// rather than guessing from a version scheme it does not know.
	root := kernelFixture(t, "6.18.0-5.9-arch", "arch", "rolling")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "no recorded fix floor for arch rolling, kernel series 6.18, flavor arch")
}

func TestCheckHostKernel_ReleaseCandidateFailsClosed(t *testing.T) {
	// A release candidate is below its final release whatever its numbers
	// say: 7.3.0-rc1 does not carry a fix that landed in 7.3.0, so it fails
	// the upstream ladder and looks for distro evidence.
	root := kernelFixture(t, "7.3.0-rc1", "", "")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, kernelFixCommit)
}

func TestCheckHostKernel_MissingPackage(t *testing.T) {
	// A distro-managed kernel with no package entry cannot be verified: the
	// package version is the evidence, so its absence fails closed.
	root := kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "no package for the running kernel")
}

func TestCheckHostKernel_BootedBuildIdentity(t *testing.T) {
	// The dpkg package name is ABI-stable, so the evidence is about the
	// booted build only when the identity holds: the on-disk boot binary
	// matches the package's md5sums and the package predates this boot.
	root := kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-52.53")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "the full identity chain verifies: %s", r.Detail)

	// An on-disk binary that the package does not vouch for fails closed.
	body := "tampered-binary"
	writeKernelFile(t, root, "boot/vmlinuz-6.8.0-52-generic", body)
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "does not match the installed package")

	// A package installed after this boot means the running kernel predates
	// the installed build: the gate refuses until the host reboots into it.
	root = kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-53.55")
	list := filepath.Join(root, "var/lib/dpkg/info/linux-image-6.8.0-52-generic.list")
	after := time.Unix(1_700_000_000+100, 0)
	require.NoError(t, os.Chtimes(list, after, after))
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "reboot into the installed build")

	// No md5sums record, no identity: fail closed.
	root = kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-52.53")
	require.NoError(t, os.Remove(filepath.Join(root, "var/lib/dpkg/info/linux-image-6.8.0-52-generic.md5sums")))
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "cannot read the installed package's md5sums")
}

func TestCheckHostKernel_RpmEvidenceStaysOnTheBootedBuild(t *testing.T) {
	// rpm builds coexist under distinct VERSION-RELEASEs and the uname names
	// one of them: an installed newer build never vouches for the running
	// older one.
	stubRPMKernels(t, []rpmKernel{
		{name: "kernel-uek", version: "6.12.0-100.11.1.el10uek"},
		{name: "kernel-uek", version: "6.12.0-100.12.1.el10uek"},
	})
	root := kernelFixture(t, "6.12.0-100.11.1.el10uek.x86_64", "ol", "10.2")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "6.12.0-100.11.1.el10uek predates")
}

func TestUpstreamTriple_LocalSuffixIsNotPatchLevel(t *testing.T) {
	// The third number counts only when a dot separates it: a dash-separated
	// third number is a local suffix on the base series, so
	// "6.12-113-custom" is upstream 6.12.0, not 6.12.113.
	for rel, want := range map[string][3]int{
		"6.12.113":         {6, 12, 113},
		"6.12.113-1":       {6, 12, 113},
		"6.12.113-custom":  {6, 12, 113},
		"6.12-113-custom":  {6, 12, 0},
		"6.12.0-100.12.1":  {6, 12, 0},
		"5.15.223":         {5, 15, 223},
		"6.8.0-52-generic": {6, 8, 0},
		"6.1.0-18-amd64":   {6, 1, 0},
	} {
		got, ok := upstreamTriple(rel)
		require.True(t, ok, "release %s", rel)
		assert.Equal(t, want, got, "release %s", rel)
	}
	_, ok := upstreamTriple("not-a-version")
	assert.False(t, ok)
}

func TestCheckHostKernel_InCheckHostAt(t *testing.T) {
	// The kernel check rides the host-asset check: a patched kernel shows OK
	// alongside the assets, an unverified one fails the run.
	root := kernelFixture(t, "6.8.0-52-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-52-generic=6.8.0-52.53")
	results := CheckHostAt(root)
	r := findResult(t, results, kernelReleasePath)
	assert.Equal(t, OK, r.Status)

	root = kernelFixture(t, "6.8.0-51-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-51-generic=6.8.0-51.52")
	results = CheckHostAt(root)
	r = findResult(t, results, kernelReleasePath)
	assert.Equal(t, Failed, r.Status)
	assert.True(t, HasProblem(results))
}
