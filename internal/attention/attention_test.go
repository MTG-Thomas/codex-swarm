package attention

import (
	"slices"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

func TestDeriveProjectsActionableOpenLoops(t *testing.T) {
	now := time.Date(2026, 7, 22, 16, 0, 0, 0, time.UTC)
	workers := []store.Worker{
		{ID: "w-active", Issue: "owner/repo#68", ProjectRoot: "/repo", Status: store.WorkerIdle, UpdatedAt: now.Add(-time.Hour)},
		{ID: "w-stale", Issue: "owner/repo#70", ProjectRoot: "/repo", Status: store.WorkerRunning, UpdatedAt: now.Add(-25 * time.Hour)},
		{ID: "w-validator", ValidationOf: "w-active", ValidationStatus: "rejected", ProjectRoot: "/repo", Status: store.WorkerDone, UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "w-pr", Issue: "owner/repo#71", ProjectRoot: "/repo", Status: store.WorkerIdle, UpdatedAt: now.Add(-time.Hour), PullRequests: []store.PullRequestState{{
			URL: "https://github.com/owner/repo/pull/71", State: "OPEN", CheckSummary: "pass=2 fail=1 pending=0", NextAction: "fix-ci", UpdatedAt: now.Add(-30 * time.Minute),
		}}},
	}
	items := Derive(Input{
		Workers: workers,
		Claims:  []store.Claim{{ID: "c-1", WorkerID: "w-active", Issue: "owner/repo#68", Repo: "/repo", Scope: "cmd/cs", Status: store.ClaimBlocked, Blocker: "review", Next: "request review", UpdatedAt: now.Add(-3 * time.Hour)}},
		Messages: []store.DeliveredMessage{{
			Message:  store.Message{ID: "m-1", From: "w-sender", Kind: store.MessageDirect, CreatedAt: now.Add(-4 * time.Hour)},
			Delivery: store.Delivery{ID: "d-1", RecipientID: "w-active", State: store.DeliveryQueued, UpdatedAt: now.Add(-4 * time.Hour)},
		}},
		GateEvidence: []store.GateEvidence{{ID: "g-old", GateID: "test", WorkerID: "w-active", Repo: "/repo", ExitCode: 0, CreatedAt: now.Add(-6 * time.Hour)}, {ID: "g-new", GateID: "test", WorkerID: "w-active", Repo: "/repo", ExitCode: 1, CreatedAt: now.Add(-5 * time.Hour)}},
		Now:          now, StaleAfter: 24 * time.Hour,
	})

	wantKinds := map[string]bool{
		KindBlockedClaim: true, KindFailedGate: true, KindValidatorRejected: true,
		KindQueuedMessage: true, KindPullRequest: true, KindStaleWorker: true,
	}
	if len(items) != len(wantKinds) {
		t.Fatalf("Derive() items = %#v, want one of each actionable kind", items)
	}
	for _, item := range items {
		if !wantKinds[item.Kind] {
			t.Fatalf("unexpected attention item kind %q", item.Kind)
		}
		delete(wantKinds, item.Kind)
		if item.NextAction == "" || item.UpdatedAt.IsZero() {
			t.Fatalf("attention item lacks action/evidence: %#v", item)
		}
	}
}

func TestDeriveSuppressesResolvedHistory(t *testing.T) {
	now := time.Date(2026, 7, 22, 16, 0, 0, 0, time.UTC)
	items := Derive(Input{
		Workers: []store.Worker{
			{ID: "w-done", ProjectRoot: "/repo", Status: store.WorkerDone, UpdatedAt: now.Add(-48 * time.Hour), PullRequests: []store.PullRequestState{{URL: "pr-1", NextAction: "complete", UpdatedAt: now}}},
			{ID: "w-validator", ValidationOf: "w-done", ValidationStatus: "rejected", Status: store.WorkerDone, UpdatedAt: now.Add(-time.Hour)},
		},
		Messages: []store.DeliveredMessage{{Delivery: store.Delivery{ID: "d-delivered", RecipientID: "w-done", State: store.DeliveryDelivered, UpdatedAt: now}}},
		GateEvidence: []store.GateEvidence{
			{ID: "g-fail", GateID: "test", WorkerID: "w-done", Repo: "/repo", ExitCode: 1, CreatedAt: now.Add(-2 * time.Hour)},
			{ID: "g-pass", GateID: "test", WorkerID: "w-done", Repo: "/repo", ExitCode: 0, CreatedAt: now.Add(-time.Hour)},
		},
		Now: now, StaleAfter: 24 * time.Hour,
	})
	if len(items) != 0 {
		t.Fatalf("Derive() = %#v, want resolved history suppressed", items)
	}
}

func TestFailedGateFollowsRecordingOrderWithinWorkerScope(t *testing.T) {
	at := time.Unix(100, 0)
	pass := store.GateEvidence{ID: "pass", WorkerID: "w", GateID: "test", Sequence: 1, CreatedAt: at.Add(time.Nanosecond)}
	fail := pass
	fail.ID, fail.Sequence, fail.ExitCode, fail.CreatedAt = "failed", 2, 1, at
	fresh := pass
	fresh.ID, fresh.Sequence = "fresh", 3
	other := fresh
	other.WorkerID = "other"
	tie := fresh
	tie.CreatedAt = fail.CreatedAt
	legacy := fail
	legacy.Sequence = 0
	for _, tc := range []struct {
		name string
		rows []store.GateEvidence
		want int
	}{
		{"rollback", []store.GateEvidence{pass, fail}, 1},
		{"legacy failure", []store.GateEvidence{pass, legacy}, 1},
		{"same time", []store.GateEvidence{fail, tie}, 1},
		{"different worker", []store.GateEvidence{pass, fail, other}, 1},
		{"fresh rerun", []store.GateEvidence{pass, fail, fresh}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got := Derive(Input{GateEvidence: tc.rows, Now: at})
				if len(got) != tc.want || (tc.want == 1 && (got[0].ID != fail.ID || got[0].WorkerID != fail.WorkerID)) {
					t.Fatalf("items = %v, want %d failures for w", got, tc.want)
				}
				slices.Reverse(tc.rows)
			}
		})
	}
}
