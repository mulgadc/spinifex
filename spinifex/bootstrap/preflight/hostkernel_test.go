package preflight

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/ulikunitz/xz"
)

// kernelFixture builds a root whose /proc reports the given kernel release,
// with the given os-release ID and VERSION_ID, and the given dpkg package
// entries ("name=version"). Each dpkg entry carries the identity chain: an
// md5sums entry for the boot binary and a matching on-disk
// boot/vmlinuz-<release> whose embedded version line names the release (the
// booted-build match comes from the procVersion stub the tests set). An
// empty release writes no osrelease file, the unreadable-host case.
func kernelFixture(t *testing.T, release, id, versionID string, dpkg ...string) string {
	t.Helper()
	root := t.TempDir()
	stubLockPackageDB(t)
	stubProcVersion(t, fixtureVersionLine(release))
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
		body := fixtureVersionLine(release) + "\n"
		sum := fmt.Sprintf("%x", md5.Sum([]byte(body)))
		writeKernelFile(t, root, "var/lib/dpkg/info/"+name+".md5sums",
			sum+"  boot/vmlinuz-"+release+"\n")
		writeKernelFile(t, root, "boot/vmlinuz-"+release, body)
	}
	return root
}

// kernelFixtureWithStatus is kernelFixture with the dpkg stanza's Status
// line under the test's control: hold states, removed states.
func kernelFixtureWithStatus(t *testing.T, release, id, versionID, dpkg, status string) string {
	t.Helper()
	root := kernelFixture(t, release, id, versionID, dpkg)
	name, version, _ := strings.Cut(dpkg, "=")
	writeKernelFile(t, root, "var/lib/dpkg/status",
		"Package: "+name+"\nStatus: "+status+"\nVersion: "+version+"\n\n")
	return root
}

// fixtureVersionLine is the version line a fixture kernel image embeds and
// the stubbed /proc/version reports: the same build, by construction.
func fixtureVersionLine(release string) string {
	return "Linux version " + release + " (fixture@example) #1-Fixture SMP PREEMPT_DYNAMIC Thu Jan  1 00:00:00 UTC 2026"
}

// stubLockPackageDB replaces the dpkg-lock seam for one test.
func stubLockPackageDB(t *testing.T) {
	t.Helper()
	old := lockPackageDB
	lockPackageDB = func() (func(), error) { return func() {}, nil }
	t.Cleanup(func() { lockPackageDB = old })
}

// stubProcVersion pins the running-kernel version line for one test.
func stubProcVersion(t *testing.T, line string) {
	t.Helper()
	old := procVersion
	procVersion = func() (string, error) { return line, nil }
	t.Cleanup(func() { procVersion = old })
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
		{"6.8.0-149-generic", false, "6.8", ""},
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
		{"6.8.0-149.149", "6.8.0-149.149~22.04.1", 1},
		{"6.8.0-150.150~22.04.2", "6.8.0-149.149~22.04.1", 1},
		{"5.15.0-203.213", "5.15.0-203.212", 1},
		{"5.15.0-203.213", "5.15.0-204.214", -1},
		{"6.12.113-1", "6.12.113-1", 0},
		{"2.0", "10.0", -1},
		{"1.10", "1.9", 1},
		{"6.8.0+149.149", "6.8.0-149.149", -1},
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
		{"6.12.0-208.112.5.el10uek", "6.12.0-208.112.5", 1},
		{"6.12.0-207.111.5.el10uek", "6.12.0-208.112.5", -1},
		{"6.12.0-208.112.5.el10uek", "6.12.0-208.112.5.el10uek", 0},
		{"1.0", "1.0.1", -1},
		{"1.0", "1.0a", -1},
		{"2.1", "2.1.1", -1},
		{"1.02", "1.2", 0}, // equal numerically despite the leading zero
		{"a1", "a2", -1},
		{"6.12.0-208.112.5~rc1.el10uek", "6.12.0-208.112.5", -1},
		{"1.0~rc1", "1.0", -1},
		{"1.0", "1.0~rc1", 1},
		{"6.12.0-208.112.6", "6.12.0-208.112.5~rc1", 1},
		{"1.0.", "1.0-", 0}, // separators only, both exhausted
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
	// A mainline or upstream-stable release verifies on its own, on a distro
	// no floor table covers: the ladder is the evidence exactly there.
	root := kernelFixture(t, "6.12.113", "fedora", "41")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Equal(t, "host-kernel", r.Kind)
	assert.Contains(t, r.Detail, "6.12-series fix floor 6.12.113")

	root = kernelFixture(t, "7.4.1-custom", "ubuntu", "24.04")
	// A real host's dpkg database exists with other packages' records; the
	// running kernel's is simply not among them.
	writeKernelFile(t, root, "var/lib/dpkg/status", "Package: libc6\nStatus: install ok installed\nVersion: 2.36-9\n\n")
	r = checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "a self-built kernel past the mainline floor verifies from its release: no package records, and its release string is honest about an rc build")
}

