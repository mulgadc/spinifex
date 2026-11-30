package preflight

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// SEC-021 requires the host kernel to carry upstream commit 6785011f8b16: on
// a vhost tap, the checksum and segmentation metadata a guest supplies is
// guest-controlled input to the host IP stack, and that commit closes the bug
// that turns it into host memory disclosure. A kernel release alone cannot
// prove a backport — distros ship fixes under older version numbers — but a
// distro package version identifies one exact build, and the distro's
// security advisory maps builds to the fix. The check therefore accepts
// either evidence: an upstream release at or after the per-series fix floor,
// or a distro package version at or after the floor recorded from the
// distro's advisory. Anything it cannot verify fails, naming the fix and the
// supported-kernels docs.

// kernelFixCommit is the upstream commit SEC-021 requires on the TAP path.
const kernelFixCommit = "6785011f8b16"

// kernelFixDoc is where the supported-kernel requirement is documented.
const kernelFixDoc = "docs/install (supported kernels)"

// kernelReleasePath is the procfs file the running kernel's release is read
// from; it is the Result.Path the kernel check reports under.
const kernelReleasePath = "/proc/sys/kernel/osrelease"

// upstreamKernelFloors maps a kernel series to the first upstream stable
// release that carries the fix. A release at or after its series floor
// verifies on its own; a series absent from the map is one upstream never
// shipped the fix in, so it needs distro-package evidence.
var upstreamKernelFloors = map[string]string{
	"5.10": "5.10.272",
	"5.15": "5.15.223",
	"6.1":  "6.1.190",
	"6.6":  "6.6.159",
	"6.12": "6.12.113",
	"6.18": "6.18.57",
	"7.2":  "7.2.11",
}

// mainlineFloor is the first mainline series that carries the fix: every
// release at or after it verifies on its own.
const mainlineFloor = "7.3"

// distroKernelFloor is one recorded backport floor: the first package version
// of a distro series' kernel flavor that carries the fix, with the advisory
// it was recorded from, so updating a floor is a reviewed data change. The
// flavor is the kernel family the advisory covers — Ubuntu's flavors are
// separate source packages with their own versioning (generic, nvidia,
// lowlatency), and Oracle's separates UEK from the RHCK — so a floor never
// speaks for a family its advisory did not cover.
type distroKernelFloor struct {
	distro    string // os-release ID: "ubuntu", "ol"
	series    string // os-release VERSION_ID prefix: "24.04", "10"
	kernel    string // the upstream series the distro kernel builds on: "6.8"
	flavor    string // the kernel flavor the advisory covers: "generic", "nvidia", "el10uek"
	version   string // first package version carrying the backport
	reference string // the advisory the floor was recorded from
}

// distroKernelFloors lists the backport floors for the distros spinifex
// installs on, keyed per kernel series and flavor, because a series can ship
// on more than one distro release (an HWE kernel) and a release can carry
// more than one kernel family. Every entry is the first fixed package
// version the distro's own advisory publishes, verified against that
// advisory when it was recorded; a family the advisory does not fix has no
// entry and fails closed. Debian-family kernels are not listed: their
// package versions carry the upstream release, so the upstream floors
// verify them directly.
var distroKernelFloors = []distroKernelFloor{
	{
		distro: "ubuntu", series: "26.10", kernel: "7.3", flavor: "generic", version: "7.3.0-10.10",
		reference: "Ubuntu security tracker, linux (26.10) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "26.04", kernel: "7.0", flavor: "generic", version: "7.0.0-43.43",
		reference: "Ubuntu security tracker, linux (resolute) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "24.04", kernel: "6.8", flavor: "generic", version: "6.8.0-149.149",
		reference: "Ubuntu security tracker, linux (noble) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "24.04", kernel: "6.8", flavor: "nvidia", version: "6.8.0-1067.70",
		reference: "Ubuntu security tracker, linux-nvidia (noble) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "24.04", kernel: "7.0", flavor: "generic", version: "7.0.0-43.43~24.04.1",
		reference: "Ubuntu security tracker, linux-hwe-7.0 (noble) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "22.04", kernel: "5.15", flavor: "generic", version: "5.15.0-203.213",
		reference: "Ubuntu security tracker, linux (jammy) CVE-2026-99999",
	},
	{
		distro: "ubuntu", series: "22.04", kernel: "6.8", flavor: "generic", version: "6.8.0-149.149~22.04.1",
		reference: "Ubuntu security tracker, linux-hwe-6.8 (jammy) CVE-2026-99999",
	},
	{
		distro: "ol", series: "10", kernel: "6.12", flavor: "kernel-uek", version: "6.12.0-208.112.5",
		reference: "Oracle Linux ELSA-2026-500572, kernel-uek CVE-2026-99999",
	},
}

