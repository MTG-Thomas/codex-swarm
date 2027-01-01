package proofcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const maxWorktrees = 128 // Includes the root and all nested submodules.

// Source identifies the checked-out bytes, including local edits and
// non-ignored untracked files. Git status alone cannot distinguish two
// different edits to the same file.
func Source(ctx context.Context, repo string) (head, digest string, err error) {
	remaining := maxWorktrees
	return source(ctx, repo, 0, &remaining, false)
}

// WorktreeSource requires the confirmed checkout itself to be the Git root.
// A missing worktree can otherwise resolve to an enclosing repository.
func WorktreeSource(ctx context.Context, repo string) (head, digest string, err error) {
	remaining := maxWorktrees
	return source(ctx, repo, 0, &remaining, true)
}

func source(ctx context.Context, repo string, depth int, remaining *int, requireRoot bool) (head, digest string, err error) {
	if depth > 8 || *remaining == 0 {
		return "", "", fmt.Errorf("submodule limit exceeded")
	}
	*remaining--
	if depth > 0 {
		meta, err := os.Lstat(filepath.Join(repo, ".git"))
		if err != nil || !(meta.IsDir() || meta.Mode().IsRegular()) {
			return "", "", fmt.Errorf("cannot verify initialized submodule")
		}
	}
	out, err := gitOutput(ctx, repo, "rev-parse", "--show-toplevel", "--verify", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("resolve Git worktree and HEAD: %w", err)
	}
	top, head, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if !ok || head == "" || strings.Contains(head, "\n") {
		return "", "", fmt.Errorf("cannot identify Git worktree and HEAD")
	}
	if requireRoot && !SameCheckout(top, repo) {
		return "", "", fmt.Errorf("Git worktree root %q differs from checkout %q", top, repo)
	}
	entries, err := worktreeEntries(ctx, top)
	if err != nil {
		return head, "", err
	}
	root, err := os.OpenRoot(top)
	if err != nil {
		return head, "", err
	}
	defer root.Close()
	h := sha256.New()
	buf := make([]byte, 32*1024)
	dirs := make(map[string]bool)
	links := make(map[string]string)
	// Hash each eligible path exactly once, independently of its staging state.
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if err := checkParents(root, name, dirs); err != nil {
			return head, "", err
		}
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) && !entries[name] {
			delete(entries, name) // Unstaged deletion.
			continue
		}
		if err != nil {
			return head, "", err
		}
		switch {
		case entries[name]:
			if !info.IsDir() {
				return head, "", fmt.Errorf("submodule %q is not a directory", name)
			}
			commit, tree, err := source(ctx, filepath.Join(top, name), depth+1, remaining, true)
			if err != nil {
				return head, "", fmt.Errorf("submodule %q: %w", name, err)
			}
			fmt.Fprintf(h, "%s\x00gitlink %s %s\x00", name, commit, tree)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return head, "", err
			}
			rel := filepath.ToSlash(target)
			if filepath.VolumeName(target) != "" || path.IsAbs(rel) || path.Clean(rel) != strings.TrimPrefix(rel, "./") {
				return head, "", fmt.Errorf("cannot verify link %q", name)
			}
			links[name] = path.Join(path.Dir(name), rel)
			fmt.Fprintf(h, "%s\x00link %s\x00", name, target)
		case info.Mode().IsRegular():
			if err := hashFile(root, name, info, h, buf); err != nil {
				return head, "", fmt.Errorf("identify worktree file %q: %w", name, err)
			}
		default:
			return head, "", fmt.Errorf("unsupported file mode %s for %q", info.Mode(), name)
		}
	}
	if err := verifyLinks(entries, dirs, links); err != nil {
		return head, "", err
	}
	return head, fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Resolve links only in the set of paths already hashed. Never open a
// link target, which might lead outside the checkout or into ignored data.
func verifyLinks(entries, dirs map[string]bool, links map[string]string) error {
	for name, target := range links {
		for range 32 {
			if links[target] == "" {
				break
			}
			target = links[target]
		}
		if _, visible := entries[target]; (!visible && !dirs[target]) || links[target] != "" {
			return fmt.Errorf("link %q has no verifiable worktree target", name)
		}
	}
	return nil
}

func gitOutput(ctx context.Context, repo string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1")
	return cmd.Output()
}

// worktreeEntries marks gitlinks separately so a missing submodule cannot
// look like a deleted file. Keep raw untracked names separate from index data.
func worktreeEntries(ctx context.Context, top string) (map[string]bool, error) {
	entries := make(map[string]bool)
	tracked, err := gitOutput(ctx, top, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, fmt.Errorf("list index: %w", err)
	}
	for _, entry := range bytes.Split(tracked, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, ok := strings.Cut(string(entry), "\t")
		if !ok || !strings.HasSuffix(meta, " 0") {
			return nil, fmt.Errorf("cannot identify unmerged index entry %q", name)
		}
		entries[name] = strings.HasPrefix(meta, "160000 ")
	}
	others, err := gitOutput(ctx, top, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	for _, name := range bytes.Split(others, []byte{0}) {
		if len(name) > 0 {
			entries[string(name)] = false
		}
	}
	return entries, nil
}

// A cached child can remain in Git after a directory becomes a symlink.
func checkParents(root *os.Root, name string, dirs map[string]bool) error {
	if !filepath.IsLocal(name) || path.Clean(name) != name {
		return fmt.Errorf("cannot verify worktree path %q", name)
	}
	dir := ""
	for part := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(part, ".git") {
			return fmt.Errorf("cannot include Git metadata in worktree path %q", name)
		}
		dir = path.Join(dir, part)
		if dir == name || dirs[dir] {
			continue
		}
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !info.IsDir() {
			return fmt.Errorf("cannot verify worktree directory %q", dir)
		}
		dirs[dir] = true
	}
	return nil
}

func hashFile(root *os.Root, name string, info os.FileInfo, dst io.Writer, buf []byte) error {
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
