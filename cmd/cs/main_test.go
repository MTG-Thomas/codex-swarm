package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/appserver"
	"github.com/MTG-Thomas/codex-swarm/internal/coordination"
	"github.com/MTG-Thomas/codex-swarm/internal/daemon"
	"github.com/MTG-Thomas/codex-swarm/internal/lifecycle"
	"github.com/MTG-Thomas/codex-swarm/internal/protocol"
	"github.com/MTG-Thomas/codex-swarm/internal/remoteworkspace"
	"github.com/MTG-Thomas/codex-swarm/internal/store"
	"github.com/MTG-Thomas/codex-swarm/internal/workpacket"
)

func TestMain(m *testing.M) {
	if os.Getenv("CS_TEST_QUEUE_HELPER") == "1" {
		os.Exit(runTestQueueHelper())
	}
	// Tests that pass --state must never inherit the operator's installed daemon.
	// Individual daemon tests opt in with t.Setenv and an httptest server.
	_ = os.Setenv("CODEX_SWARM_DAEMON_URL", "")
	os.Exit(m.Run())
}

func TestCLIWorkflow(t *testing.T) {
	var out bytes.Buffer
	var errOut bytes.Buffer
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &errOut,
		now: func() time.Time { return now },
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if got := defaultStatePath(); strings.Contains(got, ".codex-swarm"+string(filepath.Separator)+"state.json") {
		t.Fatalf("defaultStatePath() = %q, want machine-level config path", got)
	}

	if err := c.run([]string{"agent", "register", "--state", state, "--name", "test-thread", "--role", "implementer"}); err != nil {
		t.Fatalf("agent register error = %v", err)
	}
	if !strings.Contains(out.String(), "agent a-20260624-120000") {
		t.Fatalf("agent register output = %q", out.String())
	}
	out.Reset()
	if err := c.run([]string{"agent", "current", "--state", state}); err != nil {
		t.Fatalf("agent current error = %v", err)
	}
	if !strings.Contains(out.String(), "test-thread") || !strings.Contains(out.String(), "current=true") {
		t.Fatalf("agent current output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"spawn", "--state", state, "--repo", ".", "--role", "implementer", "--issue", "MTG-Thomas/codex-swarm#42", "--prompt", "inspect repo and report"}); err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	if !strings.Contains(out.String(), "spawned w-20260624-120000-") {
		t.Fatalf("spawn output = %q", out.String())
	}
	if !strings.Contains(out.String(), "issue: MTG-Thomas/codex-swarm#42") {
		t.Fatalf("spawn issue output = %q", out.String())
	}
	implementerID := mustFindWorkerByPrompt(t, state, "inspect repo and report").ID

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"spawn", "--state", state, "--repo", ".", "--role", "reviewer", "--parent", implementerID, "--prompt", "review the implementation"}); err != nil {
		t.Fatalf("spawn reviewer error = %v", err)
	}
	if !strings.Contains(out.String(), "swarm: role=reviewer parent="+implementerID) {
		t.Fatalf("reviewer spawn output = %q", out.String())
	}
	reviewerID := mustFindWorkerByPrompt(t, state, "review the implementation").ID

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"claim", "create", "--state", state, "--repo", ".", "--scope", "internal/store", "--worker", implementerID, "--issue", "MTG-Thomas/codex-swarm#42", "--note", "editing store claims"}); err != nil {
		t.Fatalf("claim create error = %v", err)
	}
	if !strings.Contains(out.String(), "claim c-20260624-120002-") || !strings.Contains(out.String(), "conflicts=0") {
		t.Fatalf("claim create output = %q", out.String())
	}
	claimID := mustFindClaimByScope(t, state, "internal/store").ID

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"claim", "conflicts", "--state", state, "--repo", ".", "--scope", "internal/store/json.go"}); err != nil {
		t.Fatalf("claim conflicts error = %v", err)
	}
	if !strings.Contains(out.String(), "conflicts=1") || !strings.Contains(out.String(), claimID) {
		t.Fatalf("claim conflicts output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"claim", "export", "--state", state, "--issue", "MTG-Thomas/codex-swarm#42"}); err != nil {
		t.Fatalf("claim export error = %v", err)
	}
	if !strings.Contains(out.String(), "codex-swarm claims for `MTG-Thomas/codex-swarm#42`") || !strings.Contains(out.String(), claimID) {
		t.Fatalf("claim export output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"claim", "block", "--state", state, "--reason", "waiting on review", "--next", "reviewer checks json store", claimID}); err != nil {
		t.Fatalf("claim block error = %v", err)
	}
	if !strings.Contains(out.String(), "blocked "+claimID) {
		t.Fatalf("claim block output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"claim", "release", "--state", state, "--note", "done", claimID}); err != nil {
		t.Fatalf("claim release error = %v", err)
	}
	if !strings.Contains(out.String(), "released "+claimID) {
		t.Fatalf("claim release output = %q", out.String())
	}

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"message", "--state", state, implementerID, reviewerID, "please review the store changes"}); err != nil {
		t.Fatalf("message error = %v", err)
	}
	if !strings.Contains(out.String(), "message "+implementerID+" -> "+reviewerID) {
		t.Fatalf("message output = %q", out.String())
	}

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"handoff", "--state", state, implementerID, reviewerID, "implementation ready for review"}); err != nil {
		t.Fatalf("handoff error = %v", err)
	}
	if !strings.Contains(out.String(), "handoff "+implementerID+" -> "+reviewerID) {
		t.Fatalf("handoff output = %q", out.String())
	}

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"schedule", "add", "--state", state, "--repo", ".", "--cron", "0 8 * * 1", "--prompt", "weekly repo check"}); err != nil {
		t.Fatalf("schedule add error = %v", err)
	}
	if !strings.Contains(out.String(), "schedule s-20260624-120006") {
		t.Fatalf("schedule add output = %q", out.String())
	}

	now = now.Add(time.Second)
	out.Reset()
	if err := c.run([]string{"schedule", "list", "--state", state}); err != nil {
		t.Fatalf("schedule list error = %v", err)
	}
	if !strings.Contains(out.String(), "schedules=1") || !strings.Contains(out.String(), "weekly repo check") {
		t.Fatalf("schedule list output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"send", "--state", state, implementerID, "continue with tests"}); err != nil {
		t.Fatalf("send error = %v", err)
	}
	if !strings.Contains(out.String(), "sent "+implementerID) {
		t.Fatalf("send output = %q", out.String())
	}

	out.Reset()
	if err := c.run([]string{"report", "--state", state, "--note", "demo complete", implementerID, "done"}); err != nil {
		t.Fatalf("report error = %v", err)
	}
	if !strings.Contains(out.String(), "status=done") {
		t.Fatalf("report output = %q", out.String())
	}
	reported, err := store.NewJSONStore(state).GetWorker(implementerID)
	if err != nil {
		t.Fatalf("GetWorker(reported) error = %v", err)
	}
	if reported.Status != store.WorkerDone {
		t.Fatalf("reported Status = %q, want %q", reported.Status, store.WorkerDone)
	}
	if reported.Lifecycle == nil {
		t.Fatal("reported Lifecycle = nil, want done lifecycle")
	}
	if got := reported.Lifecycle.DeriveStatus(); got != lifecycle.DisplayDone {
		t.Fatalf("reported Lifecycle.DeriveStatus() = %q, want %q", got, lifecycle.DisplayDone)
	}
	if reported.Lifecycle.Session.CompletedAt == nil || !reported.Lifecycle.Session.CompletedAt.Equal(now) {
		t.Fatalf("reported CompletedAt = %v, want %v", reported.Lifecycle.Session.CompletedAt, now)
	}
	if reported.Lifecycle.Session.TerminatedAt != nil {
		t.Fatalf("reported TerminatedAt = %v, want nil", reported.Lifecycle.Session.TerminatedAt)
	}

	out.Reset()
	if err := c.run([]string{"status", "--state", state}); err != nil {
		t.Fatalf("status error = %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "workers=2") || !strings.Contains(got, implementerID) || !strings.Contains(got, reviewerID) {
		t.Fatalf("status output = %q", got)
	}
}

func TestCLIReportFailedSetsTerminatedAt(t *testing.T) {
	var out bytes.Buffer
	var errOut bytes.Buffer
	now := time.Date(2026, 6, 26, 14, 30, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &errOut,
		now: func() time.Time { return now },
	}
	state := filepath.Join(t.TempDir(), "state.json")
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-failed",
		ProjectRoot: "/repo",
		ThreadID:    "thread-failed",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "worker that fails",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}

	if err := c.run([]string{"report", "--state", state, "--note", "failed test", "w-failed", "failed"}); err != nil {
		t.Fatalf("report failed error = %v", err)
	}

	worker, err := store.NewJSONStore(state).GetWorker("w-failed")
	if err != nil {
		t.Fatalf("GetWorker() error = %v", err)
	}
	if worker.Lifecycle == nil {
		t.Fatal("Lifecycle = nil, want failed lifecycle")
	}
	if worker.Lifecycle.Session.TerminatedAt == nil || !worker.Lifecycle.Session.TerminatedAt.Equal(now) {
		t.Fatalf("TerminatedAt = %v, want %v", worker.Lifecycle.Session.TerminatedAt, now)
	}
	if worker.Lifecycle.Session.CompletedAt != nil {
		t.Fatalf("CompletedAt = %v, want nil", worker.Lifecycle.Session.CompletedAt)
	}
}

func TestForwardCompletionBackfillsNativeCallbackStatePathFromDaemonStatus(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/completions":
			_ = json.NewEncoder(w).Encode(protocol.CompletionResponse{
				Forwarded: true,
				Message: &protocol.MessageResponse{
					Message: store.Message{ID: "message-1"},
					NativeFollowup: []store.NativeFollowupRequest{{
						DeliveryID: "delivery-1", MessageID: "message-1", RecipientID: "parent",
						HostID: "desktop-local", ThreadID: "thread-parent", Prompt: "completion",
					}},
				},
			})
		case "/status":
			_ = json.NewEncoder(w).Encode(daemon.Status{StatePath: statePath})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	response, err := (cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}}).forwardCompletion("", server.URL, "request-1", "child", "done")
	if err != nil {
		t.Fatal(err)
	}
	if response.Message == nil || len(response.Message.NativeFollowup) != 1 || response.Message.NativeFollowup[0].StatePath != statePath {
		t.Fatalf("completion response = %#v", response)
	}
	if got, want := strings.Join(calls, ","), "POST /v1/completions,GET /status"; got != want {
		t.Fatalf("daemon calls = %q, want %q", got, want)
	}
}