// Seam variables so tests never read the real /proc, /etc or package
// databases and never exec rpm.
var (
	kernelReleaseAt = func(root string) (string, error) {
		b, err := os.ReadFile(filepath.Join(root, "proc/sys/kernel/osrelease"))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	osReleaseAt = func(root string) (id, versionID string, err error) {
		f, err := os.Open(filepath.Join(root, "etc/os-release"))
		if err != nil {
			// systemd's second location: /usr/lib/os-release carries the same
			// fields on images that ship no /etc copy, so an unreadable /etc
			// path is not yet an unreadable host.
			f, err = os.Open(filepath.Join(root, "usr/lib/os-release"))
			if err != nil {
				return "", "", err
			}
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			key, value, found := strings.Cut(sc.Text(), "=")
			if !found {
				continue
			}
			value = strings.Trim(value, `"`)
			switch key {
			case "ID":
				id = value
			case "VERSION_ID":
				versionID = value
			}
		}
		return id, versionID, sc.Err()
	}
	dpkgVersionAt = func(root, pkg string) (string, error) {
		f, err := os.Open(filepath.Join(root, "var/lib/dpkg/status"))
		if err != nil {
			return "", err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		// One stanza at a time: a removed package keeps its status record
		// and its checksum files, so the version counts only from a stanza
		// whose status says the package's files are in use — installed, or
		// held at an installed state, which is an operator's deliberate pin
		// of a patched build. A residual record from a removed package must
		// not vouch for the build that replaced it.
		current, version, status := "", "", ""
		installedVersion := func() (string, bool) {
			fields := strings.Fields(status)
			if current == pkg && version != "" && len(fields) >= 3 &&
				(fields[0] == "install" || fields[0] == "hold") && fields[2] == "installed" {
				return version, true
			}
			return "", false
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if v, ok := installedVersion(); ok {
					return v, nil
				}
				current, version, status = "", "", ""
				continue
			}
			key, value, found := strings.Cut(line, " ")
			if !found {
				continue
			}
			switch key {
			case "Package:":
				current = value
			case "Version:":
				version = value
			case "Status:":
				status = value
			}
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		if v, ok := installedVersion(); ok {
			return v, nil
		}
		return "", nil
	}
	rpmKernels = func() ([]rpmKernel, error) {
		out, err := exec.Command("rpm", "-qa", "--qf", "%{NAME} %{VERSION}-%{RELEASE}\n", "kernel", "kernel-uek").Output()
		if err != nil && len(out) == 0 {
			// rpm exits non-zero when one of the queried packages is not
			// installed, but still prints the ones that are.
			return nil, err
		}
		var kernels []rpmKernel
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			name, version, found := strings.Cut(line, " ")
			if !found {
				continue
			}
			kernels = append(kernels, rpmKernel{name: name, version: version})
		}
		if len(kernels) == 0 {
			return nil, fmt.Errorf("no installed kernel packages reported")
		}
		return kernels, nil
	}
)

type rpmKernel struct {
	name    string
	version string // VERSION-RELEASE, as `rpm -q` prints it
}

// procVersion reads the running kernel's version line — the identity the
// running build wrote about itself; a var so tests run without /proc.
var procVersion = func() (string, error) {
	b, err := os.ReadFile("/proc/version")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// readBootBinary reads the on-disk boot image; a var so tests can simulate
// the privilege limits of a check run below the image's owner.
var readBootBinary = os.ReadFile

// kernelVersionLine matches the version line embedded in a kernel image.
var kernelVersionLine = regexp.MustCompile(`Linux version [ -~]{10,300}`)

// gzipMagic, zstdMagic and xzMagic are the stream magics a kernel image's
// compressed payload starts with: gzip on arm64 EFI stubs and older x86
// builds, Zstandard on Ubuntu's amd64 builds, XZ on Debian 13's amd64 builds.
var (
	gzipMagic = []byte{0x1f, 0x8b}
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
	xzMagic   = []byte{0xfd, 0x37, 0x7a, 0x58, 0x5a, 0x00}
)

// bootVersionLines extracts every version line a kernel image embeds. The
// shapes vary: an arm64 EFI stub is a gzip stream from byte 0; an x86
// bzImage carries only a short release string uncompressed in its setup
// header and the full banner inside its compressed payload — gzip on some
// builds, Zstandard on Ubuntu's amd64 builds, XZ on Debian 13's amd64
// builds — and an image can carry more than one copy. The scan therefore
// reads the raw bytes and decompresses every gzip, zstd and xz stream in
// the image. A nil return means no readable version line.
func bootVersionLines(b []byte) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(data []byte) {
		for _, m := range kernelVersionLine.FindAll(data, -1) {
			line := strings.TrimSpace(string(m))
			if line != "" && !seen[line] {
				seen[line] = true
				out = append(out, line)
			}
		}
	}
	add(b)
	for _, form := range []struct {
		magic []byte
		kind  int
	}{
		{gzipMagic, gzipForm},
		{zstdMagic, zstdForm},
		{xzMagic, xzForm},
	} {
		for at := 0; ; {
			i := bytes.Index(b[at:], form.magic)
			if i == -1 {
				break
			}
			at += i
			if data := decompressMember(b[at:], form.kind); len(data) > 0 {
				add(data)
			}
			at += len(form.magic)
		}
	}
	return out
}

// The compressed-stream forms a kernel image's payload can take.
const (
	gzipForm = iota
	zstdForm
	xzForm
)

// decompressMember decodes one compressed stream from the start of b and
// returns whatever decoded before the stream ended or the image bytes after
// it confused the reader: a kernel image carries one payload per magic, and
// the bytes following it are not another member of the same kind.
func decompressMember(b []byte, form int) []byte {
	if form == gzipForm {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil
		}
		// One member per match: the default multistream reader treats the
		// image bytes after the embedded member as another member and can
		// error past the decoded banner, discarding it.
		zr.Multistream(false)
		data, err := io.ReadAll(zr)
		if err != nil && len(data) == 0 {
			return nil
		}
		return data
	}
	if form == zstdForm {
		zr, err := zstd.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil
		}
		defer zr.Close()
		data, err := io.ReadAll(zr)
		if err != nil && len(data) == 0 {
			return nil
		}
		return data
	}
	// XZ: Debian 13's amd64 builds compress the payload with it. The reader
	// consumes concatenated members until the trailing image bytes stop it;
	// whatever decoded before that is the banner's home.
	xr, err := xz.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(xr)
	if err != nil && len(data) == 0 {
		return nil
	}
	return data
}