func TestCheckHostKernel_PackagelessDistroBuildLadders(t *testing.T) {
	// A distro build whose package records are gone has only its release
	// string, and the ladder reads it like any self-built kernel: the
	// residual risk is a distro build whose package was removed to dodge the
	// floor, which the record below owns — package evidence is still the
	// requirement wherever a package exists.
	root := kernelFixture(t, "7.3.0-9-generic", "ubuntu", "26.10")
	writeKernelFile(t, root, "var/lib/dpkg/status", "")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "no distro package records")
}

func TestCheckHostKernel_DistroBuildRequiresPackageEvidence(t *testing.T) {
	// Ubuntu's 26.10 7.3 builds branch from the 7.3 rc series while their
	// release strings read 7.3.0: the mainline floor cannot tell a build from
	// before the fix landed from one after it. The package version against
	// the advisory's first fixed build is the evidence, and the ladder never
	// accepts a distro build — a kernel numbered below the advisory floor
	// refuses however its base string reads.
	root := kernelFixture(t, "7.3.0-9-generic", "ubuntu", "26.10",
		"linux-image-7.3.0-9-generic=7.3.0-9.9")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status, "the mainline floor must not accept a distro build: detail %s", r.Detail)
	assert.Contains(t, r.Detail, "predates the ubuntu generic floor 7.3.0-10.10")

	fixed := kernelFixture(t, "7.3.0-10-generic", "ubuntu", "26.10",
		"linux-image-7.3.0-10-generic=7.3.0-10.10")
	r = checkHostKernel(fixed)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "7.3.0-10.10")
}

func TestCheckHostKernel_UbuntuFloor(t *testing.T) {
	// Ubuntu 24.04: the package version identifies the exact build, and the
	// recorded floor is the advisory's first fixed one.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "linux-image-6.8.0-149-generic 6.8.0-149.149")
	assert.Contains(t, r.Detail, "CVE-2026-99999")

	root = kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-148.148")
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "predates the ubuntu generic floor 6.8.0-149.149")
	assert.Contains(t, r.Detail, kernelFixCommit)
}

func TestCheckHostKernel_UbuntuHWE(t *testing.T) {
	// Ubuntu 22.04 running the HWE 6.8 kernel: the floor carries the jammy
	// backport suffix, and dpkg ordering reads it below the plain build.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "22.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149~22.04.1")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "linux-hwe-6.8")

	// A jammy 5.15 GA kernel finds the 5.15 floor, not the 6.8 one.
	root = kernelFixture(t, "5.15.0-203-generic", "ubuntu", "22.04",
		"linux-image-5.15.0-203-generic=5.15.0-203.213")
	r = checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)

	root = kernelFixture(t, "5.15.0-203-generic", "ubuntu", "22.04",
		"linux-image-5.15.0-151-generic=5.15.0-150.160")
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
}

func TestCheckHostKernel_DebianPrereleaseFails(t *testing.T) {
	// A Debian prerelease orders below the final whatever its numbers say:
	// 7.3~rc1-1 does not carry a fix that landed in 7.3, so it refuses
	// instead of passing the 7.3 floor.
	root := kernelFixture(t, "7.3.0-rc1-amd64", "debian", "13",
		"linux-image-7.3.0-rc1-amd64=7.3~rc1-1")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "is a prerelease; the fix floors are final releases")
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
	stubRPMKernels(t, []rpmKernel{{name: "kernel-uek", version: "6.12.0-208.112.5.el10uek"}})
	root := kernelFixture(t, "6.12.0-208.112.5.el10uek.x86_64", "ol", "10.2")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "kernel-uek 6.12.0-208.112.5.el10uek")
	assert.Contains(t, r.Detail, "ELSA-2026-500572")

	// An installed build below the floor fails, with the floor named.
	oldRoot := kernelFixture(t, "6.12.0-207.111.4.el10uek.x86_64", "ol", "10.2")
	stubRPMKernels(t, []rpmKernel{{name: "kernel-uek", version: "6.12.0-207.111.4.el10uek"}})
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
	// The floor speaks for the kernel family its advisory covered, and a
	// family the advisory does not fix has no entry at all: the tracker
	// records linux-nvidia-6.17 on noble as end of life with no fix, so a
	// 6.17 nvidia kernel refuses whatever its build, and the fixed
	// linux-nvidia 6.8 family verifies at its own floor.
	root := kernelFixture(t, "6.8.0-1067-nvidia", "ubuntu", "24.04",
		"linux-image-6.8.0-1067-nvidia=6.8.0-1067.70")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)

	unfixed := kernelFixture(t, "6.17.0-1022-nvidia", "ubuntu", "24.04",
		"linux-image-6.17.0-1022-nvidia=6.17.0-1022.22")
	r = checkHostKernel(unfixed)
	assert.Equal(t, Failed, r.Status,
		"the tracker records linux-nvidia-6.17 on noble as end of life with no fix")
	assert.Contains(t, r.Detail, "flavor nvidia")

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
	root := kernelFixture(t, "7.3.0-rc1", "fedora", "41")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, kernelFixCommit)
}

