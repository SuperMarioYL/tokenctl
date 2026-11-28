package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestVersionFlag is the m4 release-hardening regression: `tokenctl --version`
// prints the bare release tag (`tokenctl v0.18.0`) so release-pinning scripts
// can grep a single line, and the `tokenctl version` subcommand surfaces the
// same tag with the richer commit / OS / toolchain detail. Both must agree on
// the tag.
func TestVersionFlag(t *testing.T) {
	t.Run("--version flag", func(t *testing.T) {
		root := newRootCmd()
		var out, errOut bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetArgs([]string{"--version"})

		if err := root.Execute(); err != nil {
			t.Fatalf("Execute(--version): %v", err)
		}
		got := out.String()
		want := "tokenctl v0.18.0\n"
		if got != want {
			t.Fatalf("--version output = %q, want %q (also stderr=%q)", got, want, errOut.String())
		}
	})

	t.Run("version subcommand", func(t *testing.T) {
		root := newRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"version"})

		if err := root.Execute(); err != nil {
			t.Fatalf("Execute(version): %v", err)
		}
		got := out.String()
		if !strings.HasPrefix(got, "tokenctl v0.18.0") {
			t.Fatalf("version subcommand output = %q, want prefix %q", got, "tokenctl v0.18.0")
		}
		// The subcommand carries the toolchain detail the bare --version flag omits.
		if !strings.Contains(got, "commit") {
			t.Fatalf("version subcommand output = %q, want it to carry commit/OS/toolchain detail", got)
		}
	})
}

// TestVersionConstantPinsReleaseTag guards the shipped release tag the VERSION
// file and publish step depend on. Bumping it without a release is a release-
// engineering error this test catches at CI time.
func TestVersionConstantPinsReleaseTag(t *testing.T) {
	if Version != "v0.18.0" {
		t.Fatalf("main.Version = %q, want %q (bump in lock-step with VERSION)", Version, "v0.18.0")
	}
}

