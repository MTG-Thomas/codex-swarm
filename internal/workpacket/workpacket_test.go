package workpacket

import (
	"slices"
	"testing"
	"time"

	"github.com/MTG-Thomas/codex-swarm/internal/store"
)

func TestWorkpacketIncludesOnlyRelatedOpenClaims(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	repo, other := t.TempDir(), t.TempDir()
	claims := []store.Claim{
		{ID: "own", WorkerID: "reviewer", Status: store.ClaimActive},
		{ID: "peer", WorkerID: "author", Repo: repo, Status: store.ClaimBlocked},
		{ID: "same-repo", Repo: repo, Issue: "demo/project#18", Status: store.ClaimActive},
		{ID: "unrelated", Repo: other, Status: store.ClaimActive},
		{ID: "same-issue", Repo: other, Issue: "demo/project#17", ExternalWorker: true, Status: store.ClaimBlocked},
		{ID: "other-issue", Repo: other, Issue: "demo/project#18", Status: store.ClaimActive},
		{ID: "external-id", WorkerID: "reviewer", ExternalWorker: true, Repo: other, Status: store.ClaimActive},
		{ID: "expired", Repo: repo, Status: store.ClaimActive, ExpiresAt: now},
		{ID: "released", WorkerID: "reviewer", Status: store.ClaimReleased},
	}
	for _, tc := range []struct {
		name   string
		worker store.Worker
		want   []string
	}{
		{
			name:   "no issue",
			worker: store.Worker{ID: "reviewer", ProjectRoot: repo},
			want:   []string{"own", "peer", "same-repo"},
		},
		{
			name:   "shared issue across checkouts",
			worker: store.Worker{ID: "reviewer", ProjectRoot: repo, Issue: "Demo/Project#17"},
			want:   []string{"own", "peer", "same-repo", "same-issue"},
		},
		{
			name:   "missing repo",
			worker: store.Worker{ID: "other", Issue: "demo/project#42"},
		},
		{name: "no worker identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet := Build(Input{Worker: tc.worker, Claims: claims, Now: now})
			var got []string
			for _, claim := range packet.Claims {
				got = append(got, claim.ID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("work packet claims = %v, want %v", got, tc.want)
			}
		})
	}
}