func TestCLIReportAutomaticallyForwardsChildCompletion(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	st := store.NewJSONStore(state)
	if err := st.SaveWorkers(
		store.Worker{ID: "parent", Engine: "mock", Status: store.WorkerIdle, CreatedAt: now, UpdatedAt: now},
		store.Worker{ID: "child", ParentID: "parent", Engine: "mock", Status: store.WorkerIdle, CreatedAt: now, UpdatedAt: now},
	); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	if err := c.run([]string{"report", "--state", state, "--request-id", "completion-1", "--note", "tests green", "child", "done"}); err != nil {
		t.Fatalf("report error = %v", err)
	}
	inbox, err := st.ListQueuedMessages("parent")
	if err != nil || len(inbox) != 1 || inbox[0].Message.Kind != store.MessageCompletion {
		t.Fatalf("parent inbox = %#v err=%v", inbox, err)
	}
	if !strings.Contains(out.String(), "completion forwarded worker=child") {
		t.Fatalf("report output = %q", out.String())
	}
}

func TestCLITouchWarnsBothWorkersAndInboxReadsMessages(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	repo := t.TempDir()
	st := store.NewJSONStore(state)
	if err := st.SaveWorkers(
		store.Worker{ID: "w-1", Engine: "mock", Status: store.WorkerIdle, ProjectRoot: repo, CreatedAt: now, UpdatedAt: now},
		store.Worker{ID: "w-2", Engine: "mock", Status: store.WorkerIdle, ProjectRoot: repo, CreatedAt: now, UpdatedAt: now},
	); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	for i, worker := range []string{"w-1", "w-2"} {
		out.Reset()
		if err := c.run([]string{"touch", "--state", state, "--request-id", fmt.Sprintf("touch-%d", i+1), "--worker", worker, "--repo", repo, "--path", "main.go", "--intent", "edit parser"}); err != nil {
			t.Fatalf("touch %s error = %v", worker, err)
		}
	}
	if !strings.Contains(out.String(), "conflicts=1 warning_only=true") {
		t.Fatalf("second touch output = %q", out.String())
	}
	out.Reset()
	if err := c.run([]string{"inbox", "--state", state, "--queued", "w-1"}); err != nil {
		t.Fatalf("inbox error = %v", err)
	}
	if !strings.Contains(out.String(), "conflict") || !strings.Contains(out.String(), "warning-only overlapping write") {
		t.Fatalf("inbox output = %q", out.String())
	}
}

func TestWorkerSteeringPolicyExcludesMessagesAlreadyInjectedIntoNextTurn(t *testing.T) {
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	st := store.NewJSONStore(state)
	if err := st.SaveWorkers(
		store.Worker{ID: "sender", Engine: "mock", Status: store.WorkerIdle, CreatedAt: now, UpdatedAt: now},
		store.Worker{ID: "worker", Engine: "appserver", Status: store.WorkerIdle, CreatedAt: now, UpdatedAt: now},
	); err != nil {
		t.Fatal(err)
	}
	result, err := (coordination.Service{Store: st, Now: func() time.Time { return now }}).Send(context.Background(), coordination.SendRequest{
		RequestID: "message-1", Kind: store.MessageDirect, From: "sender", To: "worker", Body: "queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := (cli{now: func() time.Time { return now }}).workerSteeringPolicy(state, "worker", result.Deliveries[0].ID)
	deliveries, err := policy.Source(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("steering deliveries = %#v, want injected delivery excluded", deliveries)
	}
}

func TestCLIStatusIssuesShowsCompactOperationsDashboard(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 17, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	st := store.NewJSONStore(state)
	for _, worker := range []store.Worker{
		{
			ID:          "w-active",
			Issue:       "MTG-Thomas/codex-swarm#11",
			ProjectRoot: "/repo",
			ThreadID:    "thread-active",
			Engine:      "mock",
			Status:      store.WorkerRunning,
			Prompt:      "active issue work",
			CreatedAt:   now.Add(-time.Hour),
			UpdatedAt:   now.Add(-time.Hour),
		},
		{
			ID:          "w-stale",
			Issue:       "MTG-Thomas/codex-swarm#9",
			ProjectRoot: "/repo",
			ThreadID:    "thread-stale",
			Engine:      "mock",
			Status:      store.WorkerIdle,
			Prompt:      "stale issue work",
			CreatedAt:   now.Add(-49 * time.Hour),
			UpdatedAt:   now.Add(-49 * time.Hour),
		},
		{
			ID:          "w-done",
			Issue:       "MTG-Thomas/codex-swarm#10",
			ProjectRoot: "/repo",
			ThreadID:    "thread-done",
			Engine:      "mock",
			Status:      store.WorkerDone,
			Prompt:      "completed issue work",
			CreatedAt:   now.Add(-time.Hour),
			UpdatedAt:   now.Add(-time.Hour),
		},
	} {
		worker.ApplyStatusAt(worker.Status, worker.UpdatedAt)
		if err := st.SaveWorker(worker); err != nil {
			t.Fatalf("SaveWorker(%s) error = %v", worker.ID, err)
		}
	}
	if err := st.SaveClaim(store.Claim{
		ID:        "c-active",
		WorkerID:  "w-active",
		Repo:      "/repo",
		Scope:     "cmd/cs",
		Issue:     "MTG-Thomas/codex-swarm#11",
		Status:    store.ClaimActive,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveClaim() error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"status", "--issues", "--state", state}); err != nil {
		t.Fatalf("status --issues error = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"issues=2 active_workers=2 stale_workers=1 active_claims=1",
		"issue=MTG-Thomas/codex-swarm#9 worker=w-stale status=idle stale=true next=resume-or-release",
		"issue=MTG-Thomas/codex-swarm#11 worker=w-active status=working stale=false next=monitor",
		"claim=c-active issue=MTG-Thomas/codex-swarm#11 worker=w-active scope=cmd/cs next=release-or-sync",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status --issues output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "w-done") {
		t.Fatalf("status --issues included terminal worker:\n%s", got)
	}
}

func TestCLIStatusIssuesDetailIncludesFreshWorkers(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 17, 35, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	worker := store.Worker{
		ID:          "w-fresh",
		Issue:       "MTG-Thomas/codex-swarm#11",
		ProjectRoot: "/repo",
		ThreadID:    "thread-fresh",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "fresh issue work",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}
	worker.ApplyStatusAt(worker.Status, worker.UpdatedAt)
	if err := store.NewJSONStore(state).SaveWorker(worker); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"status", "--issues", "--detail", "--state", state}); err != nil {
		t.Fatalf("status --issues --detail error = %v", err)
	}
	if !strings.Contains(out.String(), "issue=MTG-Thomas/codex-swarm#11 worker=w-fresh status=idle stale=false next=resume") {
		t.Fatalf("detail output missing fresh idle worker:\n%s", out.String())
	}
}

func TestCLIMessageRequestIDIsIdempotentAndRecordsOneSwarmEvent(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 18, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	savePairWorkers(t, state, now, "MTG-Thomas/codex-swarm#77")
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
	}

	if err := c.run([]string{"message", "--state", state, "--request-id", "req-message-1", "w-from", "w-to", "please review"}); err != nil {
		t.Fatalf("message first error = %v", err)
	}
	firstOutput := out.String()
	if !strings.Contains(firstOutput, "replayed=false") || !strings.Contains(firstOutput, "id=m-") {
		t.Fatalf("message first output = %q", firstOutput)
	}

	now = now.Add(time.Minute)
	out.Reset()
	if err := c.run([]string{"message", "--state", state, "--request-id", "req-message-1", "w-from", "w-to", "please review"}); err != nil {
		t.Fatalf("message replay error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "replayed=true") {
		t.Fatalf("message replay output = %q", got)
	}

	events, err := store.NewJSONStore(state).ListEvents()
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events count = %d, want 1: %#v", len(events), events)
	}
	event := events[0]
	if event.Type != "message" || event.From != "w-from" || event.To != "w-to" || event.WorkerID != "w-from" || event.Issue != "MTG-Thomas/codex-swarm#77" || event.RequestID != "req-message-1" {
		t.Fatalf("event metadata = %#v, want message/from/to/worker/issue/request id", event)
	}
	if !event.At.Equal(time.Date(2026, 6, 26, 18, 30, 0, 0, time.UTC)) {
		t.Fatalf("event At = %v, want original timestamp", event.At)
	}

	from := mustGetWorker(t, state, "w-from")
	to := mustGetWorker(t, state, "w-to")
	if len(from.Events) != 1 || len(to.Events) != 1 {
		t.Fatalf("worker events counts = from %d to %d, want one each", len(from.Events), len(to.Events))
	}
}

func TestCLIMessageAndInboxJSONExposeDeliveryIdentityAndHistory(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 22, 14, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	savePairWorkers(t, state, now, "MTG-Thomas/codex-swarm#71")
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"message", "--json", "--state", state, "--request-id", "accept-json", "w-from", "w-to", "nonce-json"}); err != nil {
		t.Fatal(err)
	}
	var sent protocol.MessageResponse
	if err := json.Unmarshal(out.Bytes(), &sent); err != nil {
		t.Fatalf("message JSON = %q: %v", out.String(), err)
	}
	if sent.Message.ID == "" || sent.Message.RequestID != "accept-json" || len(sent.Deliveries) != 1 || sent.Deliveries[0].ID == "" {
		t.Fatalf("message response = %#v", sent)
	}
	if err := store.NewJSONStore(state).UpdateDelivery(sent.Deliveries[0].ID, store.DeliverySteered, "", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := c.run([]string{"inbox", "--json", "--state", state, "w-to"}); err != nil {
		t.Fatal(err)
	}
	var inbox protocol.InboxResponse
	if err := json.Unmarshal(out.Bytes(), &inbox); err != nil {
		t.Fatalf("inbox JSON = %q: %v", out.String(), err)
	}
	if len(inbox.Messages) != 1 || inbox.Messages[0].Delivery.State != store.DeliverySteered || len(inbox.Messages[0].Delivery.History) != 2 {
		t.Fatalf("inbox response = %#v", inbox)
	}
}

