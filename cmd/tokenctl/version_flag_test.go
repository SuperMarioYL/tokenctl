package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestVersionFlag is the m4 release-hardening regression: `tokenctl --version`
// prints the bare release tag (`tokenctl v0.17.0`) so release-pinning scripts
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
		want := "tokenctl v0.17.0\n"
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
		if !strings.HasPrefix(got, "tokenctl v0.17.0") {
			t.Fatalf("version subcommand output = %q, want prefix %q", got, "tokenctl v0.17.0")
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
	if Version != "v0.17.0" {
		t.Fatalf("main.Version = %q, want %q (bump in lock-step with VERSION)", Version, "v0.17.0")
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
