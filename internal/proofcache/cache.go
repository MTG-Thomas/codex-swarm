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

// EventOrder holds one-based positions in the worker log. Zero means
// the corresponding edit or result has no recorded position.
type EventOrder struct {
	edit  int
	gates map[string]int
}

func (o EventOrder) followsEdit(id string) bool {
	return o.edit > 0 && o.gates[id] > o.edit
}

// GateOrder keeps result order independent of the clock. Even a result
// timestamped before the cutoff can supersede an earlier pass.
func GateOrder(worker store.Worker) EventOrder {
	order := EventOrder{gates: make(map[string]int)}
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
	var candidate, stalePass *store.GateEvidence
	lastEvent := 0
	ambiguous := false
	for i := range evidence {
		row := &evidence[i]
		if strings.TrimSpace(row.GateID) != gateID || row.Repo == "" || !SameCheckout(row.Repo, q.Repo) {
			continue
		}
		// A pre-edit pass cannot satisfy the gate or mask a refresh. Keep
		// failures in contention so a tied pass can never override one.
		pos := q.Order.gates[row.ID]
		if row.ExitCode == 0 && pos > 0 && pos < q.Order.edit {
			if stalePass == nil || row.CreatedAt.After(stalePass.CreatedAt) {
				stalePass = row
			}
			continue
		}
		lastEvent = max(lastEvent, pos)
		if candidate == nil || row.TakesPrecedenceOver(*candidate) {
			candidate, ambiguous = row, false
			continue
		}
		if candidate.ExitCode != 0 || !row.CreatedAt.Equal(candidate.CreatedAt) {
			continue
		}
		// Ordering two passes requires both events, including at the cutoff.
		prev := q.Order.gates[candidate.ID]
		if pos == 0 || prev == 0 {
			ambiguous = true
		}
		if pos > prev {
			candidate = row
		}
	}
	if candidate == nil {
		if stalePass != nil {
			return nil, fmt.Errorf("stale evidence: gate preceded the worker update")
		}
		return nil, fmt.Errorf("missing evidence")
	}
	if ambiguous {
		return nil, fmt.Errorf("cannot order tied passes without worker event history")
	}
	// A timestamp-selected pass must also be the last recorded result
	// when the worker log establishes an order for this gate and checkout.
	pos := q.Order.gates[candidate.ID]
	if candidate.ExitCode == 0 && pos > 0 && pos < lastEvent {
		return nil, fmt.Errorf("stale evidence: worker recorded a later result for this gate")
	}
	// A rollback can make even a pre-edit pass look newer than the edit.
	// An unlinked result must clear that timestamp as well.
	if stalePass != nil && candidate.ExitCode == 0 && pos == 0 && !candidate.CreatedAt.After(stalePass.CreatedAt) {
		return nil, fmt.Errorf("stale evidence: cannot place the gate after the worker update")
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