func TestCheckHostKernel_NoDistroID(t *testing.T) {
	// An OS release that names no distro cannot place the kernel: it fails
	// closed before the ladder, or a distro build below its package floor
	// passes on its base release.
	root := kernelFixture(t, "7.3.0-9-generic", "", "")
	writeKernelFile(t, root, "etc/os-release", "VERSION_ID=26.10\n")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "names no distro")
}

func TestCheckHostKernel_RemovedSignedPackageDoesNotMaskUnsigned(t *testing.T) {
	// A switch to the unsigned kernel leaves the signed package's status
	// record and checksum files behind: the version counts only from a
	// stanza whose status says installed, so the residual record cannot
	// send verification to the removed package's files.
	rel := "6.8.0-149-generic"
	root := kernelFixture(t, rel, "ubuntu", "24.04",
		"linux-image-unsigned-"+rel+"=6.8.0-149.149")

	// The removed signed package's residual record, with a version below
	// the floor and a checksum file that does not match the boot binary:
	// verification that consulted it would fail here.
	body := fixtureVersionLine(rel) + "\n"
	sum := fmt.Sprintf("%x", md5.Sum([]byte(body)))
	b, err := os.ReadFile(filepath.Join(root, "var/lib/dpkg/info/linux-image-unsigned-"+rel+".md5sums"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(b), sum+"  "),
		"the unsigned package's checksum file must match the boot binary the fixture wrote")
	status, err := os.ReadFile(filepath.Join(root, "var/lib/dpkg/status"))
	require.NoError(t, err)
	writeKernelFile(t, root, "var/lib/dpkg/status",
		"Package: linux-image-"+rel+"\nStatus: deinstall ok config-files\nVersion: 6.8.0-148.148\n\n"+string(status))
	writeKernelFile(t, root, "var/lib/dpkg/info/linux-image-"+rel+".md5sums",
		strings.Repeat("0", 32)+"  boot/vmlinuz-"+rel+"\n")

	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "linux-image-unsigned-"+rel+" 6.8.0-149.149")
}

func TestCheckHostKernel_HeldPatchedKernelVerifies(t *testing.T) {
	// A held kernel is an operator's deliberate pin of an installed build:
	// its files are in use exactly as an installed one's are, so holding a
	// patched kernel must not force the unsupported override. Build
	// verification is the checksum and boot-identity checks' work either way.
	root := kernelFixtureWithStatus(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149", "hold ok installed")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
}

func TestCheckHostKernel_MissingOSRelease(t *testing.T) {
	// A host whose OS release is unreadable is a kernel the check cannot
	// place: it fails closed before the ladder runs, because a distro build
	// below its package floor would otherwise pass on its base release —
	// even one whose base string reads past the mainline floor.
	root := kernelFixture(t, "7.4.1-custom", "", "")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "cannot read the OS release")
}

func TestCheckHostKernel_OsReleaseFallback(t *testing.T) {
	// Images that ship no /etc/os-release carry the same fields at systemd's
	// second location: the distro is identified from there and the check
	// proceeds — here to the ladder, on a distro no floor table covers.
	root := kernelFixture(t, "7.4.1-custom", "", "")
	writeKernelFile(t, root, "usr/lib/os-release", "ID=arch\nVERSION_ID=rolling\n")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "detail: %s", r.Detail)
	assert.Contains(t, r.Detail, "7.4-series fix floor 7.3")
}

