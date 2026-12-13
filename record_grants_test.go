// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

// fakeEshu is a stand-in eshu binary that records each invocation's
// arguments, one invocation per line, so a test can read back what
// record-grants.sh asked core to grant.
const fakeEshu = "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"$RECORD_FILE\"\n"

// runRecordGrants runs scripts/record-grants.sh with a fake eshu binary and
// returns the recorded invocations, the combined output, and the run error.
func runRecordGrants(t *testing.T, env []string, args ...string) ([]string, string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is required to run scripts/record-grants.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("scripts", "record-grants.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	eshu := filepath.Join(dir, "eshu")
	if err := os.WriteFile(eshu, []byte(fakeEshu), 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "calls")
	cmd := exec.Command(bash, append([]string{script}, args...)...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"ESHU=" + eshu,
		"RECORD_FILE=" + record,
	}, env...)
	out, runErr := cmd.CombinedOutput()
	raw, err := os.ReadFile(record)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls, string(out), runErr
}

// flagValue returns the value that follows flag in a recorded invocation.
func flagValue(t *testing.T, call, flag string) string {
	t.Helper()
	fields := strings.Fields(call)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == flag {
			return fields[i+1]
		}
	}
	t.Fatalf("invocation %q has no %s", call, flag)
	return ""
}

// TestRecordGrantsDefaultsMatchTheManifest proves the grant script, run with
// no arguments, records exactly one grant per declared kind, bound to the
// manifest's producer id, version, collector-kind scope, and schema version.
// A manifest version bump that leaves the script default behind fails here.
func TestRecordGrantsDefaultsMatchTheManifest(t *testing.T) {
	t.Parallel()

	manifest := loadManifest(t)
	calls, out, err := runRecordGrants(t, []string{"COMPONENT_HOME=" + t.TempDir()})
	if err != nil {
		t.Fatalf("record-grants.sh: %v\n%s", err, out)
	}
	var gotKinds, wantKinds []string
	for _, family := range manifest.Spec.EmittedFacts {
		wantKinds = append(wantKinds, family.Kind)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "component grant "+manifest.Metadata.ID+" ") {
			t.Fatalf("invocation %q does not grant producer %s", call, manifest.Metadata.ID)
		}
		if got := flagValue(t, call, "--version"); got != manifest.Metadata.Version {
			t.Fatalf("default --version = %q, want manifest metadata.version %q", got, manifest.Metadata.Version)
		}
		if got := flagValue(t, call, "--scope"); got != manifest.Spec.CollectorKinds[0] {
			t.Fatalf("--scope = %q, want collector kind %q", got, manifest.Spec.CollectorKinds[0])
		}
		kind := flagValue(t, call, "--kind")
		for _, family := range manifest.Spec.EmittedFacts {
			if family.Kind == kind && !slices.Contains(family.SchemaVersions, flagValue(t, call, "--schema-version")) {
				t.Fatalf("kind %s granted schema %q, declared %v", kind, flagValue(t, call, "--schema-version"), family.SchemaVersions)
			}
		}
		gotKinds = append(gotKinds, kind)
	}
	sort.Strings(gotKinds)
	sort.Strings(wantKinds)
	if !reflect.DeepEqual(gotKinds, wantKinds) {
		t.Fatalf("granted kinds = %v, want manifest kinds %v", gotKinds, wantKinds)
	}
}

// TestRecordGrantsHonorsExplicitVersionAndRequiresHome proves an explicit
// version argument overrides the default, and that a missing COMPONENT_HOME
// fails before any grant is recorded.
func TestRecordGrantsHonorsExplicitVersionAndRequiresHome(t *testing.T) {
	t.Parallel()

	calls, out, err := runRecordGrants(t, []string{"COMPONENT_HOME=" + t.TempDir()}, "9.9.9", "1h")
	if err != nil {
		t.Fatalf("record-grants.sh 9.9.9 1h: %v\n%s", err, out)
	}
	if len(calls) == 0 {
		t.Fatal("record-grants.sh 9.9.9 1h recorded no grants")
	}
	for _, call := range calls {
		if got := flagValue(t, call, "--version"); got != "9.9.9" {
			t.Fatalf("--version = %q, want explicit 9.9.9", got)
		}
		if got := flagValue(t, call, "--expires-in"); got != "1h" {
			t.Fatalf("--expires-in = %q, want explicit 1h", got)
		}
	}

	calls, out, err = runRecordGrants(t, nil)
	if err == nil {
		t.Fatalf("record-grants.sh without COMPONENT_HOME succeeded:\n%s", out)
	}
	if len(calls) != 0 {
		t.Fatalf("record-grants.sh without COMPONENT_HOME recorded %d grants", len(calls))
	}
	if !strings.Contains(out, "COMPONENT_HOME is not set") {
		t.Fatalf("missing-home output = %q, want the COMPONENT_HOME error", out)
	}
}
