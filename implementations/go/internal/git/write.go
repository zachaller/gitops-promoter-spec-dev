package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---- conflicts (GIT-55, GIT-56) -----------------------------------------------------------------------------------

var (
	conflictMu    sync.Mutex
	conflictCache = map[string]bool{}
)

func (r *Repo) hasConflict(ctx context.Context, activeBranch, proposedBranch string) (bool, error) {
	aTip, err := r.branchTip(ctx, activeBranch)
	if err != nil {
		return false, err
	}
	pTip, err := r.branchTip(ctx, proposedBranch)
	if err != nil {
		return false, err
	}
	key := r.acc.URL + "\x00" + aTip + "\x00" + pTip
	conflictMu.Lock()
	v, ok := conflictCache[key]
	conflictMu.Unlock()
	if ok {
		return v, nil
	}
	wrap := func(err error) error {
		return fmt.Errorf("failed to run merge-tree for branches %q and %q: %w", activeBranch, proposedBranch, err)
	}
	conflict := false
	if _, err := r.git(ctx, nil, "merge-base", aTip, pTip); err != nil {
		if exitCode(err) != 1 {
			return false, wrap(err)
		}
		conflict = true // unrelated histories
	} else {
		_, err := r.git(ctx, nil, "merge-tree", "--write-tree", "--no-messages", aTip, pTip)
		switch {
		case err == nil:
		case exitCode(err) == 1:
			conflict = true
		default:
			return false, wrap(err)
		}
	}
	conflictMu.Lock()
	if len(conflictCache) > 4096 {
		conflictCache = map[string]bool{}
	}
	conflictCache[key] = conflict
	conflictMu.Unlock()
	return conflict, nil
}

// ---- trees ------------------------------------------------------------------------------------------------------

type treeEntry struct{ mode, typ, oid, path string }

func (r *Repo) lsTree(ctx context.Context, rev string, pathspec ...string) ([]treeEntry, error) {
	args := append([]string{"ls-tree", "-r", "-z", "--full-tree", rev, "--"}, pathspec...)
	out, err := r.git(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var res []treeEntry
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			return nil, errors.New("git ls-tree: malformed output")
		}
		f := strings.Fields(rec[:tab])
		if len(f) != 3 {
			return nil, errors.New("git ls-tree: malformed output")
		}
		res = append(res, treeEntry{mode: f[0], typ: f[1], oid: f[2], path: rec[tab+1:]})
	}
	return res, nil
}

func under(p, prefix string) bool { return p == prefix || strings.HasPrefix(p, prefix+"/") }

