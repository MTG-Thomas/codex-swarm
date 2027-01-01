package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/proofcache"
	"github.com/MTG-Thomas/codex-swarm/internal/repohints"
	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

func (c cli) gate(args []string) error {
	if len(args) == 0 {
		return errors.New("gate requires <list|record>")
	}
	switch args[0] {
	case "list":
		return c.gateList(args[1:])
	case "record":
		return c.gateRecord(args[1:])
	default:
		return fmt.Errorf("unknown gate command %q", args[0])
	}
}

func (c cli) gateList(args []string) error {
	fs := c.flagSet("gate list")
	repo := fs.String("repo", ".", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, err := filepath.Abs(*repo)
	if err != nil {
		return fmt.Errorf("resolve repo: %w", err)
	}
	hints, source, ok, err := repohints.Load(repoRoot)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "repo=%s\n", repoRoot)
	if !ok {
		fmt.Fprintf(c.out, "gates=0\nchecked=%s,%s\n", repohints.CommittedFile, repohints.LocalFile)
		return nil
	}
	fmt.Fprintf(c.out, "gates=%d source=%s local=%t\n", len(hints.QualityGates), source.Path, source.Local)
	for _, gate := range hints.QualityGates {
		fmt.Fprintf(c.out, "%s\t%s\t%s\t%s\n", strings.TrimSpace(gate.ID), emptyDash(strings.TrimSpace(gate.Scope)), strings.TrimSpace(gate.Command), emptyDash(strings.TrimSpace(gate.Description)))
	}
	return nil
}

func (c cli) gateRecord(args []string) error {
	fs := c.flagSet("gate record")
	statePath := fs.String("state", defaultStatePath(), "state file path")
	repo := fs.String("repo", "", "repository root (default: worker checkout or current directory)")
	workerID := fs.String("worker", "", "worker that produced the evidence")
	gateID := fs.String("gate", "", "quality gate id")
	command := fs.String("command", "", "command that was evaluated")
	scope := fs.String("scope", "", "evidence scope")
	exitCode := fs.Int("exit-code", 0, "observed exit code")
	output := fs.String("output", "", "short evidence output or proof summary")
	commit := fs.String("commit", "", "git commit that evidence applies to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*gateID) == "" {
		return errors.New("gate record requires --gate")
	}
	if *exitCode < 0 {
		return errors.New("gate record requires --exit-code >= 0")
	}
	s := store.NewJSONStore(*statePath)
	var worker store.Worker
	if id := strings.TrimSpace(*workerID); id != "" {
		var err error
		worker, err = s.GetWorker(id)
		if errors.Is(err, store.ErrWorkerNotFound) {
			return fmt.Errorf("worker %q not found", id)
		}
		if err != nil {
			return err
		}
	}
	repoRoot, err := gateCheckout(worker, *repo)
	if err != nil {
		return err
	}
	gates, err := qualityGates(repoRoot, worker.ProjectRoot, []string{strings.TrimSpace(*gateID)})
	if err != nil {
		return err
	}
	recordCommand := strings.TrimSpace(*command)
	if recordCommand == "" {
		recordCommand = strings.TrimSpace(gates[0].Command)
	}
	if recordCommand == "" {
		return errors.New("gate record requires --command when --gate is not configured in repo hints")
	}
	recordScope := strings.TrimSpace(*scope)
	if recordScope == "" {
		recordScope = strings.TrimSpace(gates[0].Scope)
	}
	now := c.now().UTC()
	evidenceID, err := newGateEvidenceID(now)
	if err != nil {
		return err
	}
	head, digest, sourceErr := proofcache.Source(context.Background(), repoRoot)
	recordCommit := strings.TrimSpace(*commit)
	if recordCommit == "" {
		recordCommit = head
	} else if recordCommit != head {
		digest = ""
		sourceErr = errors.New("specified commit differs from HEAD")
	}
	evidence := store.GateEvidence{
		ID:        evidenceID,
		GateID:    strings.TrimSpace(*gateID),
		WorkerID:  worker.ID,
		Repo:      repoRoot,
		Scope:     recordScope,
		Command:   recordCommand,
		ExitCode:  *exitCode,
		Output:    strings.TrimSpace(*output),
		Commit:    recordCommit,
		TreeHash:  digest,
		CreatedAt: now,
	}
	if err := s.SaveGateEvidence(evidence); err != nil {
		return err
	}
	if evidence.WorkerID != "" {
		if _, err := s.UpdateWorker(evidence.WorkerID, func(worker *store.Worker) error {
			// Advancing UpdatedAt here would invalidate earlier gates for unchanged work.
			worker.Events = append(worker.Events, store.Event{
				At:         now,
				Type:       "quality.gate",
				Message:    fmt.Sprintf("gate=%s exit=%d command=%s", evidence.GateID, evidence.ExitCode, evidence.Command),
				WorkerID:   evidence.WorkerID,
				EvidenceID: evidence.ID,
			})
			return nil
		}); err != nil {
			return err
		}
	}

	if sourceErr != nil {
		fmt.Fprintf(c.err, "gate %s recorded for %s but cannot be reused: %v\n", evidence.GateID, repoRoot, sourceErr)
	}
	fmt.Fprintf(c.out, "gate evidence %s gate=%s exit=%d repo=%s\n", evidence.ID, evidence.GateID, evidence.ExitCode, evidence.Repo)
	if evidence.Commit != "" {
		fmt.Fprintf(c.out, "commit=%s\n", evidence.Commit)
	}
	return nil
}