// TestVersionLockstepAcrossReleaseSurfaces is the regression for
// fix-version-lockstep-guard-covers-readmes. The provenance guard used to pin
// main.Version alone, so the v0.16.0 bump (commit c0c400f, whose message claims
// a full "release provenance to v0.16.0 (VERSION, main.go var, lockstep test,
// CHANGELOG, site.json)") shipped with README.md and README.en.md still
// advertising v0.15.0 — nothing in the repo read the VERSION file, either
// README, or web/site.json, so no test could notice. Every surface that quotes
// the release tag must now agree with main.Version, so a partial bump fails CI
// instead of shipping a version-mismatched public README.
//
// The site's presentation badge string (web/site.json "tag") is deliberately
// NOT asserted: its wording is owned by the site generator, so pinning it here
// would fail the build on a copy change rather than on version drift.
func TestVersionLockstepAcrossReleaseSurfaces(t *testing.T) {
	root := filepath.Join("..", "..")

	if got := readTrimmed(t, filepath.Join(root, "VERSION")); got != Version {
		t.Errorf("VERSION = %q, want %q (main.Version)", got, Version)
	}

	for _, name := range []string{"README.md", "README.en.md"} {
		line := releaseBadgeLine(t, filepath.Join(root, name))
		if !strings.HasPrefix(line, "`"+Version+"`") {
			t.Errorf("%s release badge = %q, want it to start with %q", name, line, "`"+Version+"`")
		}
	}

	var site struct {
		Meta struct {
			ContentVersion string `json:"content_version"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(readTrimmed(t, filepath.Join(root, "web", "site.json"))), &site); err != nil {
		t.Fatalf("parse web/site.json: %v", err)
	}
	if want := strings.TrimPrefix(Version, "v"); site.Meta.ContentVersion != want {
		t.Errorf("web/site.json meta.content_version = %q, want %q (the bare form, without the leading \"v\")", site.Meta.ContentVersion, want)
	}

	// docs/demo-results.json is the provenance record the product site quotes as
	// its "actual demo output" (web/site.json meta.demo_source), and it was the
	// one release surface this guard did not read: it still said 0.15.0 through
	// the v0.16.0 and v0.17.0 bumps
	// (fix_demo_provenance_version_and_hash_unlocked).
	demo := readDemoProvenance(t, root)
	if want := strings.TrimPrefix(Version, "v"); demo.Version != want {
		t.Errorf("docs/demo-results.json version = %q, want %q (the bare release tag)", demo.Version, want)
	}
	// Every recorded input must still be the file it names at the hash it records,
	// so the output attributed to this release provably came from this source.
	for i, in := range demo.Inputs {
		got := sha256File(t, filepath.Join(root, in.Path))
		if got != in.SHA256 {
			t.Errorf("docs/demo-results.json inputs[%d].sha256 = %q, but %s hashes to %q — re-record the demo or refresh the provenance hash",
				i, in.SHA256, in.Path, got)
		}
	}
}

// demoProvenance is the shape of docs/demo-results.json used by the release
// guard and by TestDemoProvenanceMatchesRecordedOutput.
type demoProvenance struct {
	Version string `json:"version"`
	Inputs  []struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	} `json:"inputs"`
	Steps []struct {
		Command  string `json:"command"`
		Output   string `json:"output"`
		ExitCode int    `json:"exit_code"`
	} `json:"steps"`
}

func readDemoProvenance(t *testing.T, root string) demoProvenance {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "docs", "demo-results.json"))
	if err != nil {
		t.Fatalf("read docs/demo-results.json: %v", err)
	}
	var demo demoProvenance
	if err := json.Unmarshal(raw, &demo); err != nil {
		t.Fatalf("parse docs/demo-results.json: %v", err)
	}
	return demo
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestDemoProvenanceMatchesRecordedOutput replays the recorded demo command and
// compares stdout to the recorded output byte for byte. The README and the
// product site present docs/demo-results.json as actual run output, so the
// recorded bytes must be reproducible from the recorded source — otherwise the
// provenance record is a claim rather than evidence
// (fix_demo_provenance_version_and_hash_unlocked).
func TestDemoProvenanceMatchesRecordedOutput(t *testing.T) {
	root := filepath.Join("..", "..")
	demo := readDemoProvenance(t, root)
	if len(demo.Steps) == 0 {
		t.Fatal("docs/demo-results.json records no steps")
	}

	for i, step := range demo.Steps {
		// The recorded command is `go run <package>`; split it so the package path
		// is an argument rather than a shell string.
		fields := strings.Fields(step.Command)
		if len(fields) != 3 || fields[0] != "go" || fields[1] != "run" {
			t.Fatalf("steps[%d].command = %q, want the `go run <pkg>` form this test can replay with args", i, step.Command)
		}
		cmd := exec.Command(fields[0], fields[1], fields[2])
		cmd.Dir = root
		cmd.Env = os.Environ()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("replay %q: %v (stderr: %s)", step.Command, err, stderr.String())
		}
		if stdout.String() != step.Output {
			t.Errorf("replay %q output differs from the recorded output:\n got: %q\nwant: %q",
				step.Command, stdout.String(), step.Output)
		}
	}
}

func readTrimmed(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.TrimSpace(string(b))
}

// releaseBadgeLine returns the README line that quotes the release tag — the
// "`vX.Y.Z` · `Go <version>` · [Apache-2.0]" badge under the hero image. The
// `Go ` marker is what identifies it without hardcoding the tag we are checking.
func releaseBadgeLine(t *testing.T, path string) string {
	t.Helper()
	for _, line := range strings.Split(readTrimmed(t, path), "\n") {
		if strings.Contains(line, "`Go ") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("%s: no release-tag badge line found (expected a line containing `Go <version>`)", path)
	return ""
}

// Compile-time guard that newRootCmd satisfies the cobra.Command contract so a
// future signature change to the builder surfaces here, not at runtime.
var _ = func() *cobra.Command { return newRootCmd() }