// spliceTree returns base's tree with the subtree at x replaced by src's subtree at x (removed if src has none).
// x == "" returns src's tree.
func (r *Repo) spliceTree(ctx context.Context, base, src, x string) (string, error) {
	x = treePath(x)
	if x == "" {
		return r.revParse(ctx, src+"^{tree}")
	}
	baseEntries, err := r.lsTree(ctx, base)
	if err != nil {
		return "", err
	}
	srcEntries, err := r.lsTree(ctx, src, x)
	if err != nil {
		return "", err
	}
	var in bytes.Buffer
	for _, e := range baseEntries {
		if !under(e.path, x) {
			fmt.Fprintf(&in, "%s %s\t%s\x00", e.mode, e.oid, e.path)
		}
	}
	for _, e := range srcEntries {
		if under(e.path, x) {
			fmt.Fprintf(&in, "%s %s\t%s\x00", e.mode, e.oid, e.path)
		}
	}
	idx := filepath.Join(r.dir, fmt.Sprintf("promoter-index-%d-%d", time.Now().UnixNano(), rand.Int63()))
	defer os.Remove(idx)
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := r.gitEnv(ctx, in.Bytes(), env, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	out, err := r.gitEnv(ctx, nil, env, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *Repo) commitTree(ctx context.Context, tree string, parents []string, message string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := r.git(ctx, []byte(message), args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ---- conflict resolution (GIT-60 to GIT-62) ---------------------------------------------------------------------

func (r *Repo) resolveConflict(ctx context.Context, activeBranch, proposedBranch, activePath string) error {
	aTip, err := r.branchTip(ctx, activeBranch)
	if err != nil {
		return err
	}
	pTip, err := r.branchTip(ctx, proposedBranch)
	if err != nil {
		return err
	}
	var tree, msg string
	if treePath(activePath) == "" {
		tree, err = r.revParse(ctx, pTip+"^{tree}")
		msg = fmt.Sprintf("Merge %s into %s (ours)\n", activeBranch, proposedBranch)
	} else {
		tree, err = r.spliceTree(ctx, aTip, pTip, activePath)
		msg = fmt.Sprintf("Resolve conflicts for %s\n", activePath)
	}
	if err != nil {
		return err
	}
	c, err := r.commitTree(ctx, tree, []string{pTip, aTip}, msg)
	if err != nil {
		return err
	}
	if _, err := r.git(ctx, nil, "push", "-q", "--no-verify", r.acc.URL, c+":refs/heads/"+proposedBranch); err != nil {
		return fmt.Errorf("failed to push merged branch %q: %w", proposedBranch, err)
	}
	_, _ = r.git(ctx, nil, "update-ref", branchRef(proposedBranch), c)
	return nil
}

// ---- writing history notes (GIT-53) -------------------------------------------------------------------------------

func isRejection(err error) bool {
	s := err.Error()
	for _, p := range []string{"[rejected]", "remote rejected", "non-fast-forward", "fetch first", "cannot lock ref", "stale info", "failed to update ref", "[remote rejected]"} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// writeNote implements GIT-53 for commit c. build is called after each fetch of the server's notes ref (the
// local refs/notes/promoter.history then equals the server's); it returns the note text, or skip=true.
func (r *Repo) writeNote(ctx context.Context, c string, build func() (note string, skip bool, err error)) (bool, error) {
	if err := r.remote(); err != nil {
		return false, err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			d := 100*time.Millisecond + time.Duration(rand.Int63n(int64(400*time.Millisecond)))
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(d):
			}
		}
		server, err := r.syncNotes(ctx, notesHistory)
		if err != nil {
			return false, fmt.Errorf("failed to fetch git notes: %w", err)
		}
		note, skip, err := build()
		if err != nil || skip {
			return false, err
		}
		if base, ok := server[notesHistory]; ok {
			_, err = r.git(ctx, nil, "update-ref", notesWork, base)
		} else {
			_, err = r.git(ctx, nil, "update-ref", "-d", notesWork)
		}
		if err != nil {
			return false, err
		}
		out, err := r.git(ctx, []byte(note), "hash-object", "-w", "--stdin")
		if err != nil {
			return false, err
		}
		blob := strings.TrimSpace(string(out))
		if _, err := r.git(ctx, nil, "notes", "--ref="+notesWork, "add", "-f", "-C", blob, c); err != nil {
			return false, err
		}
		work, err := r.revParse(ctx, notesWork)
		if err != nil {
			return false, err
		}
		_, err = r.git(ctx, nil, "push", "-q", "--no-verify", r.acc.URL, work+":"+notesHistory)
		if err == nil {
			_, _ = r.git(ctx, nil, "update-ref", notesHistory, work)
			return true, nil
		}
		lastErr = err
		if !isRejection(err) {
			break
		}
	}
	return false, fmt.Errorf("failed to push git note to %s: %w", notesHistory, lastErr)
}

func rfc3339(t time.Time) string { return t.Format(time.RFC3339) }

func (r *Repo) writeHistoryNote(ctx context.Context, mergeSha, message, activePath string) (WriteNoteResult, error) {
	var res WriteNoteResult
	if err := r.ensureCommit(ctx, mergeSha); err != nil {
		return res, err
	}
	t := TrailerMap(ParseTrailers(message))
	if len(t) == 0 {
		return res, nil
	}
	m, err := r.commit(ctx, mergeSha)
	if err != nil {
		return res, err
	}
	if _, ok := t[TrailerPullRequestMergeTime]; !ok {
		t[TrailerPullRequestMergeTime] = []string{rfc3339(m.committed)}
	}
	d, err := r.drySHAOf(ctx, m.sha, activePath)
	if err != nil {
		return res, err
	}
	if d != "" && d != First(t, TrailerShaDryProposed) {
		res.Mismatch, res.OldDry, res.NewDry = true, First(t, TrailerShaDryProposed), d
		t[TrailerShaDryProposed] = []string{d}
		if len(m.parents) >= 2 {
			t[TrailerShaHydratedProposed] = []string{m.parents[1]}
		}
		t[TrailerSnapshotMismatch] = []string{"true"}
	}
	note := EncodeHistoryNote(t)
	written, err := r.writeNote(ctx, m.sha, func() (string, bool, error) {
		_, present, err := r.history(ctx, m.sha)
		if err != nil {
			return "", false, err
		}
		return note, present, nil
	})
	if err != nil {
		return WriteNoteResult{}, err
	}
	if !written {
		return WriteNoteResult{}, nil
	}
	res.Written = true
	return res, nil
}

// ---- restore (GIT-70, GIT-71, GIT-75) ------------------------------------------------------------------------------

func (r *Repo) firstParentDry(ctx context.Context, sha, activePath string) (string, error) {
	e, err := r.commit(ctx, sha)
	if err != nil {
		return "", err
	}
	if len(e.parents) == 0 {
		return "", nil
	}
	return r.drySHAOf(ctx, e.parents[0], activePath)
}

func (r *Repo) restore(ctx context.Context, activeBranch, activePath, target string) (RestoreResult, error) {
	var res RestoreResult
	t0, err := r.branchTip(ctx, activeBranch)
	if err != nil {
		return res, err
	}
	if _, err := r.fetchNotes(ctx); err != nil {
		return res, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	if err := checkRev(target); err != nil {
		return res, fmt.Errorf("%q is not a commit in the history of active branch %q: %w", target, activeBranch, err)
	}
	rSha, err := r.revParse(ctx, target+"^{commit}")
	if err != nil {
		return res, fmt.Errorf("%q is not a commit in the history of active branch %q: %w", target, activeBranch, err)
	}
	if rSha != t0 {
		ok, err := r.isAncestor(ctx, rSha, t0)
		if err != nil {
			return res, err
		}
		if !ok {
			return res, fmt.Errorf("commit %q is not in the history of active branch %q; only a version that was on the active branch can be restored", target, activeBranch)
		}
	}
	var wanted string
	if treePath(activePath) == "" {
		wanted, err = r.revParse(ctx, rSha+"^{tree}")
	} else {
		wanted, err = r.spliceTree(ctx, t0, rSha, activePath)
	}
	if err != nil {
		return res, err
	}
	t0Tree, err := r.revParse(ctx, t0+"^{tree}")
	if err != nil {
		return res, err
	}
	if t0Tree == wanted {
		h, err := r.historyOrTrailers(ctx, t0)
		if err != nil {
			return res, err
		}
		if First(h, TrailerRestoredFrom) == rSha || (First(h, TrailerRestoredFrom) != "" && First(h, TrailerRestoredFrom) == target) {
			note, present, err := r.history(ctx, t0)
			if err != nil {
				return res, err
			}
			if present {
				if _, ok := note[TrailerRestoreUnblockedAt]; ok {
					return res, fmt.Errorf("active tip %q already restores %q and carries Promoter-restore-unblocked-at; it cannot be restored again until the active branch moves", t0, target)
				}
			}
			blocked, err := r.firstParentDry(ctx, t0, activePath)
			if err != nil {
				return res, err
			}
			return RestoreResult{ActiveSha: t0, BlockedDrySha: blocked, Repeat: true}, nil
		}
		return RestoreResult{ActiveSha: t0, Unchanged: true}, nil
	}
	rHist, err := r.historyOrTrailers(ctx, rSha)
	if err != nil {
		return res, err
	}
	if len(rHist[TrailerRestoredFrom]) > 0 {
		return res, fmt.Errorf("commit %q carries Promoter-restored-from and cannot be restored to", target)
	}
	rCommit, err := r.commit(ctx, rSha)
	if err != nil {
		return res, err
	}
	trailers := ParseTrailers(rCommit.message)
	sort.SliceStable(trailers, func(i, j int) bool { return trailers[i].Key < trailers[j].Key })
	var msg strings.Builder
	fmt.Fprintf(&msg, "Restore %s to %s\n\n", activeBranch, shortSHA(rSha))
	for _, t := range trailers {
		if t.Key == TrailerRestoredFrom {
			continue
		}
		fmt.Fprintf(&msg, "%s: %s\n", t.Key, t.Value)
	}
	fmt.Fprintf(&msg, "%s: %s\n", TrailerRestoredFrom, rSha)
	s, err := r.commitTree(ctx, wanted, []string{t0}, msg.String())
	if err != nil {
		return res, err
	}
	note := copyMap(rHist)
	note[TrailerRestoredFrom] = []string{rSha}
	noteText := EncodeHistoryNote(note)
	if _, err := r.writeNote(ctx, s, func() (string, bool, error) { return noteText, false, nil }); err != nil {
		return res, err
	}
	if _, err := r.git(ctx, nil, "push", "-q", "--no-verify", "--force-with-lease=refs/heads/"+activeBranch+":"+t0, r.acc.URL, s+":refs/heads/"+activeBranch); err != nil {
		return res, fmt.Errorf("failed to push %s to %q: %w", s, activeBranch, err)
	}
	_, _ = r.git(ctx, nil, "update-ref", branchRef(activeBranch), s)
	blocked, err := r.drySHAOf(ctx, t0, activePath)
	if err != nil {
		return res, err
	}
	return RestoreResult{ActiveSha: s, BlockedDrySha: blocked}, nil
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func (r *Repo) getRestoreState(ctx context.Context, sha, activePath string) (RestoreState, error) {
	var st RestoreState
	h, err := r.historyOrTrailers(ctx, sha)
	if err != nil {
		return st, err
	}
	from := First(h, TrailerRestoredFrom)
	if len(h[TrailerRestoredFrom]) == 0 {
		return st, nil
	}
	st.IsRestore, st.RestoredFrom = true, from
	note, present, err := r.history(ctx, sha)
	if err != nil {
		return st, err
	}
	if present {
		_, st.Unblocked = note[TrailerRestoreUnblockedAt]
	}
	st.BlockedDrySha, err = r.firstParentDry(ctx, resolveRev(sha), activePath)
	if err != nil {
		return st, err
	}
	return st, nil
}

func (r *Repo) unblock(ctx context.Context, sha string, t time.Time) (bool, error) {
	sha = resolveRev(sha)
	if err := r.ensureCommit(ctx, sha); err != nil {
		return false, err
	}
	full, err := r.revParse(ctx, sha+"^{commit}")
	if err != nil {
		return false, err
	}
	stamp := rfc3339(t.UTC())
	isRestore := false
	_, err = r.writeNote(ctx, full, func() (string, bool, error) {
		h, err := r.historyOrTrailers(ctx, full)
		if err != nil {
			return "", false, err
		}
		if len(h[TrailerRestoredFrom]) == 0 {
			return "", true, nil
		}
		isRestore = true
		note, present, err := r.history(ctx, full)
		if err != nil {
			return "", false, err
		}
		if present {
			if _, ok := note[TrailerRestoreUnblockedAt]; ok {
				return "", true, nil
			}
		}
		m := copyMap(h)
		m[TrailerRestoreUnblockedAt] = []string{stamp}
		return EncodeHistoryNote(m), false, nil
	})
	if err != nil {
		return false, err
	}
	return isRestore, nil
}
