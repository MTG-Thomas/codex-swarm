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
// for legacy evidence and results timestamped exactly at an edit.
type EventOrder struct {
	cutoff int64
	edit   int
	gates  map[string]int
}

func (o EventOrder) followsEdit(id string) bool {
	return o.edit > 0 && o.gates[id] > o.edit
}

// GateOrder captures the reporting worker's last work change.
func GateOrder(worker store.Worker) EventOrder {
	order := EventOrder{cutoff: worker.GateCutoff, gates: make(map[string]int)}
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

func (q Query) latest(evidence []store.GateEvidence, gateID string) (*store.GateEvidence, error) {
	var candidate, failure, legacy *store.GateEvidence
	ambiguous := false
	for i := range evidence {
		row := &evidence[i]
		if strings.TrimSpace(row.GateID) != gateID || row.Repo == "" || !SameCheckout(row.Repo, q.Repo) {
			continue
		}
		if row.ExitCode != 0 && (failure == nil || row.CreatedAt.After(failure.CreatedAt)) {
			failure = row
		}
		if row.Sequence == 0 && (legacy == nil || row.CreatedAt.After(legacy.CreatedAt)) {
			legacy = row
		}
		if candidate == nil || row.Sequence > candidate.Sequence {
			candidate, ambiguous = row, false
			continue
		}
		if row.Sequence < candidate.Sequence {
			continue
		}
		// Only a complete worker log can order multiple legacy results.
		pos, prev := q.Order.gates[row.ID], q.Order.gates[candidate.ID]
		if row.Sequence != 0 || pos == 0 || prev == 0 || pos == prev {
			ambiguous = true
		} else if pos > prev {
			candidate = row
		}
	}
	if candidate == nil {
		return nil, fmt.Errorf("missing evidence")
	}
	// Only an unambiguously later pass with a strictly newer timestamp
	// can supersede a failure.
	if failure != nil && (ambiguous || !candidate.CreatedAt.After(failure.CreatedAt)) {
		return failure, nil
	}
	if ambiguous || (candidate.Sequence > 0 && legacy != nil && !candidate.CreatedAt.After(legacy.CreatedAt)) {
		return nil, fmt.Errorf("cannot order gate results without recording history")
	}
	pos := q.Order.gates[candidate.ID]
	if (q.Order.cutoff > 0 && candidate.Sequence <= q.Order.cutoff) || (pos > 0 && pos < q.Order.edit) {
		return nil, fmt.Errorf("stale evidence: gate preceded the worker update")
	}
	return candidate, nil
}

// Lookup returns the newest reusable proof for the requested gate.
func Lookup(evidence []store.GateEvidence, query Query) (store.GateEvidence, error) {
	gateID := strings.TrimSpace(query.GateID)
	if gateID == "" {
		return store.GateEvidence{}, fmt.Errorf("gate id is required")
	}
	candidate, err := query.latest(evidence, gateID)
	if err != nil {
		return store.GateEvidence{}, err
	}
	if command := strings.TrimSpace(query.Command); command != "" && strings.TrimSpace(candidate.Command) != command {
		return store.GateEvidence{}, fmt.Errorf("command mismatch: cached %q does not match required %q", strings.TrimSpace(candidate.Command), command)
	}
	if head := strings.TrimSpace(query.Head); strings.TrimSpace(candidate.Commit) != head {
		return store.GateEvidence{}, fmt.Errorf("HEAD mismatch: cached %s does not match current %s", strings.TrimSpace(candidate.Commit), head)
	}
	if !query.NotBefore.IsZero() && candidate.CreatedAt.Before(query.NotBefore) {
		return store.GateEvidence{}, fmt.Errorf("stale evidence: cached %s is older than required %s", candidate.CreatedAt.Format(time.RFC3339), query.NotBefore.Format(time.RFC3339))
	}
	if query.RequirePassed && candidate.ExitCode != 0 {
		return store.GateEvidence{}, fmt.Errorf("cached command failed with exit code %d", candidate.ExitCode)
	}
	if !query.NotBefore.IsZero() && candidate.CreatedAt.Equal(query.NotBefore) && !query.Order.followsEdit(candidate.ID) {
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
