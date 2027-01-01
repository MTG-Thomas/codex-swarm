package proofcache

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

func TestLookupReturnsMatchingProof(t *testing.T) {
	now := time.Date(2026, 6, 27, 19, 20, 0, 0, time.UTC)
	proof, err := Lookup([]store.GateEvidence{{
		Sequence:  1,
		ID:        "g-1",
		GateID:    "test",
		WorkerID:  "w-proof",
		Repo:      "/repo",
		Command:   "go test ./...",
		ExitCode:  0,
		Output:    "ok ./...",
		Commit:    "abc123",
		TreeHash:  "digest",
		CreatedAt: now,
	}}, Query{
		Repo:          "/repo",
		GateID:        "test",
		Command:       "go test ./...",
		Head:          "abc123",
		TreeHash:      "digest",
		NotBefore:     now.Add(-time.Minute),
		RequirePassed: true,
	})
	if err != nil {
		t.Fatalf("Lookup() error = %v", err)
	}
	if proof.ID != "g-1" || proof.WorkerID != "w-proof" || proof.Output != "ok ./..." {
		t.Fatalf("proof = %#v, want cached proof with provenance and output", proof)
	}
}

func TestLookupFailureWinsTimestampTie(t *testing.T) {
	q := Query{Repo: "/repo", GateID: "test", Head: "abc", TreeHash: "tree", RequirePassed: true}
	pass := store.GateEvidence{ID: "a", Sequence: 2, Repo: q.Repo, GateID: q.GateID, Commit: q.Head, TreeHash: q.TreeHash, CreatedAt: time.Unix(100, 0)}
	fail := pass
	fail.Sequence = 1
	fail.ID, fail.ExitCode = "z", 1
	for _, rows := range [][]store.GateEvidence{{pass, fail}, {fail, pass}} {
		_, err := Lookup(rows, q)
		if err == nil || !strings.Contains(err.Error(), "failed with exit code 1") {
			t.Fatalf("Lookup(%v) = %v, want failure", rows, err)
		}
	}
}

func TestLookupNeedsEventOrderAtWorkerUpdate(t *testing.T) {
	now := time.Unix(100, 0)
	q := Query{Repo: "/repo", GateID: "test", Head: "abc", TreeHash: "tree", NotBefore: now, RequirePassed: true}
	pass := store.GateEvidence{ID: "g", Sequence: 2, Repo: q.Repo, GateID: q.GateID, Commit: q.Head, TreeHash: q.TreeHash, CreatedAt: now}
	if _, err := Lookup([]store.GateEvidence{pass}, q); err == nil {
		t.Fatal("accepted a tied pass without an ordered worker event")
	}
	q.Order = EventOrder{edit: 1, gates: map[string]int{pass.ID: 2}}
	fail := pass
	fail.Sequence = 1
	fail.ID, fail.ExitCode = "failed", 1
	for _, rows := range [][]store.GateEvidence{{pass, fail}, {fail, pass}} {
		if _, err := Lookup(rows, q); err == nil {
			t.Fatal("a worker event allowed a pass to override a tied failure")
		}
	}
}

func TestLookupSeparatesPreEditPassesFromMissingHistory(t *testing.T) {
	at := time.Unix(100, 0)
	later := at.Add(time.Nanosecond)
	worker := store.Worker{ID: "w", UpdatedAt: at, Events: []store.Event{
		{At: later, Type: "quality.gate", WorkerID: "w", EvidenceID: "before"},
		{At: at, Type: "quality.gate", WorkerID: "w", EvidenceID: "tied"},
		{At: at, Type: "reported"},
		{At: at, Type: "quality.gate", WorkerID: "w", EvidenceID: "after"},
	}}
	q := Query{Repo: "/repo", GateID: "test", Head: "abc", TreeHash: "tree", NotBefore: at, Order: GateOrder(worker), RequirePassed: true}
	pass := func(id, owner string, when time.Time) store.GateEvidence {
		return store.GateEvidence{ID: id, Sequence: 1, WorkerID: owner, Repo: q.Repo, GateID: q.GateID, Commit: q.Head, TreeHash: q.TreeHash, CreatedAt: when}
	}
	before, tied, after := pass("before", "w", later), pass("tied", "w", at), pass("after", "w", at)
	after.Sequence = 2
	unlinked := pass("unlinked", "", at)
	unlinked.Sequence, unlinked.TreeHash = 0, "other"
	failed := tied
	failed.ExitCode = 1
	for _, tc := range []struct {
		name   string
		rows   []store.GateEvidence
		wantID string
	}{
		{"unknown at cutoff", []store.GateEvidence{after, unlinked}, ""},
		{"pre-edit despite rollback", []store.GateEvidence{before}, ""},
		{"unknown during rollback", []store.GateEvidence{before, pass("unknown", "", later)}, ""},
		{"ordered refresh", []store.GateEvidence{tied, after}, after.ID},
		{"refresh after rollback", []store.GateEvidence{before, after}, after.ID},
		{"failure wins", []store.GateEvidence{failed, after}, ""},
		{"checkout pass", []store.GateEvidence{pass("checkout", "", later)}, "checkout"},
		{"other worker pass", []store.GateEvidence{pass("other", "w2", later)}, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got, err := Lookup(tc.rows, q)
				if got.ID != tc.wantID || (err == nil) != (tc.wantID != "") {
					t.Fatalf("Lookup(%v) = %q, %v, want %q", tc.rows, got.ID, err, tc.wantID)
				}
				slices.Reverse(tc.rows)
			}
		})
	}
}

