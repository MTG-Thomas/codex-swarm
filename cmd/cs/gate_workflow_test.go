package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/proofcache"
	"github.com/MTG-Thomas/codex-swarm/internal/repohints"
	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

func TestIssueReportUpgradesGateOrder(t *testing.T) {
	repo := initCLITestRepo(t)
	gh := installFakeGH(t, fakeGHState{})
	state := filepath.Join(t.TempDir(), "state.db")
	issue := "owner/repo#42"
	now := time.Unix(100, 0).UTC()
	head, tree, err := proofcache.Source(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	// Older clients could edit a worker without updating an existing cutoff.
	// The second worker predates cutoffs altogether.
	db, err := sql.Open("sqlite", state)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE records(kind TEXT,id TEXT,payload BLOB,updated_at TEXT,PRIMARY KEY(kind,id))`)
	exec(`INSERT INTO records VALUES ('gate_sequence','singleton',2,''), ('gate_cutoff','edited',1,'')`)
	insert := func(kind, id string, value any) {
		t.Helper()
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO records VALUES (?,?,?,'')`, kind, id, payload)
	}
	insert("worker", "edited", store.Worker{ID: "edited", ProjectRoot: repo, Report: "changed", UpdatedAt: now.Add(time.Second)})
	insert("worker", "older", store.Worker{ID: "older", ProjectRoot: repo, UpdatedAt: now})
	insert("gate_evidence", "shared", store.GateEvidence{ID: "shared", GateID: "vet", Repo: repo,
		Command: "vet", Sequence: 2, Commit: head, TreeHash: tree, CreatedAt: now})

	c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	report := func(worker, gates string) error {
		return c.run([]string{"issue", "report", "--state", state, "--worker", worker, "--issue", issue, "--gate", gates})
	}
	record := func(gate string) {
		t.Helper()
		now = now.Add(time.Minute)
		if err := c.run([]string{"gate", "record", "--state", state, "--worker", "older", "--gate", gate, "--command", gate}); err != nil {
			t.Fatal(err)
		}
	}
	if err := report("edited", "vet"); err == nil || !strings.Contains(err.Error(), "stale evidence") {
		t.Errorf("pre-trigger pass after edit = %v", err)
	}
	record("vet")
	if err := report("edited", "vet"); err != nil {
		t.Fatalf("fresh shared pass: %v", err)
	}
	// A legacy gate append advances updated_at and drops unknown event fields.
	now = now.Add(time.Minute)
	insert("gate_evidence", "legacy", store.GateEvidence{ID: "legacy", WorkerID: "older", GateID: "test", Repo: repo, CreatedAt: now})
	exec(`UPDATE records SET payload=json_set(json_remove(CAST(payload AS TEXT),'$.events[0].evidence_id'),
		'$.updated_at',?,'$.events[#]',json_object('type','quality.gate')) WHERE kind='worker' AND id='older'`, now.Format(time.RFC3339))
	record("test")
	if err := report("older", "test,vet"); err != nil {
		t.Fatalf("refreshing test invalidated its vet sibling: %v", err)
	}
	if got := readFakeGHState(t, gh); len(got.Calls) != 2 || len(got.Comments) != 2 {
		t.Fatalf("expected exactly two fresh reports, got %v", got.Calls)
	}
}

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