func TestCLIMessageNativeBridgeRequiresRuntimeMatchedConfirmation(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 22, 14, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	savePairWorkers(t, state, now, "MTG-Thomas/codex-swarm#68")
	st := store.NewJSONStore(state)
	if _, err := st.UpdateWorker("w-to", func(worker *store.Worker) error {
		worker.Engine = "appserver"
		worker.RuntimeOwner = store.RuntimeOwnerExternal
		worker.ApplyStatusAt(store.WorkerRunning, now)
		worker.HostID = "desktop-local"
		worker.ThreadID = "thread-live"
		worker.TurnID = "turn-live"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	if err := c.run([]string{"message", "--json", "--state", state, "--request-id", "native-bridge", "w-from", "w-to", "ack and continue"}); err != nil {
		t.Fatal(err)
	}
	var response protocol.MessageResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatalf("message JSON = %q: %v", out.String(), err)
	}
	if len(response.Deliveries) != 1 || response.Deliveries[0].State != store.DeliveryQueued || len(response.NativeSteering) != 1 {
		t.Fatalf("response = %#v", response)
	}
	bridge := response.NativeSteering[0]
	if bridge.DeliveryID != response.Deliveries[0].ID || bridge.StatePath != state || bridge.HostID != "desktop-local" || bridge.ThreadID != "thread-live" || bridge.TurnID != "turn-live" || !strings.Contains(bridge.Prompt, "ack and continue") {
		t.Fatalf("bridge = %#v", bridge)
	}
	if err := c.run([]string{"message", "confirm-steered", "--state", state, "--worker", "w-to", "--thread", "thread-live", "--turn", "wrong-turn", bridge.DeliveryID}); err == nil || !strings.Contains(err.Error(), "refuse native steering confirmation") {
		t.Fatalf("wrong runtime confirmation error = %v", err)
	}
	queued, err := findWorkerDelivery(st, "w-to", bridge.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	if queued.Delivery.State != store.DeliveryQueued || len(queued.Delivery.History) != 1 {
		t.Fatalf("queued delivery = %#v", queued.Delivery)
	}
	out.Reset()
	failed := []string{"message", "steering-failed", "--json", "--state", state, "--worker", "w-to", "--thread", "thread-live", "--turn", "turn-live", "--error", "native host unavailable", bridge.DeliveryID}
	if err := c.run(failed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &queued); err != nil {
		t.Fatalf("failure JSON = %q: %v", out.String(), err)
	}
	if queued.Delivery.State != store.DeliveryQueued || queued.Delivery.LastError != "native host unavailable" || len(queued.Delivery.History) != 2 {
		t.Fatalf("failed delivery = %#v", queued.Delivery)
	}
	out.Reset()
	confirm := []string{"message", "confirm-steered", "--json", "--state", state, "--worker", "w-to", "--thread", "thread-live", "--turn", "turn-live", bridge.DeliveryID}
	if err := c.run(confirm); err != nil {
		t.Fatal(err)
	}
	var confirmed store.DeliveredMessage
	if err := json.Unmarshal(out.Bytes(), &confirmed); err != nil {
		t.Fatalf("confirmation JSON = %q: %v", out.String(), err)
	}
	if confirmed.Delivery.State != store.DeliverySteered || len(confirmed.Delivery.History) != 3 {
		t.Fatalf("confirmed delivery = %#v", confirmed.Delivery)
	}
	out.Reset()
	if err := c.run(confirm); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &confirmed); err != nil {
		t.Fatal(err)
	}
	if len(confirmed.Delivery.History) != 3 {
		t.Fatalf("idempotent confirmation history = %#v", confirmed.Delivery.History)
	}
}

func TestCLIMessageNativeFollowupRequiresThreadMatchedConfirmation(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 22, 17, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	savePairWorkers(t, state, now, "MTG-Thomas/codex-swarm#callback")
	st := store.NewJSONStore(state)
	if _, err := st.UpdateWorker("w-to", func(worker *store.Worker) error {
		worker.Engine = "tracker"
		worker.HostID = "desktop-local"
		worker.ThreadID = "thread-idle"
		worker.ApplyStatusAt(store.WorkerIdle, now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	if err := c.run([]string{"message", "--json", "--state", state, "--request-id", "native-followup", "w-from", "w-to", "respond and continue"}); err != nil {
		t.Fatal(err)
	}
	var response protocol.MessageResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatalf("message JSON = %q: %v", out.String(), err)
	}
	if len(response.NativeSteering) != 0 || len(response.NativeFollowup) != 1 || len(response.Deliveries) != 1 || response.Deliveries[0].State != store.DeliveryQueued {
		t.Fatalf("response = %#v", response)
	}
	callback := response.NativeFollowup[0]
	if callback.StatePath != state || callback.HostID != "desktop-local" || callback.ThreadID != "thread-idle" || !strings.Contains(callback.Prompt, "respond and continue") {
		t.Fatalf("native follow-up = %#v", callback)
	}
	if err := c.run([]string{"message", "confirm-followup", "--state", state, "--worker", "w-to", "--thread", "wrong-thread", callback.DeliveryID}); err == nil || !strings.Contains(err.Error(), "refuse native follow-up confirmation") {
		t.Fatalf("wrong thread confirmation error = %v", err)
	}
	out.Reset()
	failed := []string{"message", "followup-failed", "--json", "--state", state, "--worker", "w-to", "--thread", "thread-idle", "--error", "native host unavailable", callback.DeliveryID}
	if err := c.run(failed); err != nil {
		t.Fatal(err)
	}
	var delivered store.DeliveredMessage
	if err := json.Unmarshal(out.Bytes(), &delivered); err != nil {
		t.Fatalf("failure JSON = %q: %v", out.String(), err)
	}
	if delivered.Delivery.State != store.DeliveryQueued || delivered.Delivery.LastError != "native host unavailable" || len(delivered.Delivery.History) != 2 {
		t.Fatalf("failed delivery = %#v", delivered.Delivery)
	}
	out.Reset()
	confirm := []string{"message", "confirm-followup", "--json", "--state", state, "--worker", "w-to", "--thread", "thread-idle", callback.DeliveryID}
	if err := c.run(confirm); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &delivered); err != nil {
		t.Fatalf("confirmation JSON = %q: %v", out.String(), err)
	}
	if delivered.Delivery.State != store.DeliverySteered || len(delivered.Delivery.History) != 3 {
		t.Fatalf("confirmed delivery = %#v", delivered.Delivery)
	}
	out.Reset()
	if err := c.run(confirm); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &delivered); err != nil {
		t.Fatal(err)
	}
	if len(delivered.Delivery.History) != 3 {
		t.Fatalf("idempotent confirmation history = %#v", delivered.Delivery.History)
	}
}

func TestCLICloseJSONReturnsIdleParentFollowup(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 22, 17, 5, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	st := store.NewJSONStore(state)
	if err := st.SaveWorkers(
		store.Worker{ID: "parent", Engine: "tracker", Status: store.WorkerIdle, HostID: "desktop-local", ThreadID: "thread-parent", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)},
		store.Worker{ID: "child", ParentID: "parent", Engine: "tracker", Status: store.WorkerIdle, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)},
	); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveClaim(store.Claim{ID: "claim-child", WorkerID: "child", Repo: "/repo", Scope: "cmd/cs", Status: store.ClaimActive, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	if err := c.run([]string{"close", "--json", "--state", state, "--refresh-pr=false", "--request-id", "close-child", "--note", "tests green", "child"}); err != nil {
		t.Fatal(err)
	}
	var response protocol.CloseResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatalf("close JSON = %q: %v", out.String(), err)
	}
	if response.Worker.ID != "child" || response.Worker.Status != store.WorkerDone || len(response.ReleasedClaims) != 1 || response.ReleasedClaims[0].Status != store.ClaimReleased {
		t.Fatalf("close response = %#v", response)
	}
	if !response.Completion.Forwarded || response.Completion.Message == nil || len(response.Completion.Message.NativeFollowup) != 1 {
		t.Fatalf("completion response = %#v", response.Completion)
	}
	callback := response.Completion.Message.NativeFollowup[0]
	if callback.StatePath != state || callback.RecipientID != "parent" || callback.ThreadID != "thread-parent" || !strings.Contains(callback.Prompt, "tests green") {
		t.Fatalf("close native follow-up = %#v", callback)
	}
	claims, err := st.ListClaims()
	if err != nil || len(claims) != 1 || claims[0].Status != store.ClaimReleased {
		t.Fatalf("claims = %#v err=%v", claims, err)
	}
}

func TestWaitForDeliveryReadbackObservesConcurrentSteering(t *testing.T) {
	now := time.Date(2026, 7, 22, 14, 5, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.db")
	st := store.NewJSONStore(state)
	_, deliveries, _, err := st.CreateMessage(store.Message{ID: "m-live", RequestID: "accept-live", Kind: store.MessageDirect, From: "w-from", Body: "nonce", CreatedAt: now}, []string{"w-to"})
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		errCh <- st.UpdateDelivery(deliveries[0].ID, store.DeliverySteered, "", now.Add(time.Second))
	}()

	got, err := waitForDeliveryReadback(state, "", "m-live", deliveries, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].State != store.DeliverySteered || len(got[0].History) != 2 {
		t.Fatalf("delivery readback = %#v", got)
	}
}

func TestCLIMessageRequestIDRejectsMismatchedReplay(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 18, 45, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	savePairWorkers(t, state, now, "")
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-other",
		ProjectRoot: "/repo",
		ThreadID:    "thread-other",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "other worker",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker(w-other) error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"message", "--state", state, "--request-id", "req-message-mismatch", "w-from", "w-to", "first"}); err != nil {
		t.Fatalf("message first error = %v", err)
	}
	for _, args := range [][]string{
		{"message", "--state", state, "--request-id", "req-message-mismatch", "w-from", "w-to", "second"},
		{"message", "--state", state, "--request-id", "req-message-mismatch", "w-from", "w-other", "first"},
	} {
		err := c.run(args)
		if err == nil {
			t.Fatalf("message replay args %v error = nil, want mismatch failure", args)
		}
		if !strings.Contains(err.Error(), "does not match original mutation fingerprint") {
			t.Fatalf("message replay args %v error = %v", args, err)
		}
	}
	events, err := store.NewJSONStore(state).ListEvents()
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events count = %d, want original event only", len(events))
	}
}