// lockPackageDB takes dpkg's database lock without blocking, so the version
// and checksum reads see one consistent state: a concurrent install, upgrade
// or downgrade fails the check instead of mixing evidence from two states. A
// var so tests run without the host's dpkg lock.
var lockPackageDB = func() (func(), error) {
	f, err := os.OpenFile("/var/lib/dpkg/lock", os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open the dpkg lock (%v)", err)
	}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_RDLCK}); err != nil {
		f.Close()
		return nil, fmt.Errorf("another package operation holds the dpkg lock; re-run when it finishes")
	}
	return func() {
		_ = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_UNLCK})
		_ = f.Close()
	}, nil
}

// errBootBinaryUnreadable marks that the boot binary cannot be read at the
// check's privilege: the booted-build identity needs the capability to read
// a root-only image, so the package version is not verified here. The
// install and deploy gates run with root, where the full identity chain
// applies; a check run at a lower privilege reports what it could verify
// and names the privilege limit.
var errBootBinaryUnreadable = errors.New("the boot binary is root-only, so the booted-build identity could not be verified at this privilege; run the gate as root")

// errNoDpkgPackage marks that the dpkg database has no version for the
// running kernel's package, distinct from an identity failure: the signed
// and unsigned candidates are tried in turn, and only a missing version
// falls through.
var errNoDpkgPackage = errors.New("no package version for the running kernel in the dpkg database")

// errNoPackageRecords marks that the distro's package database has no record
// of the running kernel at all — neither candidate package exists. On a
// distro whose builds are packaged that is a self-built kernel, and its
// release string is the honest evidence: an rc-based build reports -rc in
// its release, so the upstream ladder verifies it where a distro build's
// string cannot be trusted to.
var errNoPackageRecords = errors.New("no package records for the running kernel")

// verifiedDpkgVersion returns the installed package's version for the
// running kernel, with the evidence tied to the booted build under one
// consistent package-database lock: the version, the checksum and the image
// identity are read in one locked state, so a concurrent install, upgrade
// or downgrade fails the check instead of mixing the version of one build
// with the checksum or image of another. The dpkg binary package name is
// ABI-stable, so a security update can change the version under the same
// name the running kernel was installed as — the database then describes
// the newest installed build, not the running one — and a bootloader can
// boot a stale image that shares the release name. The chain has two links:
// the on-disk boot binary is the package's build, its md5 matching the
// package's md5sums; and the booted build is the on-disk build, the version
// line embedded in the binary matching /proc/version's, which the running
// kernel wrote about itself. Anything that cannot be identified fails
// closed: the running kernel, not the newest installed one, is what the
// gate is about.
func verifiedDpkgVersion(root, pkg, rel string) (string, error) {
	// One consistent package-database state for every read.
	unlock, err := lockPackageDB()
	if err != nil {
		return "", err
	}
	defer unlock()

	version, err := dpkgVersionAt(root, pkg)
	if err != nil {
		return "", fmt.Errorf("cannot read the dpkg database (%v)", err)
	}
	if version == "" {
		return "", fmt.Errorf("%w: %s", errNoDpkgPackage, pkg)
	}

	want := ""
	if f, err := os.Open(filepath.Join(root, "var/lib/dpkg/info", pkg+".md5sums")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			sum, path, found := strings.Cut(sc.Text(), "  ")
			if found && path == "boot/vmlinuz-"+rel {
				want = sum
				break
			}
		}
		f.Close()
		if sc.Err() != nil {
			return "", fmt.Errorf("cannot read the installed package's md5sums (%v)", sc.Err())
		}
	} else {
		return "", fmt.Errorf("cannot read the installed package's md5sums (%v)", err)
	}
	if want == "" {
		return "", fmt.Errorf("the installed package records no md5 for the boot binary")
	}
	binPath := filepath.Join(root, "boot/vmlinuz-"+rel)
	b, err := readBootBinary(binPath)
	if err != nil {
		if os.IsPermission(err) {
			return "", errBootBinaryUnreadable
		}
		return "", fmt.Errorf("cannot read the on-disk boot binary (%v)", err)
	}
	// The hash and the build identity come from the same bytes, so an image
	// replaced between two reads cannot split the evidence.
	sum := md5.Sum(b)
	if hex.EncodeToString(sum[:]) != want {
		return "", fmt.Errorf("the on-disk boot binary does not match the installed package")
	}
	running, err := procVersion()
	if err != nil {
		return "", fmt.Errorf("cannot read the running kernel's version line (%v)", err)
	}
	if !buildLineMatches(bootVersionLines(b), running) {
		return "", fmt.Errorf("the booted build is not the installed build (the boot binary embeds no version line matching /proc/version); reboot into the installed build and re-run")
	}
	return version, nil
}

