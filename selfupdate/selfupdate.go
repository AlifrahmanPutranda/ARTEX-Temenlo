// Package selfupdate implements the in-app one-click update: fetch a new
// binary from GitHub Releases, verify it, stage it, and swap it in atomically
// on the next start.
//
// Division of labour (see start.sh / start.bat):
//
//	start script = dumb supervisor loop; it only relaunches the process based on the exit code
//	this package = all the error-prone logic (download / SHA256 / smoke test / swap / rollback)
//
// The swap lives in Go rather than in the scripts because verifying checksums
// and smoke-testing on both sh and bat would mean two implementations of the
// part that must never go wrong. Installing a binary that cannot start would
// make the supervisor faithfully relaunch it forever, leaving the operator to
// recover by hand on the host.
//
// A complete upgrade takes three process starts:
//
//  1. Old server receives /api/update/apply -> download + verify -> stage artex.new -> exit 75
//  2. Script relaunches the old binary -> Bootstrap finds artex.new -> verify + smoke test -> swap -> exit 75
//  3. Script relaunches the new binary -> Bootstrap records an attempt -> marker cleared once startup succeeds
//
// Any failure falls back to the old version: if step 2 fails verification the
// staged file is discarded and the old version keeps running; if step 3 never
// reaches the settle point three times in a row (the new build keeps dying),
// artex.old is swapped back automatically.
package selfupdate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ExitRestart is the "ask the supervisor to relaunch me" exit code
// (EX_TEMPFAIL). The start script relaunches immediately without counting it
// as a crash. Zero means the user stopped normally (the script exits its loop);
// anything else is treated as a crash.
const ExitRestart = 75

// maxAttempts is how many startup attempts a freshly swapped binary gets. Each
// start of the new version increments the counter; surviving settleDelay
// clears the marker. maxAttempts consecutive failures roll back automatically.
const maxAttempts = 3

// Paths holds every file involved in an upgrade, all under the directory of
// the executable itself. Deliberately not CWD: when running as a service the
// working directory may be / or anywhere else, and staging files there would
// break the swap.
type Paths struct {
	Dir     string // directory of the executable
	Current string // currently running binary     artex      / artex.exe
	New     string // staged new version            artex.new  / artex.new.exe
	Sum     string // sha256 of the new version (hex) artex.new.sha256 / artex.new.exe.sha256
	Old     string // previous version backup       artex.old  / artex.old.exe
	Marker  string // upgrade state marker          artex.upgrade.json
}

// ResolvePaths derives all upgrade paths from the current executable.
//
// On Windows .new/.old must keep the .exe suffix, otherwise the smoke test and
// the post-swap execution both fail, so the extension is split off first and
// reassembled symmetrically.
func ResolvePaths() (Paths, error) {
	exe, err := os.Executable()
	if err != nil {
		return Paths{}, fmt.Errorf("locate executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	name := filepath.Base(exe)
	ext := filepath.Ext(name) // ".exe" on Windows, usually empty on Unix
	stem := strings.TrimSuffix(name, ext)

	join := func(suffix string) string { return filepath.Join(dir, stem+suffix+ext) }
	return Paths{
		Dir:     dir,
		Current: exe,
		New:     join(".new"),
		Sum:     join(".new") + ".sha256",
		Old:     join(".old"),
		Marker:  filepath.Join(dir, stem+".upgrade.json"),
	}, nil
}

// marker records the progress of one swap so a new version that cannot start
// can trigger an automatic rollback.
type marker struct {
	From     string `json:"from"`     // version before the upgrade
	To       string `json:"to"`       // target version
	Attempts int    `json:"attempts"` // startup attempts since the swap
	StagedAt int64  `json:"staged_at"`
}

func readMarker(path string) (marker, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return marker{}, false
	}
	var m marker
	if json.Unmarshal(b, &m) != nil {
		return marker{}, false
	}
	return m, true
}

func writeMarker(path string, m marker) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// cleanStaged removes staged files. The swap, failed verification and operator
// cancellation all go through it so a leftover artex.new is never retried on
// the next start.
func cleanStaged(p Paths) {
	_ = os.Remove(p.New)
	_ = os.Remove(p.Sum)
}

// CompareVersions compares two version strings and returns -1/0/1
// (a<b / a==b / a>b). ok=false means at least one side is not a comparable
// version (for example a local "dev" build or a git-describe version such as
// "0.3.7-2-gabc1234-dirty"); callers must disable one-click updates then, or a
// development build would be "upgraded" to a release and lose local changes.
func CompareVersions(a, b string) (int, bool) {
	av, aok := parseVersion(a)
	bv, bok := parseVersion(b)
	if !aok || !bok {
		return 0, false
	}
	for i := range 3 {
		if av[i] != bv[i] {
			if av[i] < bv[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// parseVersion parses "v0.3.7" / "0.3.7" into [3]int.
//
// Only a plain three-part version is accepted: non-tag builds use git describe
// output such as "0.3.7-2-gabc1234", which must be judged incomparable instead
// of being read as 0.3.7, or a development build would be mistaken for an
// up-to-date release or overwritten by one.
func parseVersion(s string) ([3]int, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return [3]int{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// InDocker reports whether the process runs inside a container. Under Docker
// the swap writes to the container's writable layer, so recreating the
// container (`docker compose up -d`) reverts to the version baked into the
// image. That is expected (the operator is pulling a new image then), but the
// frontend should say so clearly.
func InDocker() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	b, err := os.ReadFile("/proc/1/cgroup")
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, "docker") || strings.Contains(s, "containerd")
}