func TestCheckHostKernel_MissingPackage(t *testing.T) {
	// A distro-managed kernel below the ladder with no package entry cannot
	// be verified: the release predates every floor, so the absence of
	// package records leaves nothing to vouch for it.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04")
	writeKernelFile(t, root, "var/lib/dpkg/status", "")
	r := checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "no package for the running kernel")
}

func TestCheckHostKernel_BootedBuildIdentity(t *testing.T) {
	// The dpkg package name is ABI-stable, so the evidence is about the
	// booted build only when the identity holds: the on-disk boot binary
	// matches the package's md5sums and the package predates this boot.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149")
	r := checkHostKernel(root)
	assert.Equal(t, OK, r.Status, "the full identity chain verifies: %s", r.Detail)

	// An on-disk binary that the package does not vouch for fails closed.
	body := "tampered-binary"
	writeKernelFile(t, root, "boot/vmlinuz-6.8.0-149-generic", body)
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "does not match the installed package")

	// A bootloader that boots a stale image sharing the release name: the
	// running kernel's version line differs from the on-disk build's, so the
	// gate refuses until the host reboots into the installed build.
	root = kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-150.150")
	// The stale image shares the release, compiler and build flags; only the
	// build timestamp differs, which is exactly the mismatch the identity
	// check exists to catch.
	stale := strings.Replace(fixtureVersionLine("6.8.0-149-generic"),
		"Thu Jan  1 00:00:00 UTC 2026", "Sat Mar 14 09:26:53 UTC 2025", 1)
	stubProcVersion(t, stale)
	r = checkHostKernel(root)
	assert.Equal(t, Failed, r.Status)
	assert.Contains(t, r.Detail, "the booted build is not the installed build")

	// No md5sums record, no identity: fail closed.
	root = kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149")
	require.NoError(t, os.Remove(filepath.Join(root, "var/lib/dpkg/info/linux-image-6.8.0-149-generic.md5sums")))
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
		{name: "kernel-uek", version: "6.12.0-208.112.5.el10uek"},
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
		"6.12.113":          {6, 12, 113},
		"6.12.113-1":        {6, 12, 113},
		"6.12.113-custom":   {6, 12, 113},
		"6.12-113-custom":   {6, 12, 0},
		"6.12.0-208.112.5":  {6, 12, 0},
		"5.15.223":          {5, 15, 223},
		"6.8.0-149-generic": {6, 8, 0},
		"6.1.0-18-amd64":    {6, 1, 0},
	} {
		got, ok := upstreamTriple(rel)
		require.True(t, ok, "release %s", rel)
		assert.Equal(t, want, got, "release %s", rel)
	}
	_, ok := upstreamTriple("not-a-version")
	assert.False(t, ok)
}