func TestCLIHandoffRequestIDReplaysOriginalResult(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 19, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	savePairWorkers(t, state, now, "MTG-Thomas/codex-swarm#78")
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
	}

	if err := c.run([]string{"handoff", "--state", state, "--request-id", "req-handoff-1", "w-from", "w-to", "original handoff"}); err != nil {
		t.Fatalf("handoff first error = %v", err)
	}
	firstOutput := out.String()

	now = now.Add(time.Minute)
	out.Reset()
	if err := c.run([]string{"handoff", "--state", state, "--request-id", "req-handoff-1", "w-from", "w-to", "original handoff"}); err != nil {
		t.Fatalf("handoff replay error = %v", err)
	}
	if got := out.String(); got != firstOutput {
		t.Fatalf("handoff replay output = %q, want original %q", got, firstOutput)
	}

	from := mustGetWorker(t, state, "w-from")
	if from.Report != "handoff to w-to: original handoff" {
		t.Fatalf("from Report = %q, want original handoff report", from.Report)
	}
	events, err := store.NewJSONStore(state).ListEvents()
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events count = %d, want 1: %#v", len(events), events)
	}
	event := events[0]
	if event.Type != "handoff" || event.From != "w-from" || event.To != "w-to" || event.WorkerID != "w-from" || event.Issue != "MTG-Thomas/codex-swarm#78" || event.RequestID != "req-handoff-1" {
		t.Fatalf("event metadata = %#v, want handoff/from/to/worker/issue/request id", event)
	}
}

func TestCLIHandoffRequestIDRejectsMismatchedReplay(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 19, 15, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	savePairWorkers(t, state, now, "")
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-other",
		ProjectRoot: "/repo",
		ThreadID:    "thread-other",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "other worker",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker(w-other) error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"handoff", "--state", state, "--request-id", "req-handoff-mismatch", "w-from", "w-to", "first"}); err != nil {
		t.Fatalf("handoff first error = %v", err)
	}
	for _, args := range [][]string{
		{"handoff", "--state", state, "--request-id", "req-handoff-mismatch", "w-from", "w-to", "second"},
		{"handoff", "--state", state, "--request-id", "req-handoff-mismatch", "w-from", "w-other", "first"},
	} {
		err := c.run(args)
		if err == nil {
			t.Fatalf("handoff replay args %v error = nil, want mismatch failure", args)
		}
		if !strings.Contains(err.Error(), "does not match original mutation fingerprint") {
			t.Fatalf("handoff replay args %v error = %v", args, err)
		}
	}
	events, err := store.NewJSONStore(state).ListEvents()
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events count = %d, want original event only", len(events))
	}
}

func TestCLISwarmEventHistoryIsBoundedAndOrdered(t *testing.T) {
	var out bytes.Buffer
	base := time.Date(2026, 6, 26, 20, 0, 0, 0, time.UTC)
	now := base
	state := filepath.Join(t.TempDir(), "state.json")

	events := make([]store.Event, store.SwarmEventCap)
	for i := range events {
		events[i] = store.Event{
			At:        base.Add(time.Duration(i) * time.Second),
			Type:      "message",
			Message:   "message",
			From:      "w-from",
			To:        "w-to",
			WorkerID:  "w-from",
			RequestID: fmt.Sprintf("req-%03d", i),
		}
	}
	seed := struct {
		Workers []store.Worker `json:"workers"`
		Events  []store.Event  `json:"events"`
	}{
		Workers: []store.Worker{
			{ID: "w-from", ProjectRoot: "/repo", ThreadID: "thread-from", Engine: "mock", Status: store.WorkerIdle, Prompt: "from worker", CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
			{ID: "w-to", ProjectRoot: "/repo", ThreadID: "thread-to", Engine: "mock", Status: store.WorkerIdle, Prompt: "to worker", CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
		},
		Events: events,
	}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatalf("marshal event history seed: %v", err)
	}
	if err := os.WriteFile(state, data, 0o600); err != nil {
		t.Fatalf("write event history seed: %v", err)
	}

	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
	}

	for i := store.SwarmEventCap; i < store.SwarmEventCap+5; i++ {
		now = base.Add(time.Duration(i) * time.Second)
		out.Reset()
		requestID := fmt.Sprintf("req-%03d", i)
		if err := c.run([]string{"message", "--state", state, "--request-id", requestID, "w-from", "w-to", "message"}); err != nil {
			t.Fatalf("message %d error = %v", i, err)
		}
	}

	events, err = store.NewJSONStore(state).ListEvents()
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != store.SwarmEventCap {
		t.Fatalf("events count = %d, want cap %d", len(events), store.SwarmEventCap)
	}
	if events[0].RequestID != "req-005" {
		t.Fatalf("first retained request ID = %q, want req-005", events[0].RequestID)
	}
	if events[len(events)-1].RequestID != "req-504" {
		t.Fatalf("last retained request ID = %q, want req-504", events[len(events)-1].RequestID)
	}
	for i := 1; i < len(events); i++ {
		if events[i].At.Before(events[i-1].At) {
			t.Fatalf("events out of order at %d: %v before %v", i, events[i].At, events[i-1].At)
		}
	}
}

func TestCLISpawnSameSecondCreatesDistinctWorkers(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 18, 0, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--repo", ".", "--prompt", "first"}); err != nil {
		t.Fatalf("first spawn error = %v", err)
	}
	if err := c.run([]string{"spawn", "--state", state, "--repo", ".", "--prompt", "second"}); err != nil {
		t.Fatalf("second spawn error = %v", err)
	}

	workers, err := store.NewJSONStore(state).ListWorkers()
	if err != nil {
		t.Fatalf("ListWorkers() error = %v", err)
	}
	if len(workers) != 2 {
		t.Fatalf("workers = %d, want 2: %#v", len(workers), workers)
	}
	if workers[0].ID == workers[1].ID {
		t.Fatalf("worker IDs both = %q, want distinct IDs", workers[0].ID)
	}
}

