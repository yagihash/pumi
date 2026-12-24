package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testConfig = `{
  "github_app": {"client_id": "Iv1", "installation_id": 1, "private_key_credential": "github-app-key"},
  "incus": {"instance": "pumi-runner"},
  "max_runners": 2,
  "state_dir": "/var/lib/pumi",
  "targets": [{"repository": "yagihash/pumi", "scale_set": "tuna-test", "max_runners": 2}]
}`

func writeConfig(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRun(t *testing.T) {
	cfg := writeConfig(t)
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(strings.Replace(testConfig, `"max_runners": 2,`, `"max_runners": 0,`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir()) // holds no key: a run that gets past the guards fails reading it
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "check", args: []string{"-config", cfg, "-check"}, wantCode: 0, wantStdout: "configuration OK"},
		{name: "check: bad config", args: []string{"-config", bad, "-check"}, wantCode: exitConfig, wantStderr: "max_runners"},
		// The unit does not start pumi again after this status, and it must after a panic (status 2 of the Go runtime).
		{name: "bad config", args: []string{"-config", bad}, wantCode: exitConfig, wantStderr: "configuration"},
		{name: "no config", args: []string{"-config", filepath.Join(t.TempDir(), "none.json")}, wantCode: exitConfig, wantStderr: "configuration"},
		{name: "version", args: []string{"-version"}, wantCode: 0, wantStdout: "dev"},
		{name: "unknown command", args: []string{"-config", cfg, "delete"}, wantCode: 2, wantStderr: "unknown command"},
		{name: "delete: no repository", args: []string{"delete-scale-set", "-config", cfg, "-scale-set", "tuna-test"}, wantCode: 2, wantStderr: "-repository must be owner/name"},
		{name: "delete: no scale set", args: []string{"delete-scale-set", "-config", cfg, "-repository", "yagihash/rivus"}, wantCode: 2, wantStderr: "-scale-set must be"},
		{name: "delete: bad config", args: []string{"delete-scale-set", "-config", filepath.Join(t.TempDir(), "none.json"), "-repository", "yagihash/rivus", "-scale-set", "tuna-test"}, wantCode: exitConfig, wantStderr: "configuration"},
		{name: "delete: target", args: []string{"delete-scale-set", "-config", cfg, "-repository", "yagihash/pumi", "-scale-set", "tuna-test", "-force"}, wantCode: 2, wantStderr: "target in the configuration"},
		{name: "delete: extra argument", args: []string{"delete-scale-set", "-config", cfg, "-repository", "yagihash/rivus", "-scale-set", "tuna-test", "now"}, wantCode: 2, wantStderr: "unexpected arguments"},
		{name: "delete: unknown flag", args: []string{"delete-scale-set", "-check"}, wantCode: 2, wantStderr: "flag provided but not defined"},
		{name: "delete: reads the key after the guards", args: []string{"delete-scale-set", "-config", cfg, "-repository", "yagihash/rivus", "-scale-set", "tuna-test"}, wantCode: 1, wantStderr: "read the App's private key"},
	}
	if exitConfig != 78 {
		t.Errorf("exitConfig = %d, want the 78 of RestartPreventExitStatus= in deploy/pumi.service", exitConfig)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Fatalf("run() = %d, want %d; stderr: %s", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}