// buildStamp splits a version line at its build stamp: everything from the
// last " #" to the end. The head names the release, compiler and build
// flags; the stamp names the build.
func buildStamp(line string) (head, stamp string, ok bool) {
	i := strings.LastIndex(line, " #")
	if i == -1 {
		return "", "", false
	}
	return line[:i], line[i+1:], true
}

// buildLineMatches reports whether the running version line identifies one
// of the boot binary's embedded copies. The part before the stamp — release,
// compiler, build flags — must be identical, and the embedded stamp must
// carry the running stamp in full: only a trailing package annotation after
// the stamp may differ (Ubuntu's images append the package version). A
// banner that ends before its stamp, or carries a blank where the stamp
// belongs, is not an identity, so a stale image sharing the release,
// compiler and flags still refuses.
func buildLineMatches(embedded []string, running string) bool {
	rhead, rstamp, ok := buildStamp(running)
	if !ok || len(rstamp) < 20 {
		return false
	}
	for _, line := range embedded {
		ehead, estamp, ok := buildStamp(line)
		if !ok {
			continue
		}
		if ehead == rhead && strings.HasPrefix(estamp, rstamp) {
			return true
		}
	}
	return false
}

// CheckKernel verifies the running kernel against the supported-kernel
// floors — the focused check the install commands refuse on and preflight
// reports alongside the host assets.
func CheckKernel() Result {
	return checkHostKernel("/")
}