func TestIssueReportSharesGateOrderAcrossWorkers(t *testing.T) {
	for _, mode := range []string{"worker", "checkout", "without event"} {
		t.Run(mode, func(t *testing.T) {
			repo := initCLITestRepo(t)
			gh := installFakeGH(t, fakeGHState{})
			state := filepath.Join(t.TempDir(), "state.db")
			st := store.NewJSONStore(state)
			start := time.Unix(100, 0).UTC()
			now := start
			issue := "owner/repo#42"
			saveIssueReportWorker(t, state, issue, repo, start)
			producer := mustGetWorker(t, state, "w-report")
			producer.ID = "w-producer"
			if err := st.SaveWorker(producer); err != nil {
				t.Fatal(err)
			}
			c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: func() time.Time { return now }}
			record := func(offset time.Duration, code string) {
				t.Helper()
				now = start.Add(offset)
				args := []string{"gate", "record", "--state", state, "--repo", repo, "--gate", "vet", "--command", "go vet ./...", "--exit-code", code}
				if mode != "checkout" {
					args = append(args, "--worker", producer.ID)
				}
				if err := c.run(args); err != nil {
					t.Fatal(err)
				}
			}
			reports := 0
			check := func(want bool) {
				t.Helper()
				rows, err := st.ListGateEvidence()
				if err != nil {
					t.Fatal(err)
				}
				head, tree, err := proofcache.Source(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{producer.ID, "w-report"} {
					w := mustGetWorker(t, state, id)
					q := proofcache.Query{Repo: repo, GateID: "vet", Head: head, TreeHash: tree, NotBefore: w.UpdatedAt, Order: proofcache.GateOrder(w), RequirePassed: true}
					for range 2 {
						if _, err := proofcache.Lookup(rows, q); (err == nil) != want {
							t.Errorf("worker %s, first row %q, want accepted=%v, got %v", id, rows[0].ID, want, err)
						}
						slices.Reverse(rows)
					}
					err := c.run([]string{"issue", "report", "--state", state, "--worker", id, "--issue", issue, "--gate", "vet"})
					if (err == nil) != want {
						t.Errorf("worker %s, want report=%v, got %v", id, want, err)
					}
					if want {
						reports++
					}
				}
				if got := readFakeGHState(t, gh); len(got.Comments) != reports || len(got.Calls) != reports {
					t.Errorf("fake GitHub comments = %d, want %d", len(got.Comments), reports)
				}
			}
			record(2, "0")
			check(true)
			if mode == "without event" {
				// Model a save interrupted before the producer's audit event.
				rows, err := st.ListGateEvidence()
				if err != nil {
					t.Fatal(err)
				}
				failed := rows[0]
				failed.ID, failed.ExitCode, failed.CreatedAt = "interrupted", 1, start.Add(time.Nanosecond)
				if err := st.SaveGateEvidence(failed); err != nil {
					t.Fatal(err)
				}
			} else {
				record(1, "1")
			}
			check(false)
			record(3, "0")
			check(true)
			path := filepath.Join(repo, "changed.go")
			if err := os.WriteFile(path, []byte("package changed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			record(2, "0")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			check(false)
			record(4, "0")
			check(true)
			// The reporter edits its own work after the producer's pass,
			// with the clock back at the original update time.
			now = start
			if err := c.run([]string{"report", "--state", state, "--note", "revised", "w-report", "done"}); err != nil {
				t.Fatal(err)
			}
			if err := c.run([]string{"issue", "report", "--state", state, "--worker", "w-report", "--issue", issue, "--gate", "vet"}); err == nil || !strings.Contains(err.Error(), "stale evidence") {
				t.Fatalf("report after edit reused shared proof: %v", err)
			}
			record(5, "0")
			check(true)
		})
	}
}

func TestIssueReportUsesWorkerCutoffAcrossClockChanges(t *testing.T) {
	repo := initCLITestRepo(t)
	gh := installFakeGH(t, fakeGHState{})
	state := filepath.Join(t.TempDir(), "state.db")
	now := time.Unix(100, 0).UTC()
	issue := "owner/repo#42"
	saveIssueReportWorker(t, state, issue, repo, now)
	other := mustGetWorker(t, state, "w-report")
	other.ID = "w-other"
	if err := store.NewJSONStore(state).SaveWorker(other); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	report := []string{"issue", "report", "--state", state, "--worker", "w-report", "--issue", issue, "--gate", "vet"}
	for i, worker := range []string{"", other.ID, "", other.ID} {
		now = now.Add(time.Hour)
		if err := c.run([]string{"report", "--state", state, "--note", now.String(), "w-report", "done"}); err != nil {
			t.Fatal(err)
		}
		if i > 0 && c.run(report) == nil {
			t.Fatal("reused proof after edit")
		}
		if i >= 2 {
			now = now.Add(-time.Second)
		}
		args := []string{"gate", "record", "--state", state, "--repo", repo, "--gate", "vet", "--command", "go vet ./..."}
		if worker != "" {
			args = append(args, "--worker", worker)
		}
		if err := c.run(args); err != nil {
			t.Fatal(err)
		}
		if err := c.run(report); err != nil {
			t.Errorf("pass %d after edit, producer %q: %v", i, worker, err)
		}
	}
	if got := readFakeGHState(t, gh); len(got.Calls) != 4 {
		t.Errorf("fake GitHub calls = %v, want 4", got.Calls)
	}
}

func TestIssueReportWithGitEntries(t *testing.T) {
	for _, kind := range []string{"symlink", "submodule"} {
		t.Run(kind, func(t *testing.T) {
			repo := initCLITestRepo(t)
			gh := installFakeGH(t, fakeGHState{})
			state := filepath.Join(t.TempDir(), "state.db")
			start := time.Unix(100, 0).UTC()
			issue := "owner/repo#42"
			saveIssueReportWorker(t, state, issue, repo, start)
			c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: func() time.Time { return start.Add(time.Minute) }}
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			check := func(stage string, want bool) {
				t.Helper()
				before := len(readFakeGHState(t, gh).Comments)
				err := c.run([]string{"issue", "report", "--state", state, "--worker", "w-report", "--issue", issue, "--gate", "vet"})
				delta := len(readFakeGHState(t, gh).Comments) - before
				t.Logf("%s fake POST delta=%d", stage, delta)
				if (err == nil) != want || (delta == 1) != want {
					t.Errorf("%s: report error = %v, fake POST delta = %d, want success %v", stage, err, delta, want)
				}
			}
			record := func() {
				t.Helper()
				if err := c.run([]string{"gate", "record", "--state", state, "--worker", "w-report", "--gate", "vet", "--command", "go vet ./..."}); err != nil {
					t.Fatal(err)
				}
				check("unchanged", true)
			}
			entry := filepath.Join(repo, "entry")
			if kind == "symlink" {
				write(filepath.Join(repo, "second"), "# test\n")
				if err := os.Symlink("README.md", entry); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("Windows runner cannot create a test symlink: %v", err)
					}
					t.Fatal(err)
				}
				runCLITestGit(t, repo, "add", "entry", "second")
				runCLITestGit(t, repo, "commit", "-m", "track link")
				record()
				write(filepath.Join(repo, "README.md"), "changed")
				check("target edit", false)
				write(filepath.Join(repo, "README.md"), "# test\n")
				retarget := func(target string) {
					t.Helper()
					if err := os.Remove(entry); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, entry); err != nil {
						t.Fatal(err)
					}
				}
				retarget("second")
				check("retarget to same bytes", false)
				record()
				nested := filepath.Join(repo, "real", "nested")
				if err := os.MkdirAll(nested, 0o755); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(nested, "data"), "original")
				if err := os.Symlink("real", filepath.Join(repo, "alias")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("nested", filepath.Join(repo, "real", "via")); err != nil {
					t.Fatal(err)
				}
				retarget("alias/nested/data")
				record()
				retarget("alias/via/data")
				check("changed directory alias", false)
				record()
				write(filepath.Join(nested, "data"), "modified")
				check("edit through directory aliases", false)
				write(filepath.Join(repo, ".gitignore"), "private\n")
				write(filepath.Join(repo, "private"), "ignored")
				write(filepath.Join(nested, "private"), "ignored")
				for _, target := range []string{"private", "../outside", ".git/config", "entry", "missing",
					"alias/via/private", "alias/via/missing", "entry/nested/data", "alias/via/data/child"} {
					retarget(target)
					if _, _, err := proofcache.Source(t.Context(), repo); err == nil {
						t.Errorf("accepted unverifiable link to %q", target)
					}
				}
				return
			}
			// A local repository committed as a gitlink needs no transport.
			if err := os.Mkdir(entry, 0o700); err != nil {
				t.Fatal(err)
			}
			runCLITestGit(t, entry, "init")
			runCLITestGit(t, entry, "config", "user.name", "Test User")
			runCLITestGit(t, entry, "config", "user.email", "test@example.com")
			write(filepath.Join(entry, "file"), "initial")
			runCLITestGit(t, entry, "add", "file")
			runCLITestGit(t, entry, "commit", "-m", "initial")
			runCLITestGit(t, repo, "add", "entry")
			runCLITestGit(t, repo, "commit", "-m", "track gitlink")
			record()
			runCLITestGit(t, entry, "commit", "--allow-empty", "-m", "new head")
			check("different submodule HEAD", false)
			record()
			write(filepath.Join(entry, "file"), "dirty")
			check("tracked edit", false)
			record()
			write(filepath.Join(entry, "extra"), "untracked")
			check("visible untracked file", false)
			record()
			if err := os.Rename(entry, filepath.Join(t.TempDir(), "detached")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(entry, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, _, err := proofcache.Source(t.Context(), repo); err == nil {
				t.Fatal("used the parent checkout for an uninitialized submodule")
			}
		})
	}
}
