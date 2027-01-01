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
	Repo      string
	GateID    string
	Command   string
	Head      string
	TreeHash  string
	NotBefore time.Time

	// The worker event log orders passes that share a timestamp.
	AfterUpdate   map[string]int
	RequirePassed bool
}

// GateOrder includes later proofs and, at the update timestamp itself,
// only proofs that follow a recorded worker edit.
func GateOrder(worker store.Worker) map[string]int {
	order := make(map[string]int)
	sawUpdate := false
	for i, event := range worker.Events {
		if event.Type != "quality.gate" {
			if event.At.Equal(worker.UpdatedAt) {
				clear(order)
				sawUpdate = true
			}
			continue
		}
		if event.WorkerID != worker.ID || event.EvidenceID == "" {
			continue
		}
		if event.At.After(worker.UpdatedAt) || (sawUpdate && event.At.Equal(worker.UpdatedAt)) {
			order[event.EvidenceID] = i + 1
		}
	}
	return order
}

func (q Query) latest(evidence []store.GateEvidence, gateID string) (*store.GateEvidence, error) {
	var candidate *store.GateEvidence
	ambiguous := false
	for i := range evidence {
		row := &evidence[i]
		if strings.TrimSpace(row.GateID) != gateID || row.Repo == "" || !SameCheckout(row.Repo, q.Repo) {
			continue
		}
		if candidate == nil || row.TakesPrecedenceOver(*candidate) {
			candidate, ambiguous = row, false
			continue
		}
		if candidate.ExitCode != 0 || !row.CreatedAt.Equal(candidate.CreatedAt) {
			continue
		}
		// A failure always wins a tie. For two passes later than the cutoff,
		// neither the ledger order nor a lone event proves which came last.
		pos, prev := q.AfterUpdate[row.ID], q.AfterUpdate[candidate.ID]
		if row.CreatedAt.After(q.NotBefore) && (pos == 0 || prev == 0) {
			ambiguous = true
		}
		if pos > prev {
			candidate = row
		}
	}
	if candidate == nil {
		return nil, fmt.Errorf("missing evidence")
	}
	if ambiguous {
		return nil, fmt.Errorf("cannot order tied passes without worker event history")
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
	if !query.NotBefore.IsZero() && candidate.CreatedAt.Equal(query.NotBefore) && query.AfterUpdate[candidate.ID] == 0 {
		return store.GateEvidence{}, fmt.Errorf("stale evidence: cannot verify that the gate followed the worker update at %s", query.NotBefore.Format(time.RFC3339Nano))
	}
	if query.RequirePassed && candidate.ExitCode != 0 {
		return store.GateEvidence{}, fmt.Errorf("cached command failed with exit code %d", candidate.ExitCode)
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