// checkHostKernel verifies the running kernel carries upstream
// kernelFixCommit, from either the release itself or the distro package
// version, under root (the test seam CheckHostAt resolves paths with).
func checkHostKernel(root string) Result {
	rel, err := kernelReleaseAt(root)
	if err != nil || rel == "" {
		return kernelUnverifiable(fmt.Sprintf("cannot read the running kernel's release (%v)", err))
	}

	id, versionID, osErr := osReleaseAt(root)

	// A host whose OS release cannot be read, or that names no distro, is a
	// kernel the check cannot place: fail closed before the ladder runs,
	// because a distro build below its package floor would otherwise pass on
	// its base release. The ladder is the evidence only for a host whose
	// distro is identified and uncovered by the floor table.
	if osErr != nil {
		return kernelUnverified(rel, fmt.Sprintf("cannot read the OS release (%v)", osErr))
	}
	if id == "" {
		return kernelUnverified(rel, "the OS release names no distro (no ID); the check cannot place this kernel")
	}

	// Debian-family kernels: the package version carries the upstream
	// release, so the upstream floors verify it directly.
	if id == "debian" {
		return checkDebianKernel(root, rel)
	}

	// The upstream ladder is the evidence only where no distro floor table
	// covers the host: a distro build's release string hides its rc ancestry
	// — Ubuntu's 26.10 7.3 builds branch from the 7.3 rc series while their
	// releases read 7.3.0 — so a build below the advisory's first fixed
	// package can pass a mainline-floor check on its base string alone. A
	// distro with a floor table is asked for package evidence instead, and
	// the ladder never accepts one of its builds.
	if !hasFloorTable(id) {
		if ok, series, floor := upstreamCarriesFix(rel); ok {
			return Result{
				Path:   kernelReleasePath,
				Kind:   "host-kernel",
				Status: OK,
				Detail: fmt.Sprintf("upstream %s is at or after the %s-series fix floor %s, carrying upstream %s", rel, series, floor, kernelFixCommit),
			}
		}
		series, ok := upstreamSeries(rel)
		if !ok {
			return kernelUnverified(rel, fmt.Sprintf("kernel release %s names no upstream series", rel))
		}
		return kernelUnverified(rel, noFloorRecorded(id, versionID, series, kernelFlavor(rel)))
	}

	// Distro-package floor table: the floor is matched by distro, release
	// series, kernel series and kernel flavor — the family the floor's
	// advisory covers — and the package version is the evidence the floor is
	// applied to.
	name, version, err := installedKernelPackage(root, rel, id)
	series, ok := upstreamSeries(rel)
	if !ok {
		return kernelUnverified(rel, fmt.Sprintf("kernel release %s names no upstream series", rel))
	}
	family := kernelFlavor(rel)
	switch {
	case id == "ol" && err == nil:
		// On the rpm family the advisory covers a package family, not a
		// uname suffix: the matched kernel-uek or kernel package names the
		// family the floor speaks for.
		family = name
	case id == "ol":
		// The lookup failed, but the release suffix still names the family
		// the rpm database would have matched: UEK unames carry *uek.
		if strings.Contains(family, "uek") {
			family = "kernel-uek"
		} else {
			family = "kernel"
		}
	}
	floor, hasFloor := findDistroFloor(id, versionID, series, family)
	if err != nil {
		if errors.Is(err, errBootBinaryUnreadable) {
			return kernelUnverifiedWarning(rel, err.Error())
		}
		// No package records at all: a self-built kernel on a distro whose
		// builds are packaged. Its release string is the honest evidence —
		// an rc-based build reports -rc in its release and the ladder
		// refuses it — so the upstream ladder verifies what a distro build's
		// string cannot be trusted to. A kernel that keeps its package is
		// still held to the floor: package evidence is the distro build's
		// requirement, and this path is only for the package-less.
		if errors.Is(err, errNoPackageRecords) {
			if ok, ladderSeries, ladderFloor := upstreamCarriesFix(rel); ok {
				return Result{
					Path:   kernelReleasePath,
					Kind:   "host-kernel",
					Status: OK,
					Detail: fmt.Sprintf("upstream %s is at or after the %s-series fix floor %s, carrying upstream %s (no distro package records; verified from the release)", rel, ladderSeries, ladderFloor, kernelFixCommit),
				}
			}
		}
		if !hasFloor {
			// No package db for this distro and no recorded floor: the
			// missing floor is the actionable gap, not the lookup.
			return kernelUnverified(rel, noFloorRecorded(id, versionID, series, family))
		}
		return kernelUnverified(rel, err.Error())
	}
	if !hasFloor {
		return kernelUnverified(rel, noFloorRecorded(id, versionID, series, family))
	}
	if distroVersionAtLeast(id, version, floor.version) {
		return Result{
			Path:   kernelReleasePath,
			Kind:   "host-kernel",
			Status: OK,
			Detail: fmt.Sprintf("%s %s is at or after the %s %s floor %s (%s), carrying upstream %s", name, version, id, family, floor.version, floor.reference, kernelFixCommit),
		}
	}
	return kernelUnverified(rel, fmt.Sprintf("%s %s predates the %s %s floor %s (%s)", name, version, id, family, floor.version, floor.reference))
}

// kernelFlavor returns the kernel family a release was built for: the
// release's last dash-separated field with a trailing arch component
// stripped. Ubuntu flavors are separate source packages with their own
// versioning, and Oracle's UEK is a different kernel family from the RHCK,
// so a floor recorded for one family never speaks for another.
func kernelFlavor(rel string) string {
	i := strings.LastIndexByte(rel, '-')
	flavor := rel[i+1:]
	if j := strings.LastIndexByte(flavor, '.'); j != -1 && isArch(flavor[j+1:]) {
		flavor = flavor[:j]
	}
	return flavor
}

// isArch reports whether a release suffix names a machine architecture.
func isArch(s string) bool {
	switch s {
	case "x86_64", "i686", "aarch64", "arm64", "armv7l", "riscv64", "ppc64le", "ppc64", "s390x":
		return true
	}
	return false
}

// noFloorRecorded is the refusal detail for a kernel family no floor covers:
// either the advisory records no fix for the family — the direction is
// always fail closed — or a fixed build exists that has not been recorded.
func noFloorRecorded(id, versionID, series, family string) string {
	return fmt.Sprintf("no recorded fix floor for %s %s, kernel series %s, flavor %s — the distro's advisory for %s records either no fix for this kernel family or a build that has not been recorded; move to a supported kernel, see %s", id, versionID, series, family, kernelFixCommit, kernelFixDoc)
}

// findDistroFloor returns the recorded floor for a distro release, kernel
// series and flavor, matched by VERSION_ID prefix because a distro series
// can be versioned at a point release ("10.2" under the "10" entry).
func findDistroFloor(id, versionID, series, family string) (distroKernelFloor, bool) {
	for _, floor := range distroKernelFloors {
		if floor.distro == id && strings.HasPrefix(versionID, floor.series) && floor.kernel == series && floor.flavor == family {
			return floor, true
		}
	}
	return distroKernelFloor{}, false
}