func TestLookupRejectsPassSupersededDuringClockRollback(t *testing.T) {
	edit := time.Unix(100, 0)
	at := edit.Add(2 * time.Nanosecond)
	pass := store.GateEvidence{ID: "pass", Sequence: 1, WorkerID: "w", Repo: "/repo", GateID: "test", Commit: "abc", TreeHash: "original", CreatedAt: at}
	for _, tc := range []struct {
		name string
		when time.Time
		exit int
		tree string
	}{
		{"later failure", at.Add(-time.Nanosecond), 1, pass.TreeHash},
		{"source reverted", at.Add(-time.Nanosecond), 0, "changed"},
		{"failure at cutoff", edit, 1, pass.TreeHash},
		{"failure before cutoff", edit.Add(-time.Nanosecond), 1, pass.TreeHash},
		{"pass before cutoff", edit.Add(-time.Nanosecond), 0, pass.TreeHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := pass
			next.Sequence = 2
			next.ID, next.CreatedAt, next.ExitCode, next.TreeHash = "next", tc.when, tc.exit, tc.tree
			history := []store.Event{
				{Type: "reported", At: edit},
				{Type: "quality.gate", WorkerID: pass.WorkerID, EvidenceID: pass.ID, At: pass.CreatedAt},
				{Type: "quality.gate", WorkerID: next.WorkerID, EvidenceID: next.ID, At: next.CreatedAt},
			}
			q := Query{Repo: pass.Repo, GateID: pass.GateID, Head: pass.Commit, TreeHash: pass.TreeHash, NotBefore: edit, RequirePassed: true}
			for _, events := range [][]store.Event{history, history[1:]} {
				q.Order = GateOrder(store.Worker{ID: pass.WorkerID, UpdatedAt: edit, Events: events})
				for _, rows := range [][]store.GateEvidence{{pass, next}, {next, pass}} {
					if got, err := Lookup(rows, q); err == nil {
						t.Errorf("reused %q with %d events and %q first in ledger", got.ID, len(events), rows[0].ID)
					}
				}
			}
		})
	}
}

func TestLookupRequiresLedgerOrderEvenWithWorkerEvents(t *testing.T) {
	at := time.Unix(100, 0)
	worker := store.Worker{ID: "w", UpdatedAt: at.Add(-time.Hour), Events: []store.Event{
		{At: at, Type: "quality.gate", WorkerID: "w", EvidenceID: "z"},
		{At: at, Type: "quality.gate", WorkerID: "w", EvidenceID: "a"},
	}}
	q := Query{Repo: "/repo", GateID: "test", Head: "abc", TreeHash: "new", NotBefore: worker.UpdatedAt, RequirePassed: true}
	old := store.GateEvidence{ID: "z", WorkerID: "w", Repo: q.Repo, GateID: q.GateID, Commit: q.Head, TreeHash: "old", CreatedAt: at}
	latest := old
	latest.ID, latest.TreeHash = "a", "new"
	for _, rows := range [][]store.GateEvidence{{old, latest}, {latest, old}} {
		q.Order = GateOrder(worker)
		if _, err := Lookup(rows, q); err == nil {
			t.Fatal("worker event history alone authorized a legacy pass")
		}
		refresh := latest
		refresh.ID, refresh.Sequence, refresh.CreatedAt = "fresh", 3, at.Add(time.Second)
		if _, err := Lookup(append(rows, refresh), q); err == nil {
			t.Fatal("used wall time to infer legacy order")
		}
		rows[0].ObservedBefore, rows[1].ObservedBefore = 2, 4
		if _, err := Lookup(append(rows, refresh), q); err == nil {
			t.Fatal("pass predates the first observation of a legacy row")
		}
		refresh.Sequence = 4
		if _, err := Lookup(append(rows, refresh), q); err != nil {
			t.Fatalf("fresh result blocked by superseded evidence: %v", err)
		}
		refresh.CreatedAt = at
		if _, err := Lookup(append(rows, refresh), q); err == nil {
			t.Fatal("accepted a tie with unsequenced evidence")
		}
	}
}