func TestOnDiskBuildVersion_GzipStream(t *testing.T) {
	// arm64 EFI stubs carry the image as a gzip stream from byte 0; the
	// version line sits in the decompressed payload.
	line := fixtureVersionLine("6.17.0-1022-nvidia")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(strings.Repeat("\x00", 4096) + line + "\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	lines := bootVersionLines(buf.Bytes())
	assert.Contains(t, lines, line)
}

func TestBuildLineMatches(t *testing.T) {
	running := "Linux version 6.17.0-1022-nvidia (buildd@example) (gcc-13) #22-Ubuntu SMP PREEMPT_DYNAMIC Wed May 27 19:31:58 UTC 2026"
	// An embedded copy carrying a distro annotation after the stamp is the
	// same build.
	assert.True(t, buildLineMatches([]string{
		running + " (Ubuntu 6.8.0-149.149-nvidia 6.8.13)",
	}, running))
	// A different build of the same release diverges at the stamp.
	assert.False(t, buildLineMatches([]string{
		"Linux version 6.17.0-1022-nvidia (buildd@example) (gcc-13) #22-Ubuntu SMP PREEMPT_DYNAMIC Sat Mar 14 09:26:53 UTC 2026 (Ubuntu 6.17.0-1022.21-nvidia)",
	}, running))
	// A banner that ends before its stamp, or carries a blank where the
	// stamp belongs, is not an identity — the shape of Ubuntu's date-less
	// embedded copy beside the complete one.
	assert.False(t, buildLineMatches([]string{
		"Linux version 6.17.0-1022-nvidia (buildd@example) (gcc-13) #22-Ubuntu SMP PREEMPT_DYNAMIC  (Ubuntu 6.17.0-1022.21-nvidia)",
	}, running))
	assert.False(t, buildLineMatches([]string{
		"Linux version 6.17.0-1022-nvidia (buildd@example) (gcc-13)",
	}, running))
	// A running line with no stamp cannot be matched at all.
	assert.False(t, buildLineMatches([]string{running}, "Linux version 6.17.0-1022-nvidia"))
}

func TestBootVersionLines_X86BzImage(t *testing.T) {
	// An x86 bzImage carries only a short release string uncompressed in its
	// setup header and the full banner inside its compressed payload: the
	// banner must come out of the embedded gzip stream.
	line := fixtureVersionLine("6.8.0-149-generic")
	var payload bytes.Buffer
	zw := gzip.NewWriter(&payload)
	_, err := zw.Write([]byte(strings.Repeat("\x00", 512) + line + "\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	image := append([]byte("MZ\x00\x00short-6.8.0-149-generic"), 0x1f, 0x8b)
	image = append(image, payload.Bytes()...)
	// Trailing image bytes after the member: the reader must stop at the
	// member's end, not treat them as another gzip stream.
	image = append(image, bytes.Repeat([]byte{0x00, 0xff}, 64)...)

	lines := bootVersionLines(image)
	assert.Contains(t, lines, line, "the full banner comes from the compressed payload")
}

func TestBootVersionLines_ZstdPayload(t *testing.T) {
	// Ubuntu's amd64 builds compress the payload with Zstandard: the banner
	// sits in a zstd frame inside the image, not a gzip stream.
	line := fixtureVersionLine("6.8.0-149-generic")
	var payload bytes.Buffer
	zw, err := zstd.NewWriter(&payload)
	require.NoError(t, err)
	_, err = zw.Write([]byte(strings.Repeat("\x00", 512) + line + "\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	image := append([]byte("MZ\x00\x00short-6.8.0-149-generic"), zstdMagic...)
	image = append(image, payload.Bytes()...)
	// Trailing image bytes after the frame: the reader must stop at the
	// frame's end, not error past the decoded banner.
	image = append(image, bytes.Repeat([]byte{0x00, 0xff}, 64)...)

	lines := bootVersionLines(image)
	assert.Contains(t, lines, line, "the banner comes out of the zstd payload")
}

func TestBootVersionLines_XzPayload(t *testing.T) {
	// Debian 13's amd64 builds compress the payload with XZ: the banner sits
	// in an xz stream inside the image, not a gzip or zstd frame.
	line := fixtureVersionLine("6.12.113-amd64")
	var payload bytes.Buffer
	xw, err := xz.NewWriter(&payload)
	require.NoError(t, err)
	_, err = xw.Write([]byte(strings.Repeat("\x00", 512) + line + "\n"))
	require.NoError(t, err)
	require.NoError(t, xw.Close())

	image := append([]byte("MZ\x00\x00short-6.12.113-amd64"), xzMagic...)
	image = append(image, payload.Bytes()...)
	image = append(image, bytes.Repeat([]byte{0x00, 0xff}, 64)...)

	lines := bootVersionLines(image)
	assert.Contains(t, lines, line, "the banner comes out of the xz payload")
}

func TestBootVersionLines_NoLine(t *testing.T) {
	// An image without a readable version line extracts nothing, which the
	// identity check treats as a refusal.
	assert.Nil(t, bootVersionLines([]byte("not a kernel image")))
}

func TestCheckHostKernel_UnreadableBootImageWarns(t *testing.T) {
	// A check run below the boot image's owner cannot tie the package
	// version to the booted build: it reports a warning naming the privilege
	// limit rather than a failure that has not been established. The
	// install and deploy gates run with root, where the chain applies; the
	// daemon's unit carries CAP_DAC_OVERRIDE, so its startup check reads the
	// image and verifies.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149")
	old := readBootBinary
	readBootBinary = func(string) ([]byte, error) { return nil, os.ErrPermission }
	t.Cleanup(func() { readBootBinary = old })
	r := checkHostKernel(root)
	assert.Equal(t, Warning, r.Status)
	assert.Contains(t, r.Detail, "could not be verified at this privilege")
	assert.Contains(t, r.Detail, "sudo spx admin preflight")
}

func TestCheckHostKernel_InCheckHostAt(t *testing.T) {
	// The kernel check rides the host-asset check: a patched kernel shows OK
	// alongside the assets, an unverified one fails the run.
	root := kernelFixture(t, "6.8.0-149-generic", "ubuntu", "24.04",
		"linux-image-6.8.0-149-generic=6.8.0-149.149")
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