// hasFloorTable reports whether a distro's kernels are packaged against the
// recorded floor table. On these distros the package version is the only
// evidence accepted: a distro build's release string hides its rc ancestry —
// a build numbered 7.3.0-9 can branch from the 7.3 rc series while the
// mainline floor reads its base string as past the fix — so the upstream
// ladder never accepts one of their builds, and the ladder verifies only
// where no table covers the distro at all.
func hasFloorTable(id string) bool {
	switch id {
	case "ubuntu", "ol":
		return true
	}
	return false
}

// checkDebianKernel verifies a Debian-family kernel from its package
// version's upstream part. A version that predates every floor, or whose
// series upstream never shipped the fix in, fails: a Debian backport that
// does not bump the upstream version is invisible to this evidence, and the
// refusal names what would make it verifiable.
func checkDebianKernel(root, rel string) Result {
	pkg, err := verifiedDpkgVersion(root, "linux-image-"+rel, rel)
	if err != nil {
		if errors.Is(err, errNoDpkgPackage) {
			// No package records: a self-built kernel on Debian. Its release
			// string is the honest evidence — an rc-based build reports -rc
			// in its release and the ladder refuses it — so the upstream
			// ladder verifies what a distro build's string cannot be
			// trusted to.
			if ok, series, floor := upstreamCarriesFix(rel); ok {
				return Result{
					Path:   kernelReleasePath,
					Kind:   "host-kernel",
					Status: OK,
					Detail: fmt.Sprintf("upstream %s is at or after the %s-series fix floor %s, carrying upstream %s (no distro package records; verified from the release)", rel, series, floor, kernelFixCommit),
				}
			}
			return kernelUnverified(rel, fmt.Sprintf("no package version for the running kernel %s in the dpkg database", rel))
		}
		if errors.Is(err, errBootBinaryUnreadable) {
			return kernelUnverifiedWarning(rel, err.Error())
		}
		return kernelUnverified(rel, err.Error())
	}
	upstream, ok := upstreamPart(pkg)
	if !ok {
		if strings.Contains(pkg, "~") {
			return kernelUnverified(rel, fmt.Sprintf("package version %s is a prerelease; the fix floors are final releases", pkg))
		}
		return kernelUnverified(rel, fmt.Sprintf("package version %s carries no upstream release", pkg))
	}
	if ok, series, floor := upstreamCarriesFix(upstream); ok {
		return Result{
			Path:   kernelReleasePath,
			Kind:   "host-kernel",
			Status: OK,
			Detail: fmt.Sprintf("package version %s carries upstream %s, at or after the %s-series fix floor %s, carrying upstream %s", pkg, upstream, series, floor, kernelFixCommit),
		}
	}
	return kernelUnverified(rel, fmt.Sprintf("package version %s predates every release known to carry the fix", pkg))
}

// installedKernelPackage looks up the package version of the running kernel:
// the dpkg status database on Debian-family hosts, the rpm database on the
// rpm family. The package name comes back with the version so the detail
// names the exact package the verdict was made from.
func installedKernelPackage(root, rel, id string) (name, version string, err error) {
	switch id {
	case "ubuntu":
		for _, candidate := range []string{"linux-image-" + rel, "linux-image-unsigned-" + rel} {
			v, err := verifiedDpkgVersion(root, candidate, rel)
			if errors.Is(err, errNoDpkgPackage) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			return candidate, v, nil
		}
		return "", "", fmt.Errorf("%w: no package for the running kernel %s in the dpkg database", errNoPackageRecords, rel)
	case "ol":
		// The rpm identity is build-accurate without further checks: a
		// kernel's uname carries the package's VERSION-RELEASE, and every
		// installed build coexists under its own, so the prefix match ties
		// the evidence to the booted build or fails closed.
		kernels, err := rpmKernels()
		if err != nil {
			return "", "", fmt.Errorf("cannot read the rpm database (%v)", err)
		}
		for _, k := range kernels {
			if (k.name == "kernel-uek" || k.name == "kernel") &&
				(strings.HasPrefix(rel, k.version+".") || strings.HasPrefix(rel, k.version+"-") || rel == k.version) {
				return k.name, k.version, nil
			}
		}
		return "", "", fmt.Errorf("%w: no installed rpm kernel matches the running kernel %s", errNoPackageRecords, rel)
	default:
		return "", "", fmt.Errorf("no package evidence for distro %q", id)
	}
}

// upstreamCarriesFix reports whether a kernel release verifies on its own:
// its series has a fix floor and the release is at or after it, or the
// release is mainline at or after the first fixed mainline series. The
// second return names the series the verdict came from and the third the
// floor, for the OK detail.
func upstreamCarriesFix(rel string) (ok bool, series, floor string) {
	// A release candidate is below its final release whatever its numbers
	// say: 7.3.0-rc1 does not carry a fix that landed in 7.3.0. A prerelease
	// fails the upstream ladder and looks for distro evidence like any other
	// kernel the floors do not cover.
	if strings.Contains(rel, "-rc") {
		return false, "", ""
	}
	base, found := upstreamTriple(rel)
	if !found {
		return false, "", ""
	}
	major, minor := base[0], base[1]
	s := strconv.Itoa(major) + "." + strconv.Itoa(minor)
	if f, recorded := upstreamKernelFloors[s]; recorded {
		floorTriple, _ := upstreamTriple(f)
		if tripleAtLeast(base, floorTriple) {
			return true, s, f
		}
		return false, s, f
	}
	if tripleAtLeast(base, mustUpstreamTriple(mainlineFloor)) {
		return true, s, mainlineFloor
	}
	return false, s, ""
}

