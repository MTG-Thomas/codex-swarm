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

	// At the cutoff only the worker event log can establish a later pass.
	AfterUpdate   map[string]int
	RequirePassed bool
}

// GateOrder returns the event order of proofs recorded after the last
// non-gate update at the same timestamp. Missing history proves no order.
func GateOrder(worker store.Worker) map[string]int {
	var order map[string]int
	for i, event := range worker.Events {
		if !event.At.Equal(worker.UpdatedAt) {
			continue
		}
		if event.Type != "quality.gate" {
			order = make(map[string]int)
		} else if order != nil && event.WorkerID == worker.ID && event.EvidenceID != "" {
			order[event.EvidenceID] = i + 1
		}
	}
	return order
}

func (q Query) prefer(row, current store.GateEvidence) bool {
	// A refresh can follow a worker edit within the same clock tick.
	if row.ExitCode == 0 && current.ExitCode == 0 && row.CreatedAt.Equal(current.CreatedAt) {
		return q.AfterUpdate[row.ID] > q.AfterUpdate[current.ID]
	}
	return row.TakesPrecedenceOver(current)
}

// Lookup returns the newest reusable proof for the requested gate.
func Lookup(evidence []store.GateEvidence, query Query) (store.GateEvidence, error) {
	gateID := strings.TrimSpace(query.GateID)
	if gateID == "" {
		return store.GateEvidence{}, fmt.Errorf("gate id is required")
	}
	var candidate *store.GateEvidence
	for i := range evidence {
		row := &evidence[i]
		if strings.TrimSpace(row.GateID) != gateID || row.Repo == "" || !SameCheckout(row.Repo, query.Repo) {
			continue
		}
		if candidate == nil || query.prefer(*row, *candidate) {
			candidate = row
		}
	}
	if candidate == nil {
		return store.GateEvidence{}, fmt.Errorf("missing evidence")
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
