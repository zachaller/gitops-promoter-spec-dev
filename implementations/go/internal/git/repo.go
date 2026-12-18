package git

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

const (
	notesHydrator = "refs/notes/hydrator.metadata"
	notesHistory  = "refs/notes/promoter.history"
	notesWork     = "refs/notes/promoter-work"
)

var hexSHA = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)

// localState is per local copy (directory), shared by successive handles of one identity.
type localState struct {
	notesCache map[string]notesEntry // notes ref name -> map for one notes commit
}

type notesEntry struct {
	commit string
	notes  map[string]string // annotated object -> note blob
}

type managerState struct {
	mu      sync.Mutex
	baseDir string
	locks   map[string]chan struct{}
	states  map[string]*localState
}

var mstate managerState

func (m *Manager) baseDir() (string, error) {
	mstate.mu.Lock()
	defer mstate.mu.Unlock()
	if mstate.baseDir != "" {
		return mstate.baseDir, nil
	}
	dir := ""
	if m.rt != nil && m.rt.GitWorkDir != "" {
		dir = m.rt.GitWorkDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	} else {
		d, err := os.MkdirTemp("", "promoter-git-")
		if err != nil {
			return "", err
		}
		dir = d
	}
	mstate.baseDir = dir
	return dir, nil
}

func (m *Manager) lock(ctx context.Context, identity string) (func(), error) {
	mstate.mu.Lock()
	if mstate.locks == nil {
		mstate.locks = map[string]chan struct{}{}
	}
	ch, ok := mstate.locks[identity]
	if !ok {
		ch = make(chan struct{}, 1)
		mstate.locks[identity] = ch
	}
	mstate.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-ch }) }, nil
}

func (m *Manager) open(ctx context.Context, acc *Access, identity string) (*Repo, error) {
	if acc == nil {
		return nil, errors.New("no git access")
	}
	if acc.Err != nil {
		return nil, acc.Err
	}
	base, err := m.baseDir()
	if err != nil {
		return nil, fmt.Errorf("failed to create git work directory: %w", err)
	}
	release, err := m.lock(ctx, identity)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(identity + "\x00" + acc.URL))
	dir := filepath.Join(base, hex.EncodeToString(sum[:12]))
	r := &Repo{acc: acc, dir: dir, env: buildEnv(acc), release: release}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			release()
			return nil, err
		}
		if _, err := r.git(ctx, nil, "init", "--bare", "-q", dir); err != nil {
			release()
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("failed to initialise local repository: %w", err)
		}
	}
	mstate.mu.Lock()
	if mstate.states == nil {
		mstate.states = map[string]*localState{}
	}
	st := mstate.states[dir]
	if st == nil {
		st = &localState{notesCache: map[string]notesEntry{}}
		mstate.states[dir] = st
	}
	mstate.mu.Unlock()
	r.state = st
	return r, nil
}

func (r *Repo) close() {
	if r.release != nil {
		r.release()
	}
}

func (r *Repo) git(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return runGit(ctx, r.dir, r.env, stdin, nil, args...)
}

func (r *Repo) gitEnv(ctx context.Context, stdin []byte, extra []string, args ...string) ([]byte, error) {
	return runGit(ctx, r.dir, r.env, stdin, extra, args...)
}

func (r *Repo) remote() error {
	if r.acc == nil {
		return errors.New("no git access")
	}
	return r.acc.Err
}

// checkRev refuses revisions that git could read as options.
func checkRev(rev string) error {
	if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\n\x00") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	return nil
}

// branchRef is the local ref holding the fetched tip of branch b (hex-encoded to avoid D/F conflicts).
func branchRef(b string) string { return "refs/promoter/branches/" + hex.EncodeToString([]byte(b)) }

// resolveRev maps "origin/<branch>" to the fetched tip of <branch>.
func resolveRev(rev string) string {
	if strings.HasPrefix(rev, "origin/") && !hexSHA.MatchString(rev) {
		return branchRef(strings.TrimPrefix(rev, "origin/"))
	}
	return rev
}