// mustUpstreamTriple parses a version this package itself wrote; a malformed
// constant is a build-time bug, not a host condition.
func mustUpstreamTriple(v string) [3]int {
	t, ok := upstreamTriple(v)
	if !ok {
		panic("malformed built-in version " + v)
	}
	return t
}

// upstreamTriple parses the leading X.Y.Z of a kernel release or version:
// "6.12.0-100.12.1.el10uek" and "6.1.0-18-amd64" both give 6.12.0 and 6.1.0;
// a missing patch level is zero. A component counts only when a dot
// separates it — the third number in "6.12-113-custom" follows a dash, so it
// is a local suffix and the upstream version is 6.12.0 — and each component
// ends at its first non-digit. found is false when the release does not
// start with a numeric version.
func upstreamTriple(rel string) ([3]int, bool) {
	var out [3]int
	for i := 0; i < 3; i++ {
		if i > 0 {
			if rel == "" || rel[0] != '.' {
				return out, true
			}
			rel = rel[1:]
		}
		end := len(rel)
		if dot := strings.IndexByte(rel, '.'); dot != -1 {
			end = dot
		}
		for j := 0; j < end; j++ {
			if rel[j] < '0' || rel[j] > '9' {
				end = j
				break
			}
		}
		n, err := strconv.Atoi(rel[:end])
		if err != nil {
			return out, false
		}
		out[i] = n
		rel = rel[end:]
	}
	return out, true
}

// tripleAtLeast reports whether a release triple is at or after a floor.
func tripleAtLeast(release, floor [3]int) bool {
	for i := 0; i < 3; i++ {
		if release[i] != floor[i] {
			return release[i] > floor[i]
		}
	}
	return true
}

// upstreamSeries returns the X.Y of a kernel release's upstream version:
// the series a distro floor is recorded against.
func upstreamSeries(rel string) (string, bool) {
	triple, ok := upstreamTriple(rel)
	if !ok {
		return "", false
	}
	return strconv.Itoa(triple[0]) + "." + strconv.Itoa(triple[1]), true
}

// upstreamPart returns the upstream release a Debian package version was
// built from: "6.12.113-1" is upstream 6.12.113, "1.2~bpo1" carries none. A
// prerelease — Debian marks one with '~', which orders below the final — is
// not an upstream release and carries no floor: "7.3~rc1-1" is below 7.3,
// whatever its numbers say.
func upstreamPart(version string) (string, bool) {
	if cut, _, found := strings.Cut(version, "-"); found {
		version = cut
	}
	if strings.Contains(version, "~") {
		return "", false
	}
	if _, err := strconv.Atoi(version[:1]); err != nil {
		return "", false
	}
	return version, true
}

// kernelUnverified is the Failed result for a kernel the evidence cannot
// vouch for, naming the requirement and the docs in every detail.
func kernelUnverified(rel, why string) Result {
	return Result{
		Path:   kernelReleasePath,
		Kind:   "host-kernel",
		Status: Failed,
		Detail: fmt.Sprintf("kernel %s: %s; spinifex requires a host kernel carrying upstream %s (SEC-021) — update and reboot into a supported kernel, see %s", rel, why, kernelFixCommit, kernelFixDoc),
	}
}

// kernelUnverifiedWarning is the Warning result for a kernel the check could
// not verify at its own privilege: the install and deploy gates run with
// root, where the full identity chain applies, and a check run below that
// reports what it verified and names the privilege limit instead of
// reporting a failure that has not been established.
func kernelUnverifiedWarning(rel, why string) Result {
	return Result{
		Path:   kernelReleasePath,
		Kind:   "host-kernel",
		Status: Warning,
		Detail: fmt.Sprintf("kernel %s: %s — the install and deploy gates verify it with root; run 'sudo spx admin preflight' to re-verify", rel, why),
	}
}

// kernelUnverifiable is the Failed result for a host whose kernel release
// cannot be read at all.
func kernelUnverifiable(why string) Result {
	return Result{
		Path:   kernelReleasePath,
		Kind:   "host-kernel",
		Status: Failed,
		Detail: fmt.Sprintf("%s; spinifex requires a host kernel carrying upstream %s (SEC-021) — see %s", why, kernelFixCommit, kernelFixDoc),
	}
}

// distroVersionAtLeast compares two package versions in the distro's own
// ordering: dpkg's for Debian-family, rpm's for the rpm family.
func distroVersionAtLeast(id, have, floor string) bool {
	if id == "ol" {
		return rpmVersionCompare(have, floor) >= 0
	}
	return dpkgVersionCompare(have, floor) >= 0
}