// Only a confirmed managed or host worktree overrides the project root.
// Never relabel a result from another checkout as the worker's proof.
func gateCheckout(worker store.Worker, requested string) (string, error) {
	root := truthfulWorkerWorktree(worker)
	if root == "" {
		root = strings.TrimSpace(worker.ProjectRoot)
	}
	if worker.ID == "" {
		root = requested
		if root == "" {
			root = "."
		}
	}
	if root == "" {
		return "", fmt.Errorf("quality gates unavailable: worker %s has no repo path", worker.ID)
	}
	path, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve checkout %q: %w", root, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve checkout %q for worker %s: %w", path, worker.ID, err)
	}
	if requested != "" && !proofcache.SameCheckout(requested, resolved) {
		return "", fmt.Errorf("--repo %q differs from worker %s checkout %q", requested, worker.ID, resolved)
	}
	return resolved, nil
}

// The worker checkout may add gates, but it cannot silently drop gates
// configured in the project (including project-local hints).
func qualityGates(checkout, project string, explicit []string) ([]repohints.QualityGate, error) {
	roots := []string{checkout}
	if project != "" && !proofcache.SameCheckout(checkout, project) {
		roots = append(roots, project)
	}
	byID := map[string]repohints.QualityGate{}
	var configured []repohints.QualityGate
	for _, root := range roots {
		hints, _, _, err := repohints.Load(root)
		if err != nil {
			return nil, err
		}
		for _, gate := range hints.QualityGates {
			id := strings.TrimSpace(gate.ID)
			if prev, ok := byID[id]; ok {
				if strings.TrimSpace(prev.Command) != strings.TrimSpace(gate.Command) {
					return nil, fmt.Errorf("quality gate %s has conflicting commands in %s and %s", id, checkout, project)
				}
				continue
			}
			byID[id] = gate
			configured = append(configured, gate)
		}
	}
	if len(explicit) == 0 {
		return configured, nil
	}
	gates := make([]repohints.QualityGate, 0, len(explicit))
	for _, id := range explicit {
		gate := byID[id]
		gate.ID = id
		gates = append(gates, gate)
	}
	return gates, nil
}

func newGateEvidenceID(now time.Time) (string, error) {
	suffix, err := randomSuffix(4)
	if err != nil {
		return "", fmt.Errorf("generate gate evidence id: %w", err)
	}
	return fmt.Sprintf("g-%s-%s", now.UTC().Format("20060102-150405"), suffix), nil
}