func (r *Repo) revParse(ctx context.Context, rev string) (string, error) {
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "--end-of-options", rev)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *Repo) hasCommit(ctx context.Context, sha string) bool {
	_, err := r.git(ctx, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// ensureCommit makes sure sha is known locally, fetching it by ID from the server if needed.
func (r *Repo) ensureCommit(ctx context.Context, sha string) error {
	if err := checkRev(sha); err != nil {
		return err
	}
	if r.hasCommit(ctx, sha) {
		return nil
	}
	if hexSHA.MatchString(sha) && r.remote() == nil {
		_, _ = r.git(ctx, nil, "fetch", "-q", "--no-tags", "--no-write-fetch-head", r.acc.URL, sha)
		if r.hasCommit(ctx, sha) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrUnknownCommit, sha)
}

// ---- branches (GIT-12 to GIT-14) ------------------------------------------------------------------------------

func (r *Repo) branchTip(ctx context.Context, branch string) (string, error) {
	if err := r.remote(); err != nil {
		return "", err
	}
	if branch == "" || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	ref := branchRef(branch)
	if _, err := r.git(ctx, nil, "fetch", "-q", "--no-tags", "--no-write-fetch-head", r.acc.URL, "+refs/heads/"+branch+":"+ref); err != nil {
		return "", err
	}
	return r.revParse(ctx, ref+"^{commit}")
}

func (r *Repo) lsRemote(ctx context.Context, refs ...string) (map[string]string, error) {
	if err := r.remote(); err != nil {
		return nil, err
	}
	args := append([]string{"ls-remote", r.acc.URL}, refs...)
	out, err := r.git(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, ref := range refs {
		want[ref] = true
	}
	res := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), "\t", 2)
		if len(f) == 2 && want[f[1]] {
			res[f[1]] = f[0]
		}
	}
	return res, nil
}

func (r *Repo) branchTips(ctx context.Context, branches []string) (map[string]string, error) {
	refs := make([]string, 0, len(branches))
	for _, b := range branches {
		refs = append(refs, "refs/heads/"+b)
	}
	got, err := r.lsRemote(ctx, refs...)
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	var missing []string
	for _, b := range branches {
		if sha, ok := got["refs/heads/"+b]; ok {
			res[b] = sha
		} else {
			missing = append(missing, b)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing branches: [%s] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)", strings.Join(missing, ", "))
	}
	return res, nil
}

// ---- notes (GIT-40 to GIT-43, GIT-50 to GIT-53) --------------------------------------------------------------------

// syncNotes brings the local copies of the given notes refs to the server's state (absent -> deleted locally).
func (r *Repo) syncNotes(ctx context.Context, refs ...string) (map[string]string, error) {
	server, err := r.lsRemote(ctx, refs...)
	if err != nil {
		return nil, err
	}
	var fetch []string
	for _, ref := range refs {
		sha, ok := server[ref]
		if !ok {
			if _, err := r.revParse(ctx, ref); err == nil {
				if _, err := r.git(ctx, nil, "update-ref", "-d", ref); err != nil {
					return nil, err
				}
			}
			continue
		}
		local, err := r.revParse(ctx, ref)
		if err == nil && local == sha {
			continue
		}
		if r.hasCommit(ctx, sha) {
			if _, err := r.git(ctx, nil, "update-ref", ref, sha); err != nil {
				return nil, err
			}
			continue
		}
		fetch = append(fetch, "+"+ref+":"+ref)
	}
	if len(fetch) > 0 {
		args := append([]string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", r.acc.URL}, fetch...)
		if _, err := r.git(ctx, nil, args...); err != nil {
			return nil, err
		}
	}
	return server, nil
}

func (r *Repo) fetchNotes(ctx context.Context) (string, error) {
	server, err := r.syncNotes(ctx, notesHydrator, notesHistory)
	if err != nil {
		return "", err
	}
	return server[notesHistory], nil
}

// notesMap returns annotated object -> note blob for the local notes ref (empty when absent).
func (r *Repo) notesMap(ctx context.Context, ref string) (map[string]string, error) {
	commit, err := r.revParse(ctx, ref+"^{commit}")
	if err != nil {
		return map[string]string{}, nil
	}
	if e, ok := r.state.notesCache[ref]; ok && e.commit == commit {
		return e.notes, nil
	}
	out, err := r.git(ctx, nil, "notes", "--ref="+ref, "list")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			m[f[1]] = f[0]
		}
	}
	r.state.notesCache[ref] = notesEntry{commit: commit, notes: m}
	return m, nil
}

// readNote returns the note text on sha under ref ("" , false when none).
func (r *Repo) readNote(ctx context.Context, ref, sha string) (string, bool, error) {
	m, err := r.notesMap(ctx, ref)
	if err != nil {
		return "", false, err
	}
	full := sha
	if !hexSHA.MatchString(sha) {
		if full, err = r.revParse(ctx, sha+"^{commit}"); err != nil {
			return "", false, err
		}
	}
	blob, ok := m[full]
	if !ok {
		return "", false, nil
	}
	objs, err := r.catBatch(ctx, blob)
	if err != nil {
		return "", false, err
	}
	if !objs[0].found {
		return "", false, nil
	}
	return string(objs[0].data), true, nil
}