func TestLookupRejectsUnidentifiedOrDifferentSource(t *testing.T) {
	q := Query{Repo: "/repo", GateID: "test", Head: "abc", TreeHash: "tree", RequirePassed: true}
	for _, row := range []store.GateEvidence{
		{Sequence: 1, GateID: q.GateID, Repo: q.Repo, Commit: q.Head}, // legacy proof without a worktree hash
		{Sequence: 1, GateID: q.GateID, Repo: q.Repo, TreeHash: q.TreeHash},
		{Sequence: 1, GateID: q.GateID, Repo: "/other", Commit: q.Head, TreeHash: q.TreeHash},
	} {
		if _, err := Lookup([]store.GateEvidence{row}, q); err == nil {
			t.Fatalf("accepted mismatched proof %+v", row)
		}
	}
}

func TestLookupRejectsStaleProof(t *testing.T) {
	now := time.Date(2026, 6, 27, 19, 25, 0, 0, time.UTC)
	_, err := Lookup([]store.GateEvidence{{
		Sequence:  1,
		ID:        "g-stale",
		GateID:    "test",
		Repo:      "/repo",
		Command:   "go test ./...",
		ExitCode:  0,
		Commit:    "abc123",
		CreatedAt: now.Add(-time.Hour),
	}}, Query{
		Repo:          "/repo",
		GateID:        "test",
		Command:       "go test ./...",
		Head:          "abc123",
		NotBefore:     now,
		RequirePassed: true,
	})
	if err == nil || !strings.Contains(err.Error(), "stale evidence") {
		t.Fatalf("Lookup() error = %v, want stale evidence", err)
	}
}

func TestLookupRejectsCommandMismatch(t *testing.T) {
	now := time.Date(2026, 6, 27, 19, 30, 0, 0, time.UTC)
	_, err := Lookup([]store.GateEvidence{{
		Sequence:  1,
		ID:        "g-command",
		GateID:    "test",
		Repo:      "/repo",
		Command:   "go test ./cmd/cs",
		ExitCode:  0,
		Commit:    "abc123",
		CreatedAt: now,
	}}, Query{
		Repo:          "/repo",
		GateID:        "test",
		Command:       "go test ./...",
		Head:          "abc123",
		NotBefore:     now.Add(-time.Minute),
		RequirePassed: true,
	})
	if err == nil || !strings.Contains(err.Error(), "command mismatch") {
		t.Fatalf("Lookup() error = %v, want command mismatch", err)
	}
}

func TestLookupRejectsHeadMismatch(t *testing.T) {
	now := time.Date(2026, 6, 27, 19, 35, 0, 0, time.UTC)
	_, err := Lookup([]store.GateEvidence{{
		Sequence:  1,
		ID:        "g-head",
		GateID:    "test",
		Repo:      "/repo",
		Command:   "go test ./...",
		ExitCode:  0,
		Commit:    "old",
		CreatedAt: now,
	}}, Query{
		Repo:          "/repo",
		GateID:        "test",
		Command:       "go test ./...",
		Head:          "new",
		NotBefore:     now.Add(-time.Minute),
		RequirePassed: true,
	})
	if err == nil || !strings.Contains(err.Error(), "HEAD mismatch") {
		t.Fatalf("Lookup() error = %v, want HEAD mismatch", err)
	}
}

func TestLookupRejectsUnorderedLegacyEvidence(t *testing.T) {
	at := time.Unix(100, 0)
	q := Query{Repo: "/repo", GateID: "vet", Head: "abc", TreeHash: "tree", NotBefore: at, RequirePassed: true}
	pass := store.GateEvidence{ID: "p", WorkerID: "producer", Repo: q.Repo, GateID: q.GateID, Commit: q.Head, TreeHash: q.TreeHash, Sequence: 1, CreatedAt: at.Add(2 * time.Nanosecond)}
	legacy := pass
	legacy.ID, legacy.Sequence, legacy.CreatedAt = "old", 0, at.Add(time.Nanosecond)
	fail := legacy
	fail.ExitCode = 1
	for _, rows := range [][]store.GateEvidence{{legacy}, {pass, legacy}, {pass, fail}} {
		for range 2 {
			if p, err := Lookup(rows, q); err == nil {
				t.Errorf("reused %s across unordered evidence %v", p.ID, rows)
			}
			slices.Reverse(rows)
		}
	}
}
