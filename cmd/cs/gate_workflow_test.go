package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/proofcache"
	"github.com/MTG-Thomas/codex-swarm/internal/repohints"
)

// Use the repository's hints and ignore rules with a small Go module so the
// configured "go test ./..." runs for real without recursively running this test.
func TestIssueReportWithConfiguredBuildOutputs(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	repo := initCLITestRepo(t)
	write := func(path string, data []byte) {
		t.Helper()
		path = filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"codex-swarm.hints.json", ".gitignore"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		write(name, data)
	}
	write("go.mod", []byte("module example.test/fixture\n\ngo 1.26.9\n"))
	for _, name := range []string{"cs", "csd"} {
		write("cmd/"+name+"/main.go", []byte("package main\nfunc main() {}\n"))
	}
	write("cmd/cs/main_test.go", []byte("package main\nimport \"testing\"\nfunc TestMainCommand(t *testing.T) { main() }\n"))
	runCLITestGit(t, repo, "add", ".")
	runCLITestGit(t, repo, "commit", "-m", "configure four gates")
	gh := installFakeGH(t, fakeGHState{})
	state := filepath.Join(t.TempDir(), "state.db")
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	issue := "owner/repo#42"
	saveIssueReportWorker(t, state, issue, repo, now)
	c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	hints, _, _, err := repohints.Load(repo)
	if err != nil || len(hints.QualityGates) != 4 {
		t.Fatalf("load four configured gates: %v, %v", hints.QualityGates, err)
	}
	for i, command := range []string{"go test ./...", "go vet ./...", "go build -trimpath ./cmd/cs", "go build -trimpath ./cmd/csd"} {
		gate := hints.QualityGates[i]
		if gate.Command != command {
			t.Fatalf("gate %s command = %q, want %q", gate.ID, gate.Command, command)
		}
		cmd := exec.CommandContext(t.Context(), "go", strings.Fields(command)[1:]...)
		cmd.Dir = repo
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", command, err, output)
		}
		now = now.Add(time.Minute)
		if err := c.run([]string{"gate", "record", "--state", state, "--worker", "w-report", "--gate", gate.ID, "--exit-code", "0"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"cs", "csd"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if info, err := os.Stat(filepath.Join(repo, name)); err != nil || info.Size() == 0 {
			t.Fatalf("missing build output %s: %v", name, err)
		}
	}
	report := []string{"issue", "report", "--state", state, "--worker", "w-report", "--issue", issue}
	if err := c.run(report); err != nil {
		t.Fatalf("report with both binaries present: %v", err)
	}
	for _, name := range []string{"cs", "csd"} {
		if runtime.GOOS != "windows" {
			if err := os.Remove(filepath.Join(repo, name)); err != nil {
				t.Fatal(err)
			}
		}
		write(name+"/broken.go", []byte("package broken\nvar _ = missingSymbol\n"))
		cmd := exec.CommandContext(t.Context(), "go", "test", "./...")
		cmd.Dir = repo
		if output, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("undefined: missingSymbol")) {
			t.Fatalf("expected broken source in %s/ to fail go test: %v\n%s", name, err, output)
		}
		if err := c.run(report); err == nil || !strings.Contains(err.Error(), "worktree mismatch") {
			t.Errorf("report with source under %s/ = %v", name, err)
		}
		if err := os.Remove(filepath.Join(repo, name, "broken.go")); err != nil {
			t.Fatal(err)
		}
	}
	write("cmd/cs/extra.go", []byte("package main\n"))
	if err := c.run(report); err == nil || !strings.Contains(err.Error(), "worktree mismatch") {
		t.Fatalf("report after untracked source change = %v", err)
	}
	if got := readFakeGHState(t, gh); len(got.Calls) != 1 || len(got.Comments) != 1 {
		t.Fatalf("expected exactly one fake report, got %v", got.Calls)
	}
}

func TestOtherProjectsIncludeUnignoredBuildOutputs(t *testing.T) {
	repo := initCLITestRepo(t)
	digest := func() string {
		t.Helper()
		_, hash, err := proofcache.Source(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	for _, name := range []string{"cs", "csd"} {
		before := digest()
		if err := os.WriteFile(filepath.Join(repo, name), []byte("unignored"), 0o755); err != nil {
			t.Fatal(err)
		}
		if digest() == before {
			t.Fatalf("ignored %s without a repository ignore rule", name)
		}
	}
}