// ---- object reads ---------------------------------------------------------------------------------------------

type object struct {
	found bool
	typ   string
	data  []byte
}

func (r *Repo) catBatch(ctx context.Context, queries ...string) ([]object, error) {
	var in bytes.Buffer
	for _, q := range queries {
		if strings.ContainsAny(q, "\n\x00") {
			return nil, fmt.Errorf("invalid object name %q", q)
		}
		in.WriteString(q + "\n")
	}
	out, err := r.git(ctx, in.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	res := make([]object, 0, len(queries))
	for range queries {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			return nil, errors.New("git cat-file: truncated output")
		}
		header := string(out[:nl])
		out = out[nl+1:]
		f := strings.Fields(header)
		if len(f) == 3 && !strings.HasSuffix(header, " missing") {
			size, err := strconv.Atoi(f[2])
			if err != nil || size > len(out) {
				return nil, errors.New("git cat-file: malformed output")
			}
			res = append(res, object{found: true, typ: f[1], data: append([]byte(nil), out[:size]...)})
			out = out[size:]
			if len(out) > 0 && out[0] == '\n' {
				out = out[1:]
			}
			continue
		}
		res = append(res, object{})
	}
	return res, nil
}

// ---- commit metadata (GIT-30) ---------------------------------------------------------------------------------

const logFormat = "%H%x1f%P%x1f%an%x1f%cI%x1f%s%x1f%b%x1f%B%x1e"

type logEntry struct {
	sha, author, subject, body, message string
	parents                             []string
	committed                           time.Time
}

func (r *Repo) log(ctx context.Context, args ...string) ([]logEntry, error) {
	all := append([]string{"log", "--no-color", "--no-decorate", "--format=" + logFormat}, args...)
	out, err := r.git(ctx, nil, all...)
	if err != nil {
		return nil, err
	}
	var res []logEntry
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x1f", 7)
		if len(f) != 7 {
			return nil, errors.New("git log: malformed output")
		}
		t, err := time.Parse(time.RFC3339, f[3])
		if err != nil {
			return nil, fmt.Errorf("git log: bad committer date %q", f[3])
		}
		e := logEntry{sha: f[0], author: f[2], committed: t, subject: f[4], body: strings.TrimSpace(f[5]), message: f[6]}
		if f[1] != "" {
			e.parents = strings.Fields(f[1])
		}
		res = append(res, e)
	}
	return res, nil
}

func (r *Repo) commit(ctx context.Context, sha string) (*logEntry, error) {
	if err := r.ensureCommit(ctx, sha); err != nil {
		return nil, err
	}
	es, err := r.log(ctx, "-1", "--end-of-options", sha, "--")
	if err != nil {
		return nil, err
	}
	if len(es) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrUnknownCommit, sha)
	}
	return &es[0], nil
}

func (r *Repo) commitMetadata(ctx context.Context, sha string) (*v1alpha1.CommitShaState, error) {
	e, err := r.commit(ctx, sha)
	if err != nil {
		return nil, err
	}
	return &v1alpha1.CommitShaState{
		Sha:        e.sha,
		CommitTime: metav1Time(e.committed),
		Author:     e.author,
		Subject:    e.subject,
		Body:       e.body,
	}, nil
}

func (r *Repo) firstParentLog(ctx context.Context, rev string, max int) ([]Commit, error) {
	rev = resolveRev(rev)
	if err := checkRev(rev); err != nil {
		return nil, err
	}
	if max <= 0 {
		return nil, nil
	}
	es, err := r.log(ctx, "--first-parent", "-n", strconv.Itoa(max), "--end-of-options", rev, "--")
	if err != nil {
		return nil, err
	}
	res := make([]Commit, 0, len(es))
	for _, e := range es {
		res = append(res, Commit{SHA: e.sha, Parents: e.parents, Message: e.message, AuthorName: e.author, CommitterTime: e.committed})
	}
	return res, nil
}

func (r *Repo) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	ancestor, descendant = resolveRev(ancestor), resolveRev(descendant)
	if err := r.ensureCommit(ctx, ancestor); err != nil {
		return false, err
	}
	if err := r.ensureCommit(ctx, descendant); err != nil {
		return false, err
	}
	_, err := r.git(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if exitCode(err) == 1 {
		return false, nil
	}
	return false, err
}
