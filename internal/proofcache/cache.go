package proofcache

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

// Query describes the immutable facts a cached gate proof must match.
type Query struct {
	Repo          string
	GateID        string
	Command       string
	Head          string
	TreeHash      string
	NotBefore     time.Time
	Order         EventOrder
	RequirePassed bool
}

// EventOrder combines the shared ledger cutoff with worker log positions
// for workers whose cutoff is unknown.
type EventOrder struct {
	cutoff int64
	known  bool
	edit   int
	gates  map[string]int
}

func (o EventOrder) followsEdit(id string) bool {
	return o.edit > 0 && o.gates[id] > o.edit
}

// GateOrder captures the reporting worker's last work change.
func GateOrder(worker store.Worker) EventOrder {
	order := EventOrder{cutoff: worker.GateCutoff, known: worker.GateCutoffKnown, gates: make(map[string]int)}
	for i, event := range worker.Events {
		if event.Type != "quality.gate" {
			if event.At.Equal(worker.UpdatedAt) {
				order.edit = i + 1
			}
			continue
		}
		if event.WorkerID == worker.ID && event.EvidenceID != "" {
			order.gates[event.EvidenceID] = i + 1
		}
	}
	return order
}

// History selects the current result within one caller-defined gate group.
// Only a sequenced pass can supersede a failure or legacy evidence.
type History struct {
	latest, failure    *store.GateEvidence
	duplicate, unknown bool
	before             int64
	legacyTime         time.Time
}

func (h *History) Add(row *store.GateEvidence) {
	if row.ExitCode != 0 && (h.failure == nil || row.CreatedAt.After(h.failure.CreatedAt)) {
		h.failure = row
	}
	if row.Sequence <= 0 {
		h.unknown = h.unknown || row.ObservedBefore <= 0
		h.before = max(h.before, row.ObservedBefore)
		if row.CreatedAt.After(h.legacyTime) {
			h.legacyTime = row.CreatedAt
		}
		return
	}
	if h.latest == nil || row.Sequence > h.latest.Sequence {
		h.latest, h.duplicate = row, false
	} else if row.Sequence == h.latest.Sequence {
		h.duplicate = true
	}
}

// Current returns a blocking failure when a pass cannot supersede it.
func (h History) Current() (*store.GateEvidence, error) {
	if h.latest == nil && !h.unknown && h.before == 0 {
		return nil, fmt.Errorf("missing evidence")
	}
	ambiguous := h.latest == nil || h.duplicate || h.unknown || h.latest.Sequence < h.before ||
		(h.before > 0 && !h.latest.CreatedAt.After(h.legacyTime))
	if h.failure != nil && (ambiguous || !h.latest.CreatedAt.After(h.failure.CreatedAt)) {
		return h.failure, nil
	}
	if ambiguous {
		return nil, fmt.Errorf("cannot order gate results without recording history")
	}
	return h.latest, nil
}

// Lookup returns the newest reusable proof for the requested gate.
func Lookup(evidence []store.GateEvidence, query Query) (store.GateEvidence, error) {
	gateID := strings.TrimSpace(query.GateID)
	if gateID == "" {
		return store.GateEvidence{}, fmt.Errorf("gate id is required")
	}
	var history History
	for i := range evidence {
		row := &evidence[i]
		if strings.TrimSpace(row.GateID) == gateID && row.Repo != "" && SameCheckout(row.Repo, query.Repo) {
			history.Add(row)
		}
	}
	candidate, err := history.Current()
	if err != nil {
		return store.GateEvidence{}, err
	}
	if command := strings.TrimSpace(query.Command); command != "" && strings.TrimSpace(candidate.Command) != command {
		return store.GateEvidence{}, fmt.Errorf("command mismatch: cached %q does not match required %q", strings.TrimSpace(candidate.Command), command)
	}
	if head := strings.TrimSpace(query.Head); strings.TrimSpace(candidate.Commit) != head {
		return store.GateEvidence{}, fmt.Errorf("HEAD mismatch: cached %s does not match current %s", strings.TrimSpace(candidate.Commit), head)
	}
	pos := query.Order.gates[candidate.ID]
	if (candidate.Sequence > 0 && candidate.Sequence <= query.Order.cutoff) || (pos > 0 && pos < query.Order.edit) {
		return store.GateEvidence{}, fmt.Errorf("stale evidence: gate preceded the worker update")
	}
	ordered := query.Order.known && candidate.Sequence > query.Order.cutoff && candidate.TreeHash != ""
	if !ordered && !query.NotBefore.IsZero() && candidate.CreatedAt.Before(query.NotBefore) {
		return store.GateEvidence{}, fmt.Errorf("stale evidence: cached %s is older than required %s", candidate.CreatedAt.Format(time.RFC3339), query.NotBefore.Format(time.RFC3339))
	}
	if query.RequirePassed && candidate.ExitCode != 0 {
		return store.GateEvidence{}, fmt.Errorf("cached command failed with exit code %d", candidate.ExitCode)
	}
	if !ordered && !query.NotBefore.IsZero() && candidate.CreatedAt.Equal(query.NotBefore) && !query.Order.followsEdit(candidate.ID) {
		return store.GateEvidence{}, fmt.Errorf("stale evidence: cannot verify that the gate followed the worker update at %s", query.NotBefore.Format(time.RFC3339Nano))
	}
	if strings.TrimSpace(query.Head) == "" || candidate.TreeHash == "" || candidate.TreeHash != query.TreeHash {
		return store.GateEvidence{}, fmt.Errorf("worktree mismatch: source changed or identity unavailable")
	}
	return *candidate, nil
}

// SameCheckout also recognizes evidence recorded through an alias before
// gate record began storing resolved paths. Linked worktrees are distinct.
func SameCheckout(a, b string) bool {
	if a == b {
		return true
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}
