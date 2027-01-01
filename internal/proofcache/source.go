package proofcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// Source identifies the checked-out bytes, including local edits and
// non-ignored untracked files. Git status alone cannot distinguish two
// different edits to the same file.
func Source(ctx context.Context, repo string) (head, digest string, err error) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--show-toplevel", "--verify", "HEAD").Output()
	if err != nil {
		return "", "", fmt.Errorf("resolve Git worktree and HEAD: %w", err)
	}
	top, head, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if !ok || head == "" || strings.Contains(head, "\n") {
		return "", "", fmt.Errorf("cannot identify Git worktree and HEAD")
	}
	paths, err := exec.CommandContext(ctx, "git", "-C", top, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate").Output()
	if err != nil {
		return head, "", fmt.Errorf("list worktree files: %w", err)
	}
	root, err := os.OpenRoot(top)
	if err != nil {
		return head, "", err
	}
	defer root.Close()
	h := sha256.New()
	// Git lists untracked files separately. Staging a file must not move
	// its bytes within the digest.
	names := bytes.Split(paths, []byte{0})
	slices.SortFunc(names, bytes.Compare)
	buf := make([]byte, 32*1024)
	for _, path := range names {
		if len(path) == 0 {
			continue
		}
		if err := hashFile(root, string(path), h, buf); err != nil {
			return head, "", fmt.Errorf("identify worktree file %q: %w", path, err)
		}
	}
	return head, fmt.Sprintf("%x", h.Sum(nil)), nil
}

func hashFile(root *os.Root, name string, dst io.Writer, buf []byte) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		// An unstaged deletion is still in the index but absent on disk.
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported file mode %s", info.Mode())
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	// Git paths cannot contain NUL. Frame the bytes by length so arbitrary
	// file contents cannot be mistaken for another path.
	fmt.Fprintf(dst, "%s\x00%d %d\x00", name, info.Mode(), info.Size())
	// Bound growth and avoid os.File.WriteTo allocating a buffer per file.
	n, err := io.CopyBuffer(dst, io.LimitReader(f, info.Size()+1), buf)
	if err != nil {
		return err
	}
	if n != info.Size() {
		return fmt.Errorf("file changed while reading")
	}
	return nil
}