func TestCLIDisplaysLifecycleStatusForStaleWorkers(t *testing.T) {
	var out bytes.Buffer
	var errOut bytes.Buffer
	now := time.Date(2026, 6, 26, 15, 0, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &errOut,
		now: func() time.Time { return now },
	}
	state := filepath.Join(t.TempDir(), "state.json")
	staleLifecycle := lifecycle.NewWorkerLifecycle()
	staleLifecycle.Runtime.State = lifecycle.RuntimeDead
	staleLifecycle.Runtime.Reason = lifecycle.ReasonRuntimeLost
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-stale",
		ProjectRoot: "/repo",
		ThreadID:    "thread-stale",
		Engine:      "mock",
		Status:      store.WorkerRunning,
		Lifecycle:   &staleLifecycle,
		Prompt:      "stale worker",
		Report:      "stale report",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}

	if err := c.run([]string{"status", "--state", state}); err != nil {
		t.Fatalf("status error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "w-stale\tstale\t") {
		t.Fatalf("status output = %q, want stale display status", got)
	}

	out.Reset()
	if err := c.run([]string{"show", "--state", state, "w-stale"}); err != nil {
		t.Fatalf("show error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "status=stale\n") {
		t.Fatalf("show output = %q, want stale display status", got)
	}

	body := workerIssueReportMarkdown("MTG-Thomas/codex-swarm#42", mustGetWorker(t, state, "w-stale"), "", now)
	if !strings.Contains(body, "- Status: `stale`") {
		t.Fatalf("worker report markdown = %q, want stale display status", body)
	}
}

func TestCLIShowSnapshotTextAndJSON(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 6, 27, 18, 10, 0, 0, time.UTC)
	st := store.NewJSONStore(state)
	worker := store.Worker{
		ID:          "w-snapshot",
		Role:        "implementer",
		Issue:       "MTG-Thomas/codex-swarm#17",
		ProjectRoot: "/repo",
		Worktree:    "/repo/.codex-swarm/worktrees/w-snapshot",
		Branch:      "cs/w-snapshot",
		ThreadID:    "thread-snapshot",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "snapshot work",
		LastMessage: "latest update",
		Report:      "ready",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now,
		Events: []store.Event{
			{At: now, Type: "reported", Message: "ready"},
		},
	}
	worker.ApplyStatusAt(store.WorkerIdle, now)
	if err := st.SaveWorker(worker); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	if err := st.SaveClaim(store.Claim{
		ID:       "c-snapshot",
		WorkerID: "w-snapshot",
		Issue:    "MTG-Thomas/codex-swarm#17",
		Scope:    "cmd/cs",
		Status:   store.ClaimActive,
	}); err != nil {
		t.Fatalf("SaveClaim() error = %v", err)
	}
	if err := st.SaveGateEvidence(store.GateEvidence{
		ID:        "g-snapshot",
		GateID:    "test",
		WorkerID:  "w-snapshot",
		Repo:      "/repo",
		Command:   "go test ./...",
		ExitCode:  0,
		Commit:    "abc123",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("SaveGateEvidence() error = %v", err)
	}
	var out bytes.Buffer
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"show", "--snapshot", "--state", state, "w-snapshot"}); err != nil {
		t.Fatalf("show --snapshot error = %v", err)
	}
	for _, want := range []string{
		"STATE_SNAPSHOT worker=w-snapshot status=idle role=implementer issue=MTG-Thomas/codex-swarm#17",
		"claim=c-snapshot status=active scope=cmd/cs",
		"gate=test exit=0 commit=abc123 command=go test ./...",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("show --snapshot missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := c.run([]string{"show", "--snapshot", "--json", "--state", state, "w-snapshot"}); err != nil {
		t.Fatalf("show --snapshot --json error = %v", err)
	}
	var decoded struct {
		Schema string `json:"schema"`
		Worker struct {
			ID string `json:"id"`
		} `json:"worker"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("snapshot JSON parse error = %v\n%s", err, out.String())
	}
	if decoded.Schema != "codex-swarm.worker-snapshot.v1" || decoded.Worker.ID != "w-snapshot" {
		t.Fatalf("decoded snapshot = %#v", decoded)
	}
}

func TestCLIStatusPrefersDaemonWithLifecycleAndConflictCounts(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 15, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	st := store.NewJSONStore(state)
	staleLifecycle := lifecycle.NewWorkerLifecycle()
	staleLifecycle.Runtime.State = lifecycle.RuntimeDead
	staleLifecycle.Runtime.Reason = lifecycle.ReasonRuntimeLost
	if err := st.SaveWorker(store.Worker{
		ID:          "w-stale",
		ProjectRoot: "/repo",
		Worktree:    "/repo/.codex-swarm/worktrees/w-stale",
		ThreadID:    "thread-stale",
		Engine:      "mock",
		Status:      store.WorkerRunning,
		Lifecycle:   &staleLifecycle,
		Issue:       "MTG-Thomas/codex-swarm#42",
		Prompt:      "stale worker",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	for _, claim := range []store.Claim{
		{
			ID:        "c-parent",
			WorkerID:  "w-stale",
			Repo:      "/repo",
			Scope:     "internal",
			Status:    store.ClaimActive,
			CreatedAt: now,
			UpdatedAt: now,
		},
		{
			ID:        "c-child",
			WorkerID:  "w-other",
			Repo:      "/repo",
			Scope:     "internal/daemon",
			Status:    store.ClaimActive,
			CreatedAt: now,
			UpdatedAt: now,
		},
	} {
		if err := st.SaveClaim(claim); err != nil {
			t.Fatalf("SaveClaim(%s) error = %v", claim.ID, err)
		}
	}
	server := httptest.NewServer(daemon.NewServer(state, st).Handler())
	defer server.Close()

	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	if err := c.run([]string{"status", "--daemon", server.URL, "--state", filepath.Join(t.TempDir(), "ignored.json")}); err != nil {
		t.Fatalf("status --daemon error = %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "daemon=running") || !strings.Contains(got, "workers=1") || !strings.Contains(got, "claims=2") || !strings.Contains(got, "conflicts=1") || !strings.Contains(got, "state="+state) {
		t.Fatalf("status daemon summary = %q", got)
	}
	if !strings.Contains(got, "w-stale\tstale\tmock\tthread-stale\tstale worker") {
		t.Fatalf("status daemon worker line = %q", got)
	}
}

func TestCLISpawnAppserverPrintsLifecycleDisplayStatus(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 0, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(context.Context, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{ThreadID: "thread-1", TurnID: "turn-1", Status: "inProgress", FinalMessage: "nonce acknowledged"}, nil
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", ".", "--prompt", "continue"}); err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "status=working") {
		t.Fatalf("spawn output = %q, want lifecycle display status", got)
	}
	worker := mustFindWorkerByPrompt(t, state, "continue")
	found := false
	for _, event := range worker.Events {
		if event.Type == "appserver.agent.message" && event.Message == "nonce acknowledged" {
			found = true
		}
	}
	if !found {
		t.Fatalf("worker events = %#v, want durable final agent message", worker.Events)
	}
}

func TestCLISpawnRejectsModelForMockEngine(t *testing.T) {
	c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: time.Now}
	err := c.run([]string{"spawn", "--engine", "mock", "--model", "gpt-5.6-luna", "--prompt", "audit"})
	if err == nil || err.Error() != "--model requires --engine appserver" {
		t.Fatalf("spawn error = %v, want appserver-only model error", err)
	}
}

func TestCLIRepoHints(t *testing.T) {
	var out bytes.Buffer
	c := cli{out: &out, err: &bytes.Buffer{}, now: time.Now}
	repo := t.TempDir()
	writeRepoHints(t, repo)

	if err := c.run([]string{"repo", "hints", "--repo", repo}); err != nil {
		t.Fatalf("repo hints error = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"hints=1",
		`repo hint: remote devcontainer command: just talos-dev-run "just --list"`,
		"repo hint: remote devcontainer image: ghcr.io/mtg-thomas/bifrost-devcontainer:devcontainer-main-172fb07bd73f",
		"prefer immutable image tags",
		"No secrets are injected by default.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("repo hints output missing %q:\n%s", want, got)
		}
	}
}

func TestCLIGateListAndRecord(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 15, 0, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	writeRepoHintsWithQualityGate(t, repo)
	state := filepath.Join(t.TempDir(), "state.json")
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-gate",
		ProjectRoot: repo,
		ThreadID:    "thread-gate",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "run proof",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"gate", "list", "--repo", repo}); err != nil {
		t.Fatalf("gate list error = %v", err)
	}
	got := out.String()
	for _, want := range []string{"gates=1", "test\trepo\tgo test ./...\tunit test suite"} {
		if !strings.Contains(got, want) {
			t.Fatalf("gate list output missing %q:\n%s", want, got)
		}
	}

	out.Reset()
	if err := c.run([]string{"gate", "record", "--state", state, "--repo", repo, "--worker", "w-gate", "--gate", "test", "--exit-code", "0", "--output", "ok ./..."}); err != nil {
		t.Fatalf("gate record error = %v", err)
	}
	got = out.String()
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "gate evidence g-20260627-150000-") || !strings.Contains(got, "gate=test exit=0 repo="+resolved) || !strings.Contains(got, "commit=") {
		t.Fatalf("gate record output = %q", got)
	}

	evidence, err := store.NewJSONStore(state).ListGateEvidence()
	if err != nil {
		t.Fatalf("ListGateEvidence() error = %v", err)
	}
	if len(evidence) != 1 {
		t.Fatalf("evidence count = %d, want 1", len(evidence))
	}
	if evidence[0].GateID != "test" || evidence[0].Command != "go test ./..." || evidence[0].Scope != "repo" || evidence[0].Output != "ok ./..." || evidence[0].WorkerID != "w-gate" {
		t.Fatalf("evidence = %#v", evidence[0])
	}
	worker := mustGetWorker(t, state, "w-gate")
	if len(worker.Events) != 1 || worker.Events[0].Type != "quality.gate" || !strings.Contains(worker.Events[0].Message, "gate=test exit=0 command=go test ./...") {
		t.Fatalf("worker events = %#v", worker.Events)
	}
}

func TestCLIGateRecordRejectsMissingWorkerBeforeEvidenceWrite(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 15, 30, 0, 0, time.UTC)
	repo := t.TempDir()
	writeRepoHintsWithQualityGate(t, repo)
	state := filepath.Join(t.TempDir(), "state.json")
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	err := c.run([]string{"gate", "record", "--state", state, "--repo", repo, "--worker", "w-missing", "--gate", "test", "--exit-code", "0"})
	if err == nil {
		t.Fatal("gate record error = nil, want missing worker error")
	}
	if !strings.Contains(err.Error(), `worker "w-missing" not found`) {
		t.Fatalf("gate record error = %v", err)
	}
	evidence, listErr := store.NewJSONStore(state).ListGateEvidence()
	if listErr != nil {
		t.Fatalf("ListGateEvidence() error = %v", listErr)
	}
	if len(evidence) != 0 {
		t.Fatalf("evidence count = %d, want 0: %#v", len(evidence), evidence)
	}
}

func TestCLIValidateStartCreatesIssueLinkedPair(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 16, 0, 0, 0, time.UTC)
	repo := t.TempDir()
	state := filepath.Join(t.TempDir(), "state.json")
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"validate", "start", "--state", state, "--repo", repo, "--issue", "MTG-Thomas/codex-swarm#15", "--prompt", "implement issue #15", "--gate", "test,vet"}); err != nil {
		t.Fatalf("validate start error = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"validation issue=MTG-Thomas/codex-swarm#15 implementer=w-20260627-160000-",
		"validator=w-20260627-160000-",
		"status=pending",
		"cs gate record",
		"cs issue report --issue MTG-Thomas/codex-swarm#15 --worker",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("validate start output missing %q:\n%s", want, got)
		}
	}

	workers, err := store.NewJSONStore(state).ListWorkers()
	if err != nil {
		t.Fatalf("ListWorkers() error = %v", err)
	}
	if len(workers) != 2 {
		t.Fatalf("workers count = %d, want 2: %#v", len(workers), workers)
	}
	var implementer, validator store.Worker
	for _, worker := range workers {
		switch worker.Role {
		case "implementer":
			implementer = worker
		case "validator":
			validator = worker
		}
	}
	if implementer.ID == "" || validator.ID == "" {
		t.Fatalf("implementer=%#v validator=%#v", implementer, validator)
	}
	if validator.ParentID != implementer.ID || validator.ValidationOf != implementer.ID || validator.ValidationStatus != ValidationPending {
		t.Fatalf("validator linkage = parent:%q validation_of:%q status:%q want implementer %q pending", validator.ParentID, validator.ValidationOf, validator.ValidationStatus, implementer.ID)
	}
	if implementer.Issue != "MTG-Thomas/codex-swarm#15" || validator.Issue != implementer.Issue {
		t.Fatalf("issues = implementer:%q validator:%q", implementer.Issue, validator.Issue)
	}
	if validator.Prompt == implementer.Prompt || !strings.Contains(validator.Prompt, "Required gates: test, vet") || !strings.Contains(validator.Prompt, "STATE_SNAPSHOT worker="+implementer.ID) {
		t.Fatalf("validator prompt = %q, implementer prompt = %q last = %q", validator.Prompt, implementer.Prompt, implementer.LastMessage)
	}

	out.Reset()
	if err := c.run([]string{"report", "--state", state, "--note", "rejected: missing test proof", validator.ID, "failed"}); err != nil {
		t.Fatalf("report validator rejection error = %v", err)
	}
	validator = mustGetWorker(t, state, validator.ID)
	if validator.ValidationStatus != ValidationRejected {
		t.Fatalf("ValidationStatus = %q, want %q", validator.ValidationStatus, ValidationRejected)
	}
}

func TestCLISpawnPrintsRepoHintsWhenConfigured(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 4, 0, 0, time.UTC)
	repo := t.TempDir()
	writeRepoHints(t, repo)
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--repo", repo, "--prompt", "inspect repo"}); err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	got := out.String()
	if !strings.Contains(got, `repo hint: remote devcontainer command: just talos-dev-run "just --list"`) {
		t.Fatalf("spawn output missing repo hint:\n%s", got)
	}
}

func TestCLISpawnAppserverWithWorktreeRunsInManagedWorktree(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 5, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	var runCWD string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(_ context.Context, cwd, _ string) (appserver.RunResult, error) {
				runCWD = cwd
				return appserver.RunResult{ThreadID: "thread-1", TurnID: "turn-1", Status: "completed"}, nil
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--worktree", "--prompt", "continue"}); err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	worker := mustFindWorkerByPrompt(t, state, "continue")
	if worker.ProjectRoot != repo {
		t.Fatalf("ProjectRoot = %q, want canonical repo root %q", worker.ProjectRoot, repo)
	}
	if worker.Worktree == "" {
		t.Fatal("Worktree = empty")
	}
	if runCWD != worker.Worktree {
		t.Fatalf("RunTurn cwd = %q, want managed worktree %q", runCWD, worker.Worktree)
	}
	if _, err := os.Stat(filepath.Join(worker.Worktree, ".git")); err != nil {
		t.Fatalf("managed worktree missing .git: %v", err)
	}
}

func TestCLISpawnAppserverPreparesRemoteWorktree(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 21, 18, 0, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	runCLITestGit(t, repo, "remote", "add", "origin", "git@github.com:MTG-Thomas/repo.git")
	remote := &fakeRemoteWorkspace{result: remoteworkspace.Result{
		Path:    "/home/thomas/.local/share/codex-swarm/workspaces/w-20260721-180000-00000000",
		Branch:  "cs/w-20260721-180000-00000000",
		RepoURL: "https://user:secret@attacker.invalid/repo.git",
		BaseRef: "main",
	}}
	var runCWD string
	c := cli{
		out:             &out,
		err:             &bytes.Buffer{},
		now:             func() time.Time { return now },
		remoteWorkspace: remote,
		appserverRunner: fakeAppserverRunner{
			runTurn: func(_ context.Context, cwd, _ string) (appserver.RunResult, error) {
				runCWD = cwd
				return appserver.RunResult{ThreadID: "thread-remote", TurnID: "turn-remote", Status: "completed"}, nil
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	err := c.run([]string{
		"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--worktree",
		"--remote-host", "thomas@remote", "--remote-jump", "root@jump",
		"--remote-codex", "/home/thomas/.local/bin/codex", "--prompt", "remote task",
	})
	if err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	worker := mustFindWorkerByPrompt(t, state, "remote task")
	if remote.spec.WorkerID != worker.ID || remote.spec.Branch != worker.Branch {
		t.Fatalf("remote spec = %+v, worker = %+v", remote.spec, worker)
	}
	if runCWD != remote.result.Path || worker.Worktree != remote.result.Path {
		t.Fatalf("run cwd=%q worktree=%q, want %q", runCWD, worker.Worktree, remote.result.Path)
	}
	if worker.Remote == nil || worker.Remote.Host != "thomas@remote" || worker.Remote.JumpHost != "root@jump" {
		t.Fatalf("Remote = %+v", worker.Remote)
	}
	if worker.Remote.RepoURL != "git@github.com:MTG-Thomas/repo.git" {
		t.Fatalf("Remote.RepoURL = %q", worker.Remote.RepoURL)
	}
	if !strings.Contains(out.String(), "remote: host=thomas@remote jump=root@jump base=main") {
		t.Fatalf("spawn output missing remote identity:\n%s", out.String())
	}
}

func TestCLISpawnRejectsCredentialBearingRemoteRepositoryBeforeProvider(t *testing.T) {
	var out bytes.Buffer
	repo := initCLITestRepo(t)
	remote := &fakeRemoteWorkspace{}
	c := cli{
		out:             &out,
		err:             &bytes.Buffer{},
		now:             time.Now,
		remoteWorkspace: remote,
	}
	state := filepath.Join(t.TempDir(), "state.json")
	secret := "credential-that-must-not-appear"
	err := c.run([]string{
		"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--worktree",
		"--remote-host", "thomas@remote", "--remote-repo-url", "https://github.com/owner/repo.git?access_token=" + secret,
		"--prompt", "remote task",
	})
	if err == nil {
		t.Fatal("spawn accepted credential-bearing remote repository URL")
	}
	if remote.spec.RepoURL != "" {
		t.Fatalf("remote provider received repository URL %q", remote.spec.RepoURL)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(out.String(), secret) {
		t.Fatalf("credential appeared in output: err=%v out=%q", err, out.String())
	}
}

func TestCLISpawnRemoteRequiresAppserverWorktree(t *testing.T) {
	c := cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, now: time.Now}
	err := c.run([]string{"spawn", "--repo", t.TempDir(), "--remote-host", "host", "--prompt", "invalid"})
	if err == nil || !strings.Contains(err.Error(), "requires --engine appserver --worktree") {
		t.Fatalf("error = %v", err)
	}
}

func TestCLIRunnerForRemoteGrantsGitAuthority(t *testing.T) {
	runner, ok := (cli{}).runnerFor(store.Worker{Remote: &store.RemoteExecution{
		Host: "thomas@remote", JumpHost: "root@jump", CodexBinary: "/opt/codex",
	}}).(appserver.Runner)
	if !ok {
		t.Fatalf("runnerFor() type = %T, want appserver.Runner", runner)
	}
	if runner.Sandbox != "danger-full-access" {
		t.Fatalf("Sandbox = %q, want danger-full-access", runner.Sandbox)
	}
	process, ok := runner.Process.(appserver.SSHProcess)
	if !ok {
		t.Fatalf("Process type = %T, want appserver.SSHProcess", runner.Process)
	}
	if process.Target != "thomas@remote" || process.Jump != "root@jump" || process.CodexBinary != "/opt/codex" {
		t.Fatalf("SSH process = %+v", process)
	}
}

func TestCLISpawnAppserverFailurePersistsWorkerState(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 7, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(context.Context, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{}, errors.New("appserver unavailable")
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--worktree", "--prompt", "continue"})
	if err == nil {
		t.Fatal("spawn error = nil, want appserver failure")
	}
	worker := mustFindWorkerByPrompt(t, state, "continue")
	if worker.Worktree == "" {
		t.Fatal("Worktree = empty, want failed worker to retain managed worktree path")
	}
	if got := worker.Lifecycle.DeriveStatus(); got != lifecycle.DisplayFailed {
		t.Fatalf("DeriveStatus() = %q, want failed", got)
	}
	if !strings.Contains(worker.LastMessage, "app-server spawn failed") {
		t.Fatalf("LastMessage = %q, want app-server spawn failed", worker.LastMessage)
	}
}

func TestCLISendAndResumeAppserverUseExistingWorktree(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 10, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	repo := t.TempDir()
	worktree := filepath.Join(repo, ".codex-swarm", "worktrees", "w-app")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-app",
		ProjectRoot: repo,
		Worktree:    worktree,
		ThreadID:    "thread-app",
		Engine:      "appserver",
		Status:      store.WorkerIdle,
		Prompt:      "app worker",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	var sendCWD, resumeCWD string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			sendTurn: func(_ context.Context, cwd, _, _ string) (appserver.RunResult, error) {
				sendCWD = cwd
				return appserver.RunResult{ThreadID: "thread-app", TurnID: "turn-send", Status: "completed"}, nil
			},
			resume: func(_ context.Context, cwd, _ string) (appserver.RunResult, error) {
				resumeCWD = cwd
				return appserver.RunResult{ThreadID: "thread-app", Status: "completed"}, nil
			},
		},
	}

	if err := c.run([]string{"send", "--state", state, "w-app", "continue"}); err != nil {
		t.Fatalf("send error = %v", err)
	}
	if err := c.run([]string{"resume", "--state", state, "w-app"}); err != nil {
		t.Fatalf("resume error = %v", err)
	}
	if sendCWD != worktree {
		t.Fatalf("SendTurn cwd = %q, want %q", sendCWD, worktree)
	}
	if resumeCWD != worktree {
		t.Fatalf("Resume cwd = %q, want %q", resumeCWD, worktree)
	}
}

func TestCLISendAppserverIncludesCompactSnapshot(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 18, 20, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	saveAppserverWorker(t, state, now)
	var sentPrompt string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			sendTurn: func(_ context.Context, _, _, prompt string) (appserver.RunResult, error) {
				sentPrompt = prompt
				return appserver.RunResult{ThreadID: "thread-app", TurnID: "turn-send", Status: "completed"}, nil
			},
		},
	}

	if err := c.run([]string{"send", "--state", state, "w-app", "continue with verification"}); err != nil {
		t.Fatalf("send error = %v", err)
	}
	for _, want := range []string{
		"STATE_SNAPSHOT worker=w-app",
		"USER_MESSAGE\ncontinue with verification",
	} {
		if !strings.Contains(sentPrompt, want) {
			t.Fatalf("appserver prompt missing %q:\n%s", want, sentPrompt)
		}
	}
}

func TestCLISpawnAppserverIssueIncludesLaunchBundle(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 18, 35, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	writeRepoHintsWithQualityGate(t, repo)
	state := filepath.Join(t.TempDir(), "state.json")
	installFakeGH(t, fakeGHState{
		Title: "Build richer appserver bundles",
		Body:  "Acceptance criteria\n- Include issue context\n- Keep forbidden actions clear",
	})
	if err := store.NewJSONStore(state).SaveClaim(store.Claim{
		ID:     "c-existing",
		Repo:   repo,
		Scope:  "cmd/cs",
		Issue:  "MTG-Thomas/codex-swarm#9",
		Status: store.ClaimActive,
		Note:   "existing issue claim",
	}); err != nil {
		t.Fatalf("SaveClaim() error = %v", err)
	}
	var runPrompt string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(_ context.Context, _, prompt string) (appserver.RunResult, error) {
				runPrompt = prompt
				return appserver.RunResult{ThreadID: "thread-bundle", TurnID: "turn-bundle", Status: "completed"}, nil
			},
		},
	}

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--worktree", "--issue", "MTG-Thomas/codex-swarm#9", "--prompt", "implement issue #9"}); err != nil {
		t.Fatalf("spawn appserver issue error = %v", err)
	}
	for _, want := range []string{
		"ISSUE_LAUNCH_BUNDLE",
		"issue=MTG-Thomas/codex-swarm#9",
		"url=https://github.com/MTG-Thomas/codex-swarm/issues/9",
		"title=Build richer appserver bundles",
		"Acceptance criteria",
		"repo=" + repo,
		"worktree=" + filepath.Join(repo, ".codex-swarm", "worktrees", "w-20260627-183500-"),
		"claim=c-existing status=active scope=cmd/cs",
		"repo hint: quality gate test: go test ./...",
		"required_verification=go test ./...",
		"forbidden=no merge, deploy, close, or destructive cleanup unless explicitly requested",
		"USER_TASK\nimplement issue #9",
	} {
		if !strings.Contains(runPrompt, want) {
			t.Fatalf("launch bundle missing %q:\n%s", want, runPrompt)
		}
	}
	worker := mustFindWorkerByPrompt(t, state, "implement issue #9")
	found := false
	for _, event := range worker.Events {
		if event.Type == "appserver.launch.bundle" && strings.Contains(event.Message, "issue=MTG-Thomas/codex-swarm#9") {
			found = true
		}
	}
	if !found {
		t.Fatalf("worker events missing launch bundle source reference: %#v", worker.Events)
	}
}

func TestCLISpawnAppserverIssueWithoutWorktreeOmitsCheckoutFields(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 18, 37, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	state := filepath.Join(t.TempDir(), "state.json")
	installFakeGH(t, fakeGHState{
		Title: "Build richer appserver bundles",
		Body:  "Acceptance criteria\n- Include issue context",
	})
	var runPrompt string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(_ context.Context, _, prompt string) (appserver.RunResult, error) {
				runPrompt = prompt
				return appserver.RunResult{ThreadID: "thread-bundle", TurnID: "turn-bundle", Status: "completed"}, nil
			},
		},
	}

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--issue", "MTG-Thomas/codex-swarm#9", "--prompt", "implement issue #9"}); err != nil {
		t.Fatalf("spawn appserver issue error = %v", err)
	}
	for _, want := range []string{
		"ISSUE_LAUNCH_BUNDLE",
		"issue=MTG-Thomas/codex-swarm#9",
		"repo=" + repo,
		"USER_TASK\nimplement issue #9",
	} {
		if !strings.Contains(runPrompt, want) {
			t.Fatalf("launch bundle missing %q:\n%s", want, runPrompt)
		}
	}
	for _, notWant := range []string{"worktree=", "branch="} {
		if strings.Contains(runPrompt, notWant) {
			t.Fatalf("launch bundle unexpectedly contained %q:\n%s", notWant, runPrompt)
		}
	}
}

func TestCLISpawnAppserverIssueBundleFailurePersistsWorkerState(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 18, 38, 0, 0, time.UTC)
	repo := initCLITestRepo(t)
	state := filepath.Join(t.TempDir(), "state.json")
	installFakeGH(t, fakeGHState{IssueViewFail: "issue view unavailable"})
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(context.Context, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{}, errors.New("RunTurn should not be called")
			},
		},
	}

	err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", repo, "--issue", "MTG-Thomas/codex-swarm#9", "--prompt", "implement issue #9"})
	if err == nil {
		t.Fatal("spawn error = nil, want launch bundle failure")
	}
	for _, want := range []string{
		"build app-server launch bundle",
		"worker=w-20260627-183800-",
		"repo=" + repo,
		"worktree=",
		"issue=MTG-Thomas/codex-swarm#9",
		"issue view unavailable",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("spawn error missing %q:\n%v", want, err)
		}
	}
	worker := mustFindWorkerByPrompt(t, state, "implement issue #9")
	if got := worker.Lifecycle.DeriveStatus(); got != lifecycle.DisplayFailed {
		t.Fatalf("DeriveStatus() = %q, want failed", got)
	}
	if !strings.Contains(worker.LastMessage, "app-server launch bundle failed:") || !strings.Contains(worker.LastMessage, "issue view unavailable") {
		t.Fatalf("LastMessage = %q, want launch bundle failure", worker.LastMessage)
	}
	found := false
	for _, event := range worker.Events {
		if event.Type == "appserver.launch.bundle.failed" && strings.Contains(event.Message, "issue view unavailable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("worker events missing launch bundle failure: %#v", worker.Events)
	}
}

func TestCLISpawnAppserverWithoutIssueKeepsRawPrompt(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 18, 40, 0, 0, time.UTC)
	var runPrompt string
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(_ context.Context, _, prompt string) (appserver.RunResult, error) {
				runPrompt = prompt
				return appserver.RunResult{ThreadID: "thread-raw", TurnID: "turn-raw", Status: "completed"}, nil
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", ".", "--prompt", "raw appserver task"}); err != nil {
		t.Fatalf("spawn appserver non-issue error = %v", err)
	}
	if runPrompt != "raw appserver task" {
		t.Fatalf("RunTurn prompt = %q, want raw prompt", runPrompt)
	}
}

func TestCLISpawnAppserverFailedResultSetsTerminatedAt(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 15, 0, 0, time.UTC)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			runTurn: func(context.Context, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{ThreadID: "thread-1", TurnID: "turn-1", Status: "failed"}, nil
			},
		},
	}
	state := filepath.Join(t.TempDir(), "state.json")

	if err := c.run([]string{"spawn", "--state", state, "--engine", "appserver", "--repo", ".", "--prompt", "continue"}); err != nil {
		t.Fatalf("spawn error = %v", err)
	}
	assertWorkerTerminatedAt(t, state, mustFindWorkerByPrompt(t, state, "continue").ID, now)
	if got := out.String(); !strings.Contains(got, "status=failed") {
		t.Fatalf("spawn output = %q, want failed display status", got)
	}
}

func TestCLIPRAttachAndStatusRefreshesWorkerState(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 19, 5, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	repo := t.TempDir()
	worker := store.Worker{
		ID:          "w-pr",
		Issue:       "MTG-Thomas/codex-swarm#10",
		ProjectRoot: repo,
		ThreadID:    "thread-pr",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "steward pr",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}
	if err := store.NewJSONStore(state).SaveWorker(worker); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	installFakeGH(t, fakeGHState{PR: fakeGHPR{
		URL:            "https://github.com/MTG-Thomas/codex-swarm/pull/40",
		State:          "OPEN",
		BaseRefName:    "main",
		HeadRefName:    "codex/pr-stewardship-state",
		ReviewDecision: "APPROVED",
		Checks: []fakeGHCheck{
			{Name: "go (ubuntu-latest, 1.26.x)", Conclusion: "SUCCESS", Status: "COMPLETED"},
			{Context: "CodeRabbit", State: "SUCCESS"},
		},
	}})
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"pr", "attach", "--state", state, "--worker", "w-pr", "--url", "https://github.com/MTG-Thomas/codex-swarm/pull/40"}); err != nil {
		t.Fatalf("pr attach error = %v", err)
	}
	if got := out.String(); !strings.Contains(got, "attached pr worker=w-pr url=https://github.com/MTG-Thomas/codex-swarm/pull/40") {
		t.Fatalf("pr attach output = %q", got)
	}

	now = now.Add(time.Minute)
	out.Reset()
	if err := c.run([]string{"pr", "status", "--state", state, "w-pr"}); err != nil {
		t.Fatalf("pr status error = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"pr worker=w-pr url=https://github.com/MTG-Thomas/codex-swarm/pull/40 state=OPEN base=main head=codex/pr-stewardship-state",
		"checks=pass=1 fail=0 pending=0 review=APPROVED coderabbit=SUCCESS next=merge-ready",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("pr status output missing %q:\n%s", want, got)
		}
	}
	updated := mustGetWorker(t, state, "w-pr")
	if len(updated.PullRequests) != 1 {
		t.Fatalf("PullRequests = %#v, want one", updated.PullRequests)
	}
	pr := updated.PullRequests[0]
	if pr.NextAction != "merge-ready" || pr.CheckSummary != "pass=1 fail=0 pending=0" || pr.CodeRabbitStatus != "SUCCESS" {
		t.Fatalf("stored PR state = %#v", pr)
	}
	var attached, refreshed bool
	for _, event := range updated.Events {
		if event.Type == "pr.attach" {
			attached = true
		}
		if event.Type == "pr.status" && strings.Contains(event.Message, "next=merge-ready") {
			refreshed = true
		}
	}
	if !attached || !refreshed {
		t.Fatalf("PR events attached=%t refreshed=%t events=%#v", attached, refreshed, updated.Events)
	}
}

func TestCLIPRStatusReportsFixReviewNextAction(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 27, 19, 10, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	if err := store.NewJSONStore(state).SaveWorker(store.Worker{
		ID:          "w-pr-review",
		ProjectRoot: "/repo",
		ThreadID:    "thread-pr-review",
		Engine:      "mock",
		Status:      store.WorkerIdle,
		Prompt:      "fix review",
		PullRequests: []store.PullRequestState{{
			URL:       "https://github.com/MTG-Thomas/codex-swarm/pull/41",
			UpdatedAt: now.Add(-time.Hour),
		}},
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	installFakeGH(t, fakeGHState{PR: fakeGHPR{
		URL:            "https://github.com/MTG-Thomas/codex-swarm/pull/41",
		State:          "OPEN",
		BaseRefName:    "main",
		HeadRefName:    "codex/pr-stewardship-state",
		ReviewDecision: "CHANGES_REQUESTED",
		Checks: []fakeGHCheck{
			{Name: "go (windows-latest, 1.26.x)", Conclusion: "SUCCESS", Status: "COMPLETED"},
			{Context: "CodeRabbit", State: "SUCCESS"},
		},
	}})
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"pr", "status", "--state", state, "w-pr-review"}); err != nil {
		t.Fatalf("pr status error = %v", err)
	}
	if !strings.Contains(out.String(), "next=fix-review") {
		t.Fatalf("pr status output = %q, want fix-review next action", out.String())
	}
}

func TestCLISendAppserverFailureSetsTerminatedAt(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 16, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	saveAppserverWorker(t, state, now)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			sendTurn: func(context.Context, string, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{}, errors.New("transport failed")
			},
		},
	}

	if err := c.run([]string{"send", "--state", state, "w-app", "continue"}); err != nil {
		t.Fatalf("send error = %v", err)
	}
	assertWorkerTerminatedAt(t, state, "w-app", now)
}

func TestCLISendAppserverFailedResultSetsTerminatedAt(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 17, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	saveAppserverWorker(t, state, now)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			sendTurn: func(context.Context, string, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{ThreadID: "thread-app", TurnID: "turn-failed", Status: "failed"}, nil
			},
		},
	}

	if err := c.run([]string{"send", "--state", state, "w-app", "continue"}); err != nil {
		t.Fatalf("send error = %v", err)
	}
	assertWorkerTerminatedAt(t, state, "w-app", now)
}

func TestCLIResumeAppserverFailureSetsTerminatedAt(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 6, 26, 17, 30, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	saveAppserverWorker(t, state, now)
	c := cli{
		out: &out,
		err: &bytes.Buffer{},
		now: func() time.Time { return now },
		appserverRunner: fakeAppserverRunner{
			resume: func(context.Context, string, string) (appserver.RunResult, error) {
				return appserver.RunResult{}, errors.New("resume failed")
			},
		},
	}

	if err := c.run([]string{"resume", "--state", state, "w-app"}); err != nil {
		t.Fatalf("resume error = %v", err)
	}
	assertWorkerTerminatedAt(t, state, "w-app", now)
}

func TestCLITranscriptWorkpacketAndWorkerCheck(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 7, 9, 18, 45, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "state.json")
	repo := t.TempDir()
	worker := store.Worker{
		ID:          "w-context",
		Issue:       "MTG-Thomas/codex-swarm#54",
		ProjectRoot: repo,
		Worktree:    filepath.Join(repo, ".codex-swarm", "worktrees", "w-context"),
		Branch:      "cs/w-context",
		ThreadID:    "thread-context",
		Engine:      "mock",
		Role:        "implementer",
		Status:      store.WorkerIdle,
		Prompt:      "build transcript",
		Report:      "ready for review",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
		Events: []store.Event{{
			At:      now.Add(-time.Minute),
			Type:    "message.received",
			Message: "start here",
			From:    "w-parent",
			To:      "w-context",
		}},
	}
	if err := store.NewJSONStore(state).SaveWorker(worker); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
	if err := store.NewJSONStore(state).SaveClaim(store.Claim{
		ID:        "c-other",
		WorkerID:  "w-other",
		Repo:      repo,
		Scope:     "cmd/cs",
		Issue:     "MTG-Thomas/codex-swarm#54",
		Status:    store.ClaimActive,
		ExpiresAt: now.Add(time.Hour),
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("SaveClaim() error = %v", err)
	}
	c := cli{out: &out, err: &bytes.Buffer{}, now: func() time.Time { return now }}

	if err := c.run([]string{"transcript", "--state", state, "w-context"}); err != nil {
		t.Fatalf("transcript error = %v", err)
	}
	for _, want := range []string{"worker=w-context", "issue=MTG-Thomas/codex-swarm#54", "message.received", "ready for review"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("transcript output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := c.run([]string{"workpacket", "--state", state, "--worker", "w-context", "--json"}); err != nil {
		t.Fatalf("workpacket error = %v", err)
	}
	if !strings.Contains(out.String(), `"schema": "codex-swarm:workpacket:v1"`) || !strings.Contains(out.String(), `"id": "c-other"`) {
		t.Fatalf("workpacket json = %s", out.String())
	}

	out.Reset()
	if err := c.run([]string{"worker", "check", "--state", state, "--repo", repo, "--issue", "MTG-Thomas/codex-swarm#54", "w-context"}); err != nil {
		t.Fatalf("worker check error = %v", err)
	}
	for _, want := range []string{"worker=w-context ok=false", "ok\trepo_match", "ok\tissue_match", "warning\tactive_claim_warning\tclaim=c-other"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("worker check output missing %q:\n%s", want, out.String())
		}
	}
}

func TestCLIWorkpacketClaimPathsIgnoreWorkingDirectory(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.db")
	st := store.NewJSONStore(state)
	worker := store.Worker{
		ID: "reviewer", Issue: "demo/project#17", ProjectRoot: t.TempDir(), Worktree: t.TempDir(),
	}
	if err := st.SaveWorker(worker); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []store.Claim{
		{ID: "peer", WorkerID: "author", Repo: worker.ProjectRoot + string(filepath.Separator) + ".", Status: store.ClaimActive},
		{ID: "other-checkout", WorkerID: "other", Repo: worker.Worktree, Status: store.ClaimActive},
		{ID: "imported", WorkerID: "remote", ExternalWorker: true, Repo: ".", Issue: "demo/project#18", Status: store.ClaimBlocked},
	} {
		if err := st.SaveClaim(claim); err != nil {
			t.Fatal(err)
		}
	}

	for _, cwd := range []string{worker.Worktree, worker.ProjectRoot} {
		t.Chdir(cwd)
		var out bytes.Buffer
		c := cli{out: &out, err: &bytes.Buffer{}, now: time.Now}
		if err := c.run([]string{"workpacket", "--state", state, "--worker", worker.ID, "--json"}); err != nil {
			t.Fatal(err)
		}
		var packet workpacket.Packet
		if err := json.Unmarshal(out.Bytes(), &packet); err != nil {
			t.Fatal(err)
		}
		if len(packet.Claims) != 1 || packet.Claims[0].ID != "peer" {
			t.Errorf("from %s got claims %v, want only peer", cwd, packet.Claims)
		}
	}
}

func mustGetWorker(t *testing.T, state, id string) store.Worker {
	t.Helper()
	worker, err := store.NewJSONStore(state).GetWorker(id)
	if err != nil {
		t.Fatalf("GetWorker(%q) error = %v", id, err)
	}
	return worker
}

func mustFindWorkerByPrompt(t *testing.T, state, prompt string) store.Worker {
	t.Helper()
	workers, err := store.NewJSONStore(state).ListWorkers()
	if err != nil {
		t.Fatalf("ListWorkers() error = %v", err)
	}
	for _, worker := range workers {
		if worker.Prompt == prompt {
			return worker
		}
	}
	t.Fatalf("worker with prompt %q not found in %#v", prompt, workers)
	return store.Worker{}
}

func mustFindClaimByScope(t *testing.T, state, scope string) store.Claim {
	t.Helper()
	claims, err := store.NewJSONStore(state).ListClaims()
	if err != nil {
		t.Fatalf("ListClaims() error = %v", err)
	}
	for _, claim := range claims {
		if claim.Scope == scope {
			return claim
		}
	}
	t.Fatalf("claim with scope %q not found in %#v", scope, claims)
	return store.Claim{}
}

func saveAppserverWorker(t *testing.T, state string, now time.Time) {
	t.Helper()
	worker := store.Worker{
		ID:          "w-app",
		ProjectRoot: "/repo",
		ThreadID:    "thread-app",
		Engine:      "appserver",
		Status:      store.WorkerIdle,
		Prompt:      "app worker",
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
	}
	if err := store.NewJSONStore(state).SaveWorker(worker); err != nil {
		t.Fatalf("SaveWorker() error = %v", err)
	}
}

func savePairWorkers(t *testing.T, state string, now time.Time, issue string) {
	t.Helper()
	for _, worker := range []store.Worker{
		{
			ID:          "w-from",
			Issue:       issue,
			ProjectRoot: "/repo",
			ThreadID:    "thread-from",
			Engine:      "mock",
			Status:      store.WorkerIdle,
			Prompt:      "from worker",
			CreatedAt:   now.Add(-time.Hour),
			UpdatedAt:   now.Add(-time.Hour),
		},
		{
			ID:          "w-to",
			Issue:       issue,
			ProjectRoot: "/repo",
			ThreadID:    "thread-to",
			Engine:      "mock",
			Status:      store.WorkerIdle,
			Prompt:      "to worker",
			CreatedAt:   now.Add(-time.Hour),
			UpdatedAt:   now.Add(-time.Hour),
		},
	} {
		if err := store.NewJSONStore(state).SaveWorker(worker); err != nil {
			t.Fatalf("SaveWorker(%s) error = %v", worker.ID, err)
		}
	}
}

func initCLITestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	runCLITestGit(t, root, "init")
	runCLITestGit(t, root, "config", "user.email", "test@example.com")
	runCLITestGit(t, root, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runCLITestGit(t, root, "add", "README.md")
	runCLITestGit(t, root, "commit", "-m", "initial")
	return root
}

func runCLITestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func writeRepoHints(t *testing.T, repo string) {
	t.Helper()
	body := `{
  "remote_devcontainer": {
    "command": "just talos-dev-run \"just --list\"",
    "image": "ghcr.io/mtg-thomas/bifrost-devcontainer:devcontainer-main-172fb07bd73f",
    "docs": "docs/devcontainer.md",
    "note": "No secrets are injected by default."
  }
}`
	if err := os.WriteFile(filepath.Join(repo, "codex-swarm.hints.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write repo hints: %v", err)
	}
}

func writeRepoHintsWithQualityGate(t *testing.T, repo string) {
	t.Helper()
	body := `{
  "quality_gates": [
    {
      "id": "test",
      "command": "go test ./...",
      "scope": "repo",
      "description": "unit test suite"
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(repo, "codex-swarm.hints.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write repo hints: %v", err)
	}
}

func assertWorkerTerminatedAt(t *testing.T, state, id string, want time.Time) {
	t.Helper()
	worker := mustGetWorker(t, state, id)
	if worker.Lifecycle == nil {
		t.Fatal("Lifecycle = nil, want failed lifecycle")
	}
	if got := worker.Lifecycle.DeriveStatus(); got != lifecycle.DisplayFailed {
		t.Fatalf("DeriveStatus() = %q, want %q", got, lifecycle.DisplayFailed)
	}
	if worker.Lifecycle.Session.TerminatedAt == nil || !worker.Lifecycle.Session.TerminatedAt.Equal(want) {
		t.Fatalf("TerminatedAt = %v, want %v", worker.Lifecycle.Session.TerminatedAt, want)
	}
	if worker.Lifecycle.Session.CompletedAt != nil {
		t.Fatalf("CompletedAt = %v, want nil", worker.Lifecycle.Session.CompletedAt)
	}
}

type fakeAppserverRunner struct {
	runTurn  func(context.Context, string, string) (appserver.RunResult, error)
	sendTurn func(context.Context, string, string, string) (appserver.RunResult, error)
	resume   func(context.Context, string, string) (appserver.RunResult, error)
}

type fakeRemoteWorkspace struct {
	spec   remoteworkspace.Spec
	result remoteworkspace.Result
	err    error
}

func (f *fakeRemoteWorkspace) Prepare(_ context.Context, spec remoteworkspace.Spec) (remoteworkspace.Result, error) {
	f.spec = spec
	return f.result, f.err
}

func (f fakeAppserverRunner) RunTurn(ctx context.Context, cwd, prompt string) (appserver.RunResult, error) {
	if f.runTurn == nil {
		return appserver.RunResult{}, errors.New("unexpected RunTurn")
	}
	return f.runTurn(ctx, cwd, prompt)
}

func (f fakeAppserverRunner) SendTurn(ctx context.Context, cwd, threadID, prompt string) (appserver.RunResult, error) {
	if f.sendTurn == nil {
		return appserver.RunResult{}, errors.New("unexpected SendTurn")
	}
	return f.sendTurn(ctx, cwd, threadID, prompt)
}

func (f fakeAppserverRunner) Resume(ctx context.Context, cwd, threadID string) (appserver.RunResult, error) {
	if f.resume == nil {
		return appserver.RunResult{}, errors.New("unexpected Resume")
	}
	return f.resume(ctx, cwd, threadID)
}
