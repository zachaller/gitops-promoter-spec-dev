package scm

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

// fake is the in-memory `fake` provider (scm.md: for unit tests of the original only; never used by the suite).
type fake struct {
	domain, owner, repo string
}

type fakePR struct {
	id                 int
	source, target     string
	title, description string
	state              string
	created            time.Time
	mergedAt           *time.Time
	mergedSHA          string
	labels             []string
}

var fakeStore = struct {
	sync.Mutex
	next     map[string]int
	prs      map[string]map[int]*fakePR
	statuses map[string]int
}{next: map[string]int{}, prs: map[string]map[int]*fakePR{}, statuses: map[string]int{}}

func (f *fake) key() string { return f.domain + "/" + f.owner + "/" + f.repo }

func (f *fake) get(id string) *fakePR {
	n, err := strconv.Atoi(id)
	if err != nil {
		return nil
	}
	return fakeStore.prs[f.key()][n]
}

func (f *fake) FindOpenPullRequest(_ context.Context, source, target string) (*OpenPullRequest, error) {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	var ids []int
	for id := range fakeStore.prs[f.key()] {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		p := fakeStore.prs[f.key()][id]
		if p.state == StateOpen && p.source == source && p.target == target {
			return &OpenPullRequest{ID: strconv.Itoa(id), CreatedAt: p.created, Labels: append([]string{}, p.labels...), LabelsReported: true}, nil
		}
	}
	return nil, nil
}

func (f *fake) GetPullRequest(_ context.Context, id string) (*PullRequestState, error) {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return nil, nil
	}
	return &PullRequestState{State: p.state, MergedTargetSHA: p.mergedSHA, MergedAt: p.mergedAt}, nil
}

func (f *fake) CreatePullRequest(_ context.Context, title, head, base, description string) (string, error) {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	for _, p := range fakeStore.prs[f.key()] {
		if p.state == StateOpen && p.source == head && p.target == base {
			return "", fmt.Errorf("a pull request already exists for %s", head)
		}
	}
	fakeStore.next[f.key()]++
	id := fakeStore.next[f.key()]
	if fakeStore.prs[f.key()] == nil {
		fakeStore.prs[f.key()] = map[int]*fakePR{}
	}
	fakeStore.prs[f.key()][id] = &fakePR{id: id, source: head, target: base, title: title, description: description, state: StateOpen, created: time.Now().UTC()}
	return strconv.Itoa(id), nil
}

func (f *fake) UpdatePullRequest(_ context.Context, id, title, description string) error {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return fmt.Errorf("pull request %s not found", id)
	}
	p.title, p.description = title, description
	return nil
}

func (f *fake) MergePullRequest(_ context.Context, id, message, expectedHeadSHA string) (string, error) {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return "", fmt.Errorf("pull request %s not found", id)
	}
	if p.state != StateOpen {
		return "", fmt.Errorf("pull request %s is not open", id)
	}
	now := time.Now().UTC()
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%s|%d", f.key(), id, expectedHeadSHA, now.UnixNano())))
	p.state, p.mergedAt, p.mergedSHA = StateMerged, &now, hex.EncodeToString(sum[:])
	return p.mergedSHA, nil
}

func (f *fake) ClosePullRequest(_ context.Context, id string) error {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return fmt.Errorf("pull request %s not found", id)
	}
	if p.state == StateOpen {
		p.state = StateClosed
	}
	return nil
}

func (f *fake) AddLabels(_ context.Context, id string, labels []string) error {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return fmt.Errorf("pull request %s not found", id)
	}
	for _, l := range labels {
		found := false
		for _, x := range p.labels {
			if x == l {
				found = true
			}
		}
		if !found {
			p.labels = append(p.labels, l)
		}
	}
	return nil
}

func (f *fake) RemoveLabels(_ context.Context, id string, labels []string) error {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	p := f.get(id)
	if p == nil {
		return nil
	}
	drop := map[string]bool{}
	for _, l := range labels {
		drop[l] = true
	}
	var keep []string
	for _, x := range p.labels {
		if !drop[x] {
			keep = append(keep, x)
		}
	}
	p.labels = keep
	return nil
}

func (f *fake) PullRequestURL(id string) string {
	return fmt.Sprintf("https://%s/%s/%s/pull/%s", f.domain, f.owner, f.repo, id)
}

func (f *fake) SetCommitStatus(_ context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	fakeStore.Lock()
	defer fakeStore.Unlock()
	k := f.key() + "|" + in.SHA + "|" + in.Name
	if _, ok := fakeStore.statuses[k]; !ok {
		fakeStore.statuses[k] = len(fakeStore.statuses) + 1
	}
	return CommitStatusResult{ID: strconv.Itoa(fakeStore.statuses[k]), SHA: in.SHA, Phase: in.Phase}, nil
}