// dpkgVersionCompare orders two Debian package versions: alternating
// non-digit and digit parts, with '~' sorting before everything, including
// the end of a part, and the end of a part before any letter.
func dpkgVersionCompare(a, b string) int {
	for a != "" || b != "" {
		var na, nb, da, db string
		na, a = takeNonDigit(a)
		nb, b = takeNonDigit(b)
		if c := compareLexicalTilde(na, nb); c != 0 {
			return c
		}
		da, a = takeDigit(a)
		db, b = takeDigit(b)
		if c := compareNumeric(da, db); c != 0 {
			return c
		}
	}
	return 0
}

func takeNonDigit(v string) (head, rest string) {
	i := 0
	for i < len(v) && (v[i] < '0' || v[i] > '9') {
		i++
	}
	return v[:i], v[i:]
}

func takeDigit(v string) (head, rest string) {
	i := 0
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	return v[:i], v[i:]
}

// compareLexicalTilde orders two non-digit parts by dpkg's rule: '~' sorts
// before everything, the end of the part before anything but '~', letters
// sort before non-letters, and same-class characters compare by ASCII — so
// "6.8.0+52.53" orders below "6.8.0-52.53", as dpkg orders it.
func compareLexicalTilde(a, b string) int {
	rank := func(c byte) int {
		switch {
		case c == '~':
			return 0
		case c == 0:
			return 1
		case isAlphaByte(c):
			return 2
		default:
			return 3
		}
	}
	for i := 0; i < len(a) || i < len(b); i++ {
		var ca, cb byte
		if i < len(a) {
			ca = a[i]
		}
		if i < len(b) {
			cb = b[i]
		}
		if ca == cb {
			if ca == 0 {
				return 0
			}
			continue
		}
		ra, rb := rank(ca), rank(cb)
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if ca < cb {
			return -1
		}
		return 1
	}
	return 0
}

// compareNumeric orders two digit runs numerically, ignoring leading zeros.
func compareNumeric(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// rpmVersionCompare orders two RPM versions by rpmvercmp's rules: the
// strings are walked segment by segment — each segment a maximal run of
// digits (compared numerically) or of letters (compared lexically), with
// digits beating letters — separators are skipped, and '~' sorts below
// everything, including the end of the version, so a prerelease of the
// floor build ("...1~rc1") orders below the floor. The version with
// segments remaining wins when the shared prefix is equal.
func rpmVersionCompare(a, b string) int {
	for a != "" || b != "" {
		a = skipRpmSeparators(a)
		b = skipRpmSeparators(b)
		// A '~' sorts below everything: a prerelease is below the final
		// release and below a version that has run out of segments.
		if strings.HasPrefix(a, "~") || strings.HasPrefix(b, "~") {
			if !strings.HasPrefix(a, "~") {
				return 1
			}
			if !strings.HasPrefix(b, "~") {
				return -1
			}
			a, b = a[1:], b[1:]
			continue
		}
		if a == "" || b == "" {
			if a == "" && b == "" {
				return 0
			}
			if a == "" {
				return -1
			}
			return 1
		}
		if isDigitByte(a[0]) != isDigitByte(b[0]) {
			// A numeric segment beats an alphabetic one.
			if isDigitByte(a[0]) {
				return 1
			}
			return -1
		}
		if isDigitByte(a[0]) {
			da, ra := takeDigits(a)
			db, rb := takeDigits(b)
			ca, cb := strings.TrimLeft(da, "0"), strings.TrimLeft(db, "0")
			if len(ca) != len(cb) {
				if len(ca) < len(cb) {
					return -1
				}
				return 1
			}
			if c := strings.Compare(ca, cb); c != 0 {
				return c
			}
			a, b = ra, rb
		} else {
			la, ra := takeAlphas(a)
			lb, rb := takeAlphas(b)
			if c := strings.Compare(la, lb); c != 0 {
				return c
			}
			a, b = ra, rb
		}
	}
	return 0
}

// skipRpmSeparators drops the characters rpmvercmp ignores between segments:
// everything non-alphanumeric except '~', which is a version marker.
func skipRpmSeparators(v string) string {
	for v != "" && !isDigitByte(v[0]) && !isAlphaByte(v[0]) && v[0] != '~' {
		v = v[1:]
	}
	return v
}

// takeDigits and takeAlphas split a maximal segment of their class.
func takeDigits(v string) (head, rest string) {
	i := 0
	for i < len(v) && isDigitByte(v[i]) {
		i++
	}
	return v[:i], v[i:]
}

func takeAlphas(v string) (head, rest string) {
	i := 0
	for i < len(v) && isAlphaByte(v[i]) {
		i++
	}
	return v[:i], v[i:]
}

func isDigitByte(c byte) bool { return c >= '0' && c <= '9' }
func isAlphaByte(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
