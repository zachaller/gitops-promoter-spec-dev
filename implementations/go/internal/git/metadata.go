package git

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

func metav1Time(t time.Time) metav1.Time { return metav1.NewTime(t) }

// metadataPath is GIT-20's path.
func metadataPath(activePath string) string {
	if activePath == "" {
		return "hydrator.metadata"
	}
	return path.Join(activePath, "hydrator.metadata")
}

// treePath turns a path into a git tree path (no leading "/", no "./").
func treePath(p string) string {
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

type metaCommit struct {
	Sha     string      `json:"sha"`
	RepoURL string      `json:"repoURL"`
	Author  string      `json:"author"`
	Date    metav1.Time `json:"date"`
	Subject string      `json:"subject"`
	Body    string      `json:"body"`
}

type metaReference struct {
	Commit *metaCommit `json:"commit"`
}

// metadataFile is the GIT-21 shape.
type metadataFile struct {
	DrySha     string          `json:"drySha"`
	RepoURL    string          `json:"repoURL"`
	Author     string          `json:"author"`
	Date       metav1.Time     `json:"date"`
	Subject    string          `json:"subject"`
	Body       string          `json:"body"`
	References []metaReference `json:"references"`
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// readMetadataFile reads sha's metadata file. found=false when sha has no such file; error on unknown commit
// or malformed content (GIT-23 text).
func (r *Repo) readMetadataFile(ctx context.Context, sha, activePath string) (*metadataFile, bool, error) {
	if err := r.ensureCommit(ctx, sha); err != nil {
		return nil, false, err
	}
	p := metadataPath(activePath)
	objs, err := r.catBatch(ctx, sha+":"+treePath(p))
	if err != nil {
		return nil, false, err
	}
	if !objs[0].found || objs[0].typ != "blob" {
		return nil, false, nil
	}
	var m metadataFile
	if err := json.Unmarshal(objs[0].data, &m); err != nil {
		return nil, true, fmt.Errorf("could not unmarshal metadata file %q at revision %q: %w", p, sha, err)
	}
	return &m, true, nil
}

func (r *Repo) dryMetadata(ctx context.Context, sha, activePath string) (*v1alpha1.CommitShaState, bool, error) {
	m, found, err := r.readMetadataFile(ctx, sha, activePath)
	if err != nil {
		return nil, found, err
	}
	if !found {
		return &v1alpha1.CommitShaState{}, false, nil
	}
	out := &v1alpha1.CommitShaState{
		Sha:        m.DrySha,
		CommitTime: m.Date,
		RepoURL:    r.acc.WebURL,
		Author:     m.Author,
		Subject:    m.Subject,
		Body:       m.Body,
	}
	for _, ref := range m.References {
		rr := v1alpha1.RevisionReference{}
		if ref.Commit != nil {
			c := &v1alpha1.CommitMetadata{
				Author:  ref.Commit.Author,
				Body:    ref.Commit.Body,
				Date:    ref.Commit.Date,
				RepoURL: ref.Commit.RepoURL,
				Sha:     ref.Commit.Sha,
				Subject: ref.Commit.Subject,
			}
			if !hexSHA.MatchString(c.Sha) {
				c.Sha = ""
			}
			if c.RepoURL != "" && !isHTTPURL(c.RepoURL) {
				c.RepoURL = ""
			}
			rr.Commit = c
		}
		out.References = append(out.References, rr)
	}
	return out, true, nil
}

// drySHAOf is the drySha of sha's metadata file; "" when absent or malformed (lenient readers: GIT-52 step 4,
// GIT-70, GIT-71). Unknown commits and other read failures are errors.
func (r *Repo) drySHAOf(ctx context.Context, sha, activePath string) (string, error) {
	m, found, err := r.readMetadataFile(ctx, sha, activePath)
	if err != nil {
		if found {
			return "", nil // malformed file
		}
		return "", err
	}
	if !found {
		return "", nil
	}
	return m.DrySha, nil
}

// ---- hydrator notes (GIT-41, GIT-42) ---------------------------------------------------------------------------

type lenientNote struct {
	RepoURL    string            `json:"repoURL"`
	DrySha     string            `json:"drySha"`
	Author     string            `json:"author"`
	Date       json.RawMessage   `json:"date"`
	Subject    string            `json:"subject"`
	Body       string            `json:"body"`
	References []json.RawMessage `json:"references"`
}

func parseHydratorNote(text string) *v1alpha1.HydratorMetadata {
	var n lenientNote
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &n); err != nil {
		return nil
	}
	h := &v1alpha1.HydratorMetadata{RepoURL: n.RepoURL, DrySha: n.DrySha, Author: n.Author, Subject: n.Subject, Body: n.Body}
	if len(n.Date) > 0 {
		var t metav1.Time
		if json.Unmarshal(n.Date, &t) == nil {
			h.Date = t
		}
	}
	for _, raw := range n.References {
		var ref metaReference
		if json.Unmarshal(raw, &ref) == nil {
			rr := v1alpha1.RevisionReference{}
			if ref.Commit != nil {
				rr.Commit = &v1alpha1.CommitMetadata{Author: ref.Commit.Author, Body: ref.Commit.Body, Date: ref.Commit.Date,
					RepoURL: ref.Commit.RepoURL, Sha: ref.Commit.Sha, Subject: ref.Commit.Subject}
			}
			h.References = append(h.References, rr)
		}
	}
	return h
}

func (r *Repo) hydratorNote(ctx context.Context, tip, expectedDrySha string) (*v1alpha1.HydratorMetadata, error) {
	tip = resolveRev(tip)
	if err := r.ensureCommit(ctx, tip); err != nil {
		return nil, err
	}
	notes, err := r.notesMap(ctx, notesHydrator)
	if err != nil {
		return nil, err
	}
	out, err := r.git(ctx, nil, "rev-list", "--first-parent", "-n", "32", "--end-of-options", tip, "--")
	if err != nil {
		return nil, err
	}
	chain := strings.Fields(string(out))
	if len(chain) == 0 {
		return nil, nil
	}
	read := func(sha string) (*v1alpha1.HydratorMetadata, error) {
		blob, ok := notes[sha]
		if !ok {
			return nil, nil
		}
		objs, err := r.catBatch(ctx, blob)
		if err != nil {
			return nil, err
		}
		if !objs[0].found {
			return nil, nil
		}
		return parseHydratorNote(string(objs[0].data)), nil
	}
	n, err := read(chain[0])
	if err != nil || n != nil {
		return n, err
	}
	if expectedDrySha == "" {
		return nil, nil
	}
	for _, sha := range chain[1:] {
		n, err := read(sha)
		if err != nil {
			return nil, err
		}
		if n != nil && n.DrySha == expectedDrySha {
			return n, nil
		}
	}
	return nil, nil
}

// ---- promotion history (GIT-50, GIT-51) -------------------------------------------------------------------------

func parseHistoryNote(text string) (map[string][]string, bool) {
	t := strings.TrimSpace(text)
	if t == "" {
		return nil, false
	}
	var m map[string][]string
	if err := json.Unmarshal([]byte(t), &m); err != nil || len(m) == 0 {
		return nil, false
	}
	for k, v := range m {
		if v == nil {
			m[k] = []string{}
		}
	}
	return m, true
}

func (r *Repo) history(ctx context.Context, sha string) (map[string][]string, bool, error) {
	sha = resolveRev(sha)
	if err := r.ensureCommit(ctx, sha); err != nil {
		return nil, false, err
	}
	text, ok, err := r.readNote(ctx, notesHistory, sha)
	if err != nil || !ok {
		return nil, false, err
	}
	m, present := parseHistoryNote(text)
	return m, present, nil
}

func (r *Repo) historyOrTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	m, present, err := r.history(ctx, sha)
	if err != nil {
		return nil, err
	}
	if present {
		return m, nil
	}
	e, err := r.commit(ctx, resolveRev(sha))
	if err != nil {
		return nil, err
	}
	return TrailerMap(ParseTrailers(e.message)), nil
}

func copyMap(m map[string][]string) map[string][]string {
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = append([]string{}, v...)
	}
	return out
}
