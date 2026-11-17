//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	gh "github.com/omarkohl/jip/internal/github"
	"github.com/omarkohl/jip/internal/jj"
)

func TestIntegration_CheckUpstreamArgs(t *testing.T) {
	checkJJ(t)
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)
	jjRun(t, repoDir, "bookmark", "set", "fork", "-r", "@-")
	remotes := map[string]string{"origin": "o", "upstream": "u", "fork": "f"}
	for _, tc := range []struct {
		cli     []string
		wantErr bool
	}{
		{[]string{"--upstream", "@-"}, false},
		{[]string{"--upstream", "fork"}, false},
		{[]string{"fork", "--upstream"}, false},
		{[]string{"--upstream=upstream", "fork"}, false},
		{[]string{"--upstream", "--", "fork"}, false},
		{[]string{"--upstream", "origin"}, true},
		{[]string{"--upstream", "https://github.com/a/b.git"}, true},
		{[]string{"--upstream", "git@github.com:a/b.git"}, true},
		{[]string{"--upstream", "main@origin"}, false},
		{[]string{"--upstream=fork", "origin"}, false},
	} {
		flags := newSendFlags()
		if err := flags.Parse(tc.cli); err != nil {
			t.Fatal(err)
		}
		upstream, _ := flags.GetString("upstream")
		err := checkUpstreamArgs(runner, upstream, flags.Args(), remotes)
		if (err != nil) != tc.wantErr {
			t.Errorf("%v: err = %v, wantErr %v", tc.cli, err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "--upstream=") {
			t.Errorf("error not actionable: %v", err)
		}
	}
}

// mockService implements gh.Service with in-memory state.
type mockService struct {
	mu        sync.Mutex
	prs       map[int]*gh.PRInfo
	comments  map[int][]string
	reviewers map[int][]string
	nextPR    int
	owner     string
	repo      string

	// Native stacked-PRs state. stacksEnabled mirrors the private-preview
	// gate; call counters let tests assert reconciliation behavior.
	stacksEnabled    bool
	stacks           map[int]*gh.Stack
	nextStack        int
	createStackCalls int
	addToStackCalls  int
	unstackCalls     int

	// remoteDir, when set, makes the mock mimic GitHub marking a PR merged
	// once its base branch on the remote contains its head.
	remoteDir string
}

// autoMergeLocked marks open PRs as merged when the remote base branch
// contains the head, as GitHub does. Caller must hold m.mu.
func (m *mockService) autoMergeLocked() {
	if m.remoteDir == "" {
		return
	}
	for _, pr := range m.prs {
		if pr.State != "OPEN" {
			continue
		}
		cmd := exec.Command("git", "-C", m.remoteDir, "merge-base", "--is-ancestor",
			"refs/heads/"+pr.HeadRefName, "refs/heads/"+pr.BaseRefName)
		if cmd.Run() == nil {
			pr.State = "MERGED"
		}
	}
}

func newMockService() *mockService {
	return &mockService{
		prs:       make(map[int]*gh.PRInfo),
		comments:  make(map[int][]string),
		reviewers: make(map[int][]string),
		nextPR:    1,
		owner:     "testowner",
		repo:      "testrepo",
		stacks:    make(map[int]*gh.Stack),
		nextStack: 1,
	}
}

func (m *mockService) Owner() string { return m.owner }
func (m *mockService) Repo() string  { return m.repo }

func (m *mockService) GetPR(number int) (*gh.PRInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pr := m.prs[number]
	if pr == nil {
		return nil, fmt.Errorf("PR #%d not found", number)
	}
	copy := *pr
	return &copy, nil
}

func (m *mockService) GetAuthenticatedUser() (string, error) {
	return "testuser", nil
}

func (m *mockService) CreatePR(head, base, title, body string, draft bool) (*gh.PRInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	num := m.nextPR
	m.nextPR++
	pr := &gh.PRInfo{
		Number:      num,
		State:       "OPEN",
		URL:         fmt.Sprintf("https://github.com/%s/%s/pull/%d", m.owner, m.repo, num),
		Title:       title,
		Body:        body,
		HeadRefName: head,
		BaseRefName: base,
		IsDraft:     draft,
	}
	m.prs[num] = pr
	return pr, nil
}

func (m *mockService) UpdatePR(number int, opts gh.UpdatePROpts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoMergeLocked()
	pr := m.prs[number]
	if pr != nil {
		if opts.Base != nil && pr.State != "OPEN" {
			return fmt.Errorf("422 Validation Failed: Cannot change the base branch of a closed pull request")
		}
		if opts.Title != nil {
			pr.Title = *opts.Title
		}
		if opts.Body != nil {
			pr.Body = *opts.Body
		}
		if opts.Base != nil {
			pr.BaseRefName = *opts.Base
		}
	}
	return nil
}

func (m *mockService) CommentOnPR(number int, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.comments[number] = append(m.comments[number], body)
	return nil
}

func (m *mockService) RequestReviewers(number int, reviewers []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reviewers[number] = append(m.reviewers[number], reviewers...)
	return nil
}

func (m *mockService) LookupPRsByBranch(branches []string) (map[string]*gh.PRInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoMergeLocked()
	result := make(map[string]*gh.PRInfo)
	for _, branch := range branches {
		for _, pr := range m.prs {
			if pr.HeadRefName == branch && pr.State == "OPEN" {
				copy := *pr
				result[branch] = &copy
				break
			}
		}
	}
	return result, nil
}

func (m *mockService) StacksEnabled() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stacksEnabled, nil
}

func (m *mockService) FindStackForPR(number int) (*gh.Stack, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range m.stacks {
		for _, p := range st.PullRequests {
			if p.Number == number {
				return st, nil
			}
		}
	}
	return nil, nil
}

// checkChained enforces the API's base-to-head chain requirement: each PR's
// base must be the head branch of the PR below it.
func (m *mockService) checkChained(below, above int) error {
	prBelow, prAbove := m.prs[below], m.prs[above]
	if prBelow == nil || prAbove == nil {
		return fmt.Errorf("unknown PR in stack request (#%d, #%d)", below, above)
	}
	if prAbove.BaseRefName != prBelow.HeadRefName {
		return fmt.Errorf("PR #%d base %q does not match PR #%d head %q",
			above, prAbove.BaseRefName, below, prBelow.HeadRefName)
	}
	return nil
}

func (m *mockService) CreateStack(prNumbers []int) (*gh.Stack, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createStackCalls++
	if len(prNumbers) < 2 {
		return nil, fmt.Errorf("a stack requires at least 2 PRs, got %d", len(prNumbers))
	}
	for i := 1; i < len(prNumbers); i++ {
		if err := m.checkChained(prNumbers[i-1], prNumbers[i]); err != nil {
			return nil, err
		}
	}
	st := &gh.Stack{
		Number: m.nextStack,
		Open:   true,
		Base:   gh.StackBase{Ref: m.prs[prNumbers[0]].BaseRefName},
	}
	m.nextStack++
	for _, n := range prNumbers {
		st.PullRequests = append(st.PullRequests, gh.StackPR{Number: n, State: "open"})
	}
	m.stacks[st.Number] = st
	return st, nil
}

func (m *mockService) AddToStack(stackNumber int, prNumbers []int) (*gh.Stack, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addToStackCalls++
	st := m.stacks[stackNumber]
	if st == nil {
		return nil, fmt.Errorf("no such stack #%d", stackNumber)
	}
	prev := st.PullRequests[len(st.PullRequests)-1].Number
	for _, n := range prNumbers {
		if err := m.checkChained(prev, n); err != nil {
			return nil, err
		}
		st.PullRequests = append(st.PullRequests, gh.StackPR{Number: n, State: "open"})
		prev = n
	}
	return st, nil
}

func (m *mockService) Unstack(stackNumber int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unstackCalls++
	if _, ok := m.stacks[stackNumber]; !ok {
		return false, fmt.Errorf("no such stack #%d", stackNumber)
	}
	delete(m.stacks, stackNumber)
	return true, nil
}

func TestIntegration_SendCreatesNewPRs(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create two changes.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: add feature A")
	writeAndCommit(t, repoDir, "b.go", "package b", "fix: fix bug B")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Verify PRs were created.
	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 2 {
		t.Errorf("expected 2 PRs created, got %d", len(mock.prs))
	}

	// Verify PR bodies contain stack navigation.
	for _, pr := range mock.prs {
		if !strings.Contains(pr.Body, "stacked PR") {
			t.Errorf("PR #%d body missing stack navigation:\n%s", pr.Number, pr.Body)
		}
		if !strings.Contains(pr.Body, "review commit") {
			t.Errorf("PR #%d body missing review commit:\n%s", pr.Number, pr.Body)
		}
	}

	if !strings.Contains(output, "created") {
		t.Error("expected 'created' in output")
	}
	if !strings.Contains(output, "2 PR(s) sent") {
		t.Errorf("expected '2 PR(s) sent' in output, got:\n%s", output)
	}
}

// A freshly cut release branch shares its commit with main; --base release
// must still target release.
func TestIntegration_SendBaseSharedCommit(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	jjRun(t, repoDir, "bookmark", "set", "release", "-r", "main")
	jjRun(t, repoDir, "git", "push", "--bookmark", "release")
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: release fix")

	var buf bytes.Buffer
	if err := executeSend(runner, mock, sendOpts{
		base:    "release",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf); err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(mock.prs))
	}
	for _, pr := range mock.prs {
		if pr.BaseRefName != "release" {
			t.Errorf("PR #%d base is %q, want \"release\"", pr.Number, pr.BaseRefName)
		}
	}
}

func TestIntegration_SendDryRun(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: dry run test")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
		dryRun:  true,
	}, &buf)
	if err != nil {
		t.Fatalf("send --dry-run failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	if !strings.Contains(output, "Dry run") {
		t.Error("expected 'Dry run' in output")
	}
	if !strings.Contains(output, "CREATE") {
		t.Error("expected 'CREATE' action in dry run output")
	}

	// Verify no PRs were actually created.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 0 {
		t.Errorf("expected 0 PRs in dry run, got %d", len(mock.prs))
	}
}

func TestIntegration_SendExistingOnlySkipsNewPRs(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create two changes: A and B.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: feature A")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: feature B")

	// Send only A (first change) to create its PR.
	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@--"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	mock.mu.Lock()
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR after first send, got %d", len(mock.prs))
	}
	mock.mu.Unlock()

	// Now send both A and B with --existing: only A should be updated.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:     "main",
		remote:   "origin",
		revsets:  []string{"@-"},
		existing: true,
	}, &buf)
	if err != nil {
		t.Fatalf("second send (--existing) failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Second send:\n%s", buf.String())

	output := buf.String()

	// Should skip one change without an existing PR.
	if !strings.Contains(output, "Skipping 1 change(s)") {
		t.Errorf("expected skip message in output, got:\n%s", output)
	}

	// Only the existing PR should be updated, no new ones created.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected still 1 PR with --existing, got %d", len(mock.prs))
	}

	if !strings.Contains(output, "up-to-date") {
		t.Error("expected 'up-to-date' in output")
	}
	if strings.Contains(output, "created") {
		t.Error("should not contain 'created' with --existing")
	}
}

func TestIntegration_SendExistingOnlyNoExistingPRs(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change but don't send it first.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: new feature")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:     "main",
		remote:   "origin",
		revsets:  []string{"@-"},
		existing: true,
	}, &buf)
	if err != nil {
		t.Fatalf("send --existing failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	if !strings.Contains(output, "No existing PRs to update") {
		t.Errorf("expected 'No existing PRs to update' in output, got:\n%s", output)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 0 {
		t.Errorf("expected 0 PRs with --existing, got %d", len(mock.prs))
	}
}

func TestIntegration_SendUpdatesExistingPRs(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change, send it (creates PR).
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: initial feature")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	mock.mu.Lock()
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR after first send, got %d", len(mock.prs))
	}
	mock.mu.Unlock()

	// Now send again — should detect existing PR and update.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Second send:\n%s", buf.String())

	// No new PRs should have been created.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected still 1 PR after second send, got %d", len(mock.prs))
	}

	// An unchanged PR is reported as skipped (up-to-date), not as sent, and
	// does not cause a non-zero exit.
	out := buf.String()
	if !strings.Contains(out, "up-to-date") {
		t.Error("expected 'up-to-date' in second send output")
	}
	if !strings.Contains(out, "Skipped 1 change(s)") {
		t.Errorf("expected up-to-date PR in Skipped section, got:\n%s", out)
	}
	if strings.Contains(out, "PR(s) sent") {
		t.Errorf("expected no 'PR(s) sent' section when only up-to-date, got:\n%s", out)
	}
}

// A change with both a jip/ bookmark and a bookmark backing an open PR must
// reuse the PR's bookmark, even when the jip/ one is listed first.
func TestIntegration_SendPrefersBookmarkWithPR(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: initial feature")
	jjRun(t, repoDir, "bookmark", "set", "zzz-feature", "-r", "@-")
	jjRun(t, repoDir, "git", "push", "--bookmark", "zzz-feature")
	jjRun(t, repoDir, "bookmark", "set", "jip/aaa", "-r", "@-")
	if _, err := mock.CreatePR("zzz-feature", "main", "feat: initial feature", "", false); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf); err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected existing PR to be reused, got %d PRs\nOutput:\n%s", len(mock.prs), buf.String())
	}
}

func TestIntegration_SendDiamondDAG(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Build diamond merge topology:
	//
	//   main
	//   ├── A "feat: add user authentication"
	//   │   └── B "feat: add password validation"
	//   │                                         \
	//   └── C "refactor: extract email service" ── D "feat: integrate auth with email notifications"

	// Linear chain: main → A → B
	writeAndCommit(t, repoDir, "auth.go",
		"package auth\n\nfunc Login() {}",
		"feat: add user authentication")
	writeAndCommit(t, repoDir, "validate.go",
		"package auth\n\nfunc ValidatePassword(p string) bool { return len(p) >= 8 }",
		"feat: add password validation")
	idB := getChangeID(t, repoDir, "@-")

	// C branching off main independently
	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "email.go",
		"package email\n\nfunc SendWelcome(addr string) error { return nil }",
		"refactor: extract email service")
	idC := getChangeID(t, repoDir, "@-")

	// D merging B and C
	jjRun(t, repoDir, "new", idB, idC)
	writeAndCommit(t, repoDir, "notify.go",
		"package notify\n\nfunc OnLogin(user string) {}",
		"feat: integrate auth with email notifications")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	mock.mu.Lock()
	defer mock.mu.Unlock()

	// All 4 changes should produce 4 PRs.
	if len(mock.prs) != 4 {
		t.Fatalf("expected 4 PRs, got %d", len(mock.prs))
	}

	// Verify each expected title exists.
	titles := make(map[string]bool)
	for _, pr := range mock.prs {
		titles[pr.Title] = true
	}
	for _, want := range []string{
		"feat: add user authentication",
		"feat: add password validation",
		"refactor: extract email service",
		"feat: integrate auth with email notifications",
	} {
		if !titles[want] {
			t.Errorf("missing PR with title %q", want)
		}
	}

	// All PRs target main.
	for _, pr := range mock.prs {
		if pr.BaseRefName != "main" {
			t.Errorf("PR #%d base is %q, expected \"main\"", pr.Number, pr.BaseRefName)
		}
	}

	// Build title → PR lookup for precise stack assertions.
	prByTitle := make(map[string]*gh.PRInfo)
	for _, pr := range mock.prs {
		prByTitle[pr.Title] = pr
	}
	prA := prByTitle["feat: add user authentication"]
	prB := prByTitle["feat: add password validation"]
	prC := prByTitle["refactor: extract email service"]
	prD := prByTitle["feat: integrate auth with email notifications"]

	// Every PR body should have stacked PR navigation.
	for _, pr := range mock.prs {
		if !strings.Contains(pr.Body, "stacked PR") {
			t.Errorf("PR #%d (%s) body missing 'stacked PR':\n%s", pr.Number, pr.Title, pr.Body)
		}
		if !strings.Contains(pr.Body, "review commit") {
			t.Errorf("PR #%d (%s) body missing 'review commit':\n%s", pr.Number, pr.Title, pr.Body)
		}
	}

	// A's stack: A, B, D (not C — C is an unrelated branch).
	assertPRRefsInBody(t, prA, []*gh.PRInfo{prA, prB, prD}, []*gh.PRInfo{prC})
	// B's stack: A, B, D (not C).
	assertPRRefsInBody(t, prB, []*gh.PRInfo{prA, prB, prD}, []*gh.PRInfo{prC})
	// C's stack: C, D (not A or B).
	assertPRRefsInBody(t, prC, []*gh.PRInfo{prC, prD}, []*gh.PRInfo{prA, prB})
	// D's stack: all four (it merges both branches).
	assertPRRefsInBody(t, prD, []*gh.PRInfo{prA, prB, prC, prD}, nil)

	if !strings.Contains(output, "4 PR(s) sent") {
		t.Errorf("expected '4 PR(s) sent' in output, got:\n%s", output)
	}
	if !strings.Contains(output, "created") {
		t.Error("expected 'created' in output")
	}
}

func TestIntegration_SendPostsInterdiffComment(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change with a simple request handler.
	writeAndCommit(t, repoDir, "handler.go",
		"package api\n\nfunc Handle() error {\n\treturn nil\n}",
		"feat: add request handler")
	changeID := getChangeID(t, repoDir, "@-")

	// First send — creates the PR and pushes the bookmark to the remote.
	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	mock.mu.Lock()
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR after first send, got %d", len(mock.prs))
	}
	var prNumber int
	for n := range mock.prs {
		prNumber = n
	}
	mock.mu.Unlock()

	// Modify the change: add input validation to the handler.
	jjRun(t, repoDir, "edit", changeID)
	if err := os.WriteFile(
		filepath.Join(repoDir, "handler.go"),
		[]byte("package api\n\nimport \"fmt\"\n\nfunc Handle(input string) error {\n\tif input == \"\" {\n\t\treturn fmt.Errorf(\"input must not be empty\")\n\t}\n\treturn nil\n}"),
		0644,
	); err != nil {
		t.Fatalf("writing updated file: %v", err)
	}
	// Move working copy off the edited change so @- resolves to it.
	jjRun(t, repoDir, "new", changeID)

	// Second send — should detect the changed commit and post an interdiff comment.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Second send:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	// No new PR should have been created.
	if len(mock.prs) != 1 {
		t.Errorf("expected still 1 PR, got %d", len(mock.prs))
	}

	// Verify the interdiff comment was posted on the PR.
	comments := mock.comments[prNumber]
	if len(comments) == 0 {
		t.Fatal("expected an interdiff comment, got none")
	}
	if len(comments) != 1 {
		t.Errorf("expected exactly 1 comment, got %d", len(comments))
	}

	comment := comments[0]

	// The comment should have the standard interdiff header.
	if !strings.Contains(comment, "Changes since last push") {
		t.Errorf("comment missing header:\n%s", comment)
	}

	// The comment should reference the changed file.
	if !strings.Contains(comment, "handler.go") {
		t.Errorf("comment missing reference to 'handler.go':\n%s", comment)
	}

	// The comment should contain the actual diff content showing the added validation.
	if !strings.Contains(comment, "input") {
		t.Errorf("comment missing diff content (expected 'input'):\n%s", comment)
	}

	// The comment should have a GitHub compare link.
	if !strings.Contains(comment, "View the diff on") {
		t.Errorf("comment missing GitHub compare link:\n%s", comment)
	}

	// The output should indicate the PR was updated, not created.
	if !strings.Contains(buf.String(), "updated") {
		t.Error("expected 'updated' in second send output")
	}
}

// setupNoChangeResend creates a PR via a first send, then rebases the change
// onto an advanced main without touching its content, so a second send pushes
// a new commit whose interdiff is empty (a rebase-only update).
func setupNoChangeResend(t *testing.T) (jj.Runner, *mockService, int) {
	t.Helper()

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "handler.go", "package api", "feat: add request handler")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	if len(mock.prs) != 1 {
		mock.mu.Unlock()
		t.Fatalf("expected 1 PR after first send, got %d", len(mock.prs))
	}
	var prNumber int
	for n := range mock.prs {
		prNumber = n
	}
	mock.mu.Unlock()

	// Advance main with an unrelated change and rebase our change onto it.
	// The commit ID changes (so the bookmark is pushed again) but the
	// interdiff is empty.
	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "other.go", "package other", "feat: unrelated change on main")
	jjRun(t, repoDir, "bookmark", "set", "main", "-r", "@-")
	jjRun(t, repoDir, "git", "push", "--bookmark", "main")
	jjRun(t, repoDir, "rebase", "-r", changeID, "-d", "main")
	jjRun(t, repoDir, "new", changeID)

	return runner, mock, prNumber
}

// noChangeResend runs the second send after setupNoChangeResend and returns
// the comments posted on the PR.
func noChangeResend(t *testing.T, runner jj.Runner, mock *mockService, prNumber int, noChangeComment string) []string {
	t.Helper()

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:            "main",
		remote:          "origin",
		revsets:         []string{"@-"},
		noChangeComment: noChangeComment,
	}, &buf)
	if err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	return mock.comments[prNumber]
}

func TestIntegration_SendNoChangeCommentDefault(t *testing.T) {
	checkJJ(t)
	runner, mock, prNumber := setupNoChangeResend(t)

	comments := noChangeResend(t, runner, mock, prNumber, "default")
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d: %v", len(comments), comments)
	}
	if !strings.Contains(comments[0], "No code changes") {
		t.Errorf("expected formatted no-change comment, got:\n%s", comments[0])
	}
}

func TestIntegration_SendNoChangeCommentShort(t *testing.T) {
	checkJJ(t)
	runner, mock, prNumber := setupNoChangeResend(t)

	comments := noChangeResend(t, runner, mock, prNumber, "short")
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d: %v", len(comments), comments)
	}
	if comments[0] != "No changes since last push." {
		t.Errorf("expected short plain-text comment, got:\n%s", comments[0])
	}
}

func TestIntegration_SendNoChangeCommentNone(t *testing.T) {
	checkJJ(t)
	runner, mock, prNumber := setupNoChangeResend(t)

	comments := noChangeResend(t, runner, mock, prNumber, "none")
	if len(comments) != 0 {
		t.Errorf("expected no comments, got %d: %v", len(comments), comments)
	}
}

// After any send, the PR body should carry the invisible pushed-commit marker
// recording the commit that was pushed, so a later --diff-since-jip can use it.
func TestIntegration_SendEmbedsPushedCommitMarker(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "f.go", "package x\n\nconst V = 1\n", "feat: add f")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}}, &buf); err != nil {
		t.Fatalf("send failed: %v\n%s", err, buf.String())
	}

	commit := getCommitID(t, repoDir, changeID)

	mock.mu.Lock()
	defer mock.mu.Unlock()
	var pr *gh.PRInfo
	for _, p := range mock.prs {
		pr = p
	}
	if pr == nil {
		t.Fatal("expected a PR")
	}
	if got := gh.ParsePushedCommit(pr.Body); got != commit {
		t.Errorf("body marker = %q, want pushed commit %q\nbody:\n%s", got, commit, pr.Body)
	}
}

// With --diff-since-jip, the interdiff base is the commit recorded in the PR
// body, not the current remote head. This simulates the remote head having
// advanced past jip's recorded push (e.g. a direct push by someone else).
func TestIntegration_SendDiffSinceJipUsesRecordedBase(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "f.go", "package x\n\nconst V = 1\n", "feat: add f")
	changeID := getChangeID(t, repoDir, "@-")

	// Send 1: creates the PR. Record commit1.
	var buf bytes.Buffer
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}}, &buf); err != nil {
		t.Fatalf("send 1 failed: %v\n%s", err, buf.String())
	}
	commit1 := getCommitID(t, repoDir, changeID)

	var prNumber int
	mock.mu.Lock()
	for n := range mock.prs {
		prNumber = n
	}
	mock.mu.Unlock()

	// Edit to v2 and send again (default), moving the remote head to commit2.
	editFile(t, repoDir, changeID, "f.go", "package x\n\nconst V = 2\n")
	buf.Reset()
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}}, &buf); err != nil {
		t.Fatalf("send 2 failed: %v\n%s", err, buf.String())
	}
	commit2 := getCommitID(t, repoDir, changeID)

	// Simulate desync: the PR's recorded jip push is still commit1 even though
	// the remote head is now commit2.
	mock.mu.Lock()
	mock.prs[prNumber].Body, _ = gh.MergePRBody("", gh.WithPushedCommitMarker("feat: add f", commit1), "")
	mock.comments[prNumber] = nil
	mock.mu.Unlock()

	// Edit to v3 and send with --diff-since-jip.
	editFile(t, repoDir, changeID, "f.go", "package x\n\nconst V = 3\n")
	buf.Reset()
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, diffSinceJip: true}, &buf); err != nil {
		t.Fatalf("send 3 failed: %v\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	comments := mock.comments[prNumber]
	if len(comments) != 1 {
		t.Fatalf("expected exactly 1 comment from send 3, got %d", len(comments))
	}
	comment := comments[0]

	if !strings.Contains(comment, "Changes since last jip send") {
		t.Errorf("expected jip-specific header, got:\n%s", comment)
	}
	// Base is commit1: the diff must show the V=1 -> V=3 transition and the
	// footer must reference commit1, never commit2.
	if !strings.Contains(comment, "const V = 1") {
		t.Errorf("expected diff against commit1 (V=1), got:\n%s", comment)
	}
	if !strings.Contains(comment, commit1) {
		t.Errorf("expected footer to reference base commit1 %s, got:\n%s", commit1, comment)
	}
	if strings.Contains(comment, commit2) {
		t.Errorf("comment should not reference remote head commit2 %s as base:\n%s", commit2, comment)
	}
}

// With --diff-since-jip, when the recorded jip commit is not present locally
// (e.g. pushed from another machine and not fetched), jip documents that the
// diff could not be generated instead of producing a misleading one.
func TestIntegration_SendDiffSinceJipCommitNotLocal(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "f.go", "package x\n\nconst V = 1\n", "feat: add f")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}}, &buf); err != nil {
		t.Fatalf("send 1 failed: %v\n%s", err, buf.String())
	}

	var prNumber int
	mock.mu.Lock()
	for n := range mock.prs {
		prNumber = n
	}
	// Record a commit that does not exist in the local repo.
	missing := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	mock.prs[prNumber].Body, _ = gh.MergePRBody("", gh.WithPushedCommitMarker("feat: add f", missing), "")
	mock.comments[prNumber] = nil
	mock.mu.Unlock()

	editFile(t, repoDir, changeID, "f.go", "package x\n\nconst V = 2\n")
	buf.Reset()
	if err := executeSend(runner, mock, sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, diffSinceJip: true}, &buf); err != nil {
		t.Fatalf("send 2 failed: %v\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	comments := mock.comments[prNumber]
	if len(comments) != 1 {
		t.Fatalf("expected exactly 1 comment, got %d", len(comments))
	}
	comment := comments[0]
	if !strings.Contains(comment, "Could not generate") {
		t.Errorf("expected 'could not generate' note, got:\n%s", comment)
	}
	if !strings.Contains(comment, "deadbee") {
		t.Errorf("expected the missing commit's short hash, got:\n%s", comment)
	}
}

func TestIntegration_SendCrossForkPrefixesHead(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: fork feature")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		pushOwner: "forkuser",
		revsets:   []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(mock.prs))
	}

	for _, pr := range mock.prs {
		if !strings.HasPrefix(pr.HeadRefName, "forkuser:") {
			t.Errorf("expected head to start with 'forkuser:', got %q", pr.HeadRefName)
		}
	}
}

func TestIntegration_SendNoPrefixWithoutUpstream(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: normal feature")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()

	for _, pr := range mock.prs {
		if strings.Contains(pr.HeadRefName, ":") {
			t.Errorf("expected no owner prefix in head, got %q", pr.HeadRefName)
		}
	}
}

func TestIntegration_SendPassesRemoteToGitPush(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: remote test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	if spy.pushRemote != "origin" {
		t.Errorf("expected GitPush remote 'origin', got %q", spy.pushRemote)
	}
}

func TestIntegration_SendFetchesRemote(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: fetch test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	if len(spy.fetchRemotes) != 1 || spy.fetchRemotes[0] != "origin" {
		t.Errorf("expected fetch of [origin], got %v", spy.fetchRemotes)
	}
}

func TestIntegration_SendFetchesUpstreamRemote(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, remoteDir := initTestRepoWithRemote(t)

	// Add a second bare remote to act as upstream.
	upstreamDir := t.TempDir()
	gitCmd := exec.Command("git", "init", "--bare", upstreamDir)
	if out, err := gitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare upstream: %v\n%s", err, out)
	}
	jjRun(t, repoDir, "git", "remote", "add", "upstream", upstreamDir)
	// Push main to upstream so fetch succeeds.
	jjRun(t, repoDir, "bookmark", "track", "main", "--remote", "upstream")
	jjRun(t, repoDir, "git", "push", "--remote", "upstream", "-b", "main")

	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: upstream fetch test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:           "main",
		remote:         "origin",
		upstreamRemote: "upstream",
		revsets:        []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	if len(spy.fetchRemotes) != 2 {
		t.Fatalf("expected 2 fetches, got %v", spy.fetchRemotes)
	}
	if spy.fetchRemotes[0] != "origin" || spy.fetchRemotes[1] != "upstream" {
		t.Errorf("expected fetch [origin, upstream], got %v", spy.fetchRemotes)
	}

	_ = remoteDir // used by initTestRepoWithRemote cleanup
}

func TestIntegration_SendSkipsFetchForUpstreamURL(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: url upstream test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:     "main",
		remote:   "origin",
		upstream: "https://github.com/other/repo.git",
		// upstreamRemote is empty — upstream was a URL, not a remote name
		pushOwner: "myuser",
		revsets:   []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "warning: PR template not read") || len(mock.prs) != 1 {
		t.Fatalf("expected PR without template and a warning, got %d PR(s):\n%s", len(mock.prs), buf.String())
	}

	// Should only fetch origin, not the URL.
	if len(spy.fetchRemotes) != 1 || spy.fetchRemotes[0] != "origin" {
		t.Errorf("expected fetch of [origin] only, got %v", spy.fetchRemotes)
	}
}

func TestIntegration_SendNoStack(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create two changes (a linear stack).
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: add feature A")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: add feature B")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{"@-"},
		stackMode: stackModeNone,
	}, &buf)
	if err != nil {
		t.Fatalf("send --no-stack failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	mock.mu.Lock()
	defer mock.mu.Unlock()

	// Only 1 PR should be created (the tip), not 2.
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR with --no-stack, got %d", len(mock.prs))
	}

	// PR title should match the tip commit's description.
	for _, pr := range mock.prs {
		if pr.Title != "feat: add feature B" {
			t.Errorf("expected PR title 'feat: add feature B', got %q", pr.Title)
		}
		// PR body should NOT contain stack navigation.
		if strings.Contains(pr.Body, "stacked PR") {
			t.Errorf("PR body should not contain stack navigation with --no-stack:\n%s", pr.Body)
		}
	}

	if !strings.Contains(output, "1 PR(s) sent") {
		t.Errorf("expected '1 PR(s) sent' in output, got:\n%s", output)
	}
}

func TestIntegration_SendRebase(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	// Create a change on top of main.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: rebase test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
		rebase:  true,
	}, &buf)
	if err != nil {
		t.Fatalf("send --rebase failed: %v\nOutput:\n%s", err, buf.String())
	}

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Verify rebase was called with the correct arguments.
	if len(spy.rebaseCalls) != 1 {
		t.Fatalf("expected 1 rebase call, got %d", len(spy.rebaseCalls))
	}
	rc := spy.rebaseCalls[0]
	if len(rc.revsets) != 1 || rc.revsets[0] != "@-" {
		t.Errorf("expected rebase revsets [@-], got %v", rc.revsets)
	}
	if rc.destination != "main" {
		t.Errorf("expected rebase destination 'main', got %q", rc.destination)
	}

	// Output should mention rebasing.
	if !strings.Contains(output, "Rebasing onto main") {
		t.Errorf("expected 'Rebasing onto main' in output, got:\n%s", output)
	}

	// PR should still be created successfully.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR, got %d", len(mock.prs))
	}
}

func TestIntegration_SendNoRebaseByDefault(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	spy := &spyRunner{Runner: jj.NewRunner(repoDir)}

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: no rebase test")

	var buf bytes.Buffer
	err := executeSend(spy, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Rebase should NOT have been called.
	if len(spy.rebaseCalls) != 0 {
		t.Errorf("expected 0 rebase calls without --rebase, got %d", len(spy.rebaseCalls))
	}
}

func TestIntegration_SendSkipsBehindBookmark(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, remoteDir := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change and send it (creates PR + pushes bookmark).
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: behind test")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	// Find the bookmark name that was created.
	bmName := findBookmarkForChange(t, runner, changeID)

	// Advance the remote branch independently using plain git (simulates
	// another person pushing to the same branch).
	altDir := t.TempDir()
	gitRun(t, "", "clone", remoteDir, altDir)
	gitRun(t, altDir, "checkout", bmName)
	gitRun(t, altDir, "config", "user.email", "other@jip.dev")
	gitRun(t, altDir, "config", "user.name", "Other User")
	writeFile(t, altDir, "extra.go", "package extra")
	gitRun(t, altDir, "add", "extra.go")
	gitRun(t, altDir, "commit", "-m", "remote-only change")
	gitRun(t, altDir, "push", "origin", bmName)

	// Re-send without local changes: bookmark is now behind remote.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Second send:\n%s", output)

	// Should return an error.
	if err == nil {
		t.Fatal("expected error from send with behind bookmark, got nil")
	}

	// Error message should mention skipped changes.
	if !strings.Contains(err.Error(), "skipped") {
		t.Errorf("expected 'skipped' in error, got: %v", err)
	}

	// Output should mention that remote is ahead.
	if !strings.Contains(output, "remote is ahead") {
		t.Errorf("expected 'remote is ahead' in output, got:\n%s", output)
	}

	// No new PRs should have been created (only the original one).
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected still 1 PR, got %d", len(mock.prs))
	}
}

func TestIntegration_SendSkipsDescendantsOfBehind(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, remoteDir := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create root change and send it.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: root change")
	rootChangeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	// Find the root's bookmark name.
	rootBmName := findBookmarkForChange(t, runner, rootChangeID)

	// Add a child change on top.
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: child change")

	// Advance the remote branch for root independently using plain git.
	altDir := t.TempDir()
	gitRun(t, "", "clone", remoteDir, altDir)
	gitRun(t, altDir, "checkout", rootBmName)
	gitRun(t, altDir, "config", "user.email", "other@jip.dev")
	gitRun(t, altDir, "config", "user.name", "Other User")
	writeFile(t, altDir, "extra.go", "package extra")
	gitRun(t, altDir, "add", "extra.go")
	gitRun(t, altDir, "commit", "-m", "remote-only change on root")
	gitRun(t, altDir, "push", "origin", rootBmName)

	// Re-send both changes: root is behind, child skipped as descendant.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Second send:\n%s", output)

	if err == nil {
		t.Fatal("expected error from send with behind bookmark, got nil")
	}

	// Should skip 2 changes.
	if !strings.Contains(output, "Skipped 2 change(s)") {
		t.Errorf("expected 'Skipped 2 change(s)' in output, got:\n%s", output)
	}

	// Output should mention that remote is ahead for root.
	if !strings.Contains(output, "remote is ahead") {
		t.Errorf("expected 'remote is ahead' in output, got:\n%s", output)
	}

	// Output should mention ancestor skip for child.
	if !strings.Contains(output, "ancestor") {
		t.Errorf("expected 'ancestor' in output, got:\n%s", output)
	}
}

func TestIntegration_SendSkipsConflictedChanges(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create two branches that modify the same file, then merge them to
	// produce a content conflict.
	//
	//   main
	//   ├── A (modifies shared.go one way)
	//   └── B (modifies shared.go another way)
	//        \
	//         C (merge of A and B — has conflict)

	// Branch A: modify shared.go
	writeAndCommit(t, repoDir, "shared.go", "package shared\n\nvar X = 1", "feat: branch A")
	idA := getChangeID(t, repoDir, "@-")

	// Branch B: modify shared.go differently (off main)
	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "shared.go", "package shared\n\nvar X = 2", "feat: branch B")
	idB := getChangeID(t, repoDir, "@-")

	// Merge A and B — this creates a conflict in shared.go.
	jjRun(t, repoDir, "new", idA, idB)
	jjRun(t, repoDir, "commit", "-m", "feat: merge with conflict")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Should return an error because of skipped changes.
	if err == nil {
		t.Fatal("expected error from send with conflicted change, got nil")
	}

	// The conflicted merge change (and possibly descendants) should be skipped.
	if !strings.Contains(output, "has conflicts") {
		t.Errorf("expected 'has conflicts' in output, got:\n%s", output)
	}

	// A and B should still be sent (they have no conflicts).
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 2 {
		t.Errorf("expected 2 PRs (non-conflicted changes), got %d", len(mock.prs))
	}
}

func TestIntegration_SendSkipsDescendantsOfConflicted(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a conflicted change with a descendant.
	//
	//   main
	//   ├── A (modifies shared.go one way)
	//   └── B (modifies shared.go another way)
	//        \
	//         C (merge — conflicted) → D (descendant of conflicted)

	writeAndCommit(t, repoDir, "shared.go", "package shared\n\nvar X = 1", "feat: branch A")
	idA := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "shared.go", "package shared\n\nvar X = 2", "feat: branch B")
	idB := getChangeID(t, repoDir, "@-")

	// Merge A and B (conflict).
	jjRun(t, repoDir, "new", idA, idB)
	jjRun(t, repoDir, "commit", "-m", "feat: conflicted merge")

	// Add a descendant of the conflicted merge.
	writeAndCommit(t, repoDir, "extra.go", "package extra", "feat: descendant of conflict")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	if err == nil {
		t.Fatal("expected error from send with conflicted change, got nil")
	}

	// Should skip 2 changes (the conflicted merge + its descendant).
	if !strings.Contains(output, "Skipped 2 change(s)") {
		t.Errorf("expected 'Skipped 2 change(s)' in output, got:\n%s", output)
	}

	// The conflicted change should mention conflicts.
	if !strings.Contains(output, "has conflicts") {
		t.Errorf("expected 'has conflicts' in output, got:\n%s", output)
	}

	// The descendant should mention ancestor skip.
	if !strings.Contains(output, "ancestor") {
		t.Errorf("expected 'ancestor' in output, got:\n%s", output)
	}

	// A and B should still be sent.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 2 {
		t.Errorf("expected 2 PRs (non-conflicted changes), got %d", len(mock.prs))
	}
}

func TestIntegration_SendAllowsPushAfterLocalRewrite(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change and send it (creates PR + pushes bookmark).
	writeAndCommit(t, repoDir, "feature.go",
		"package feature\n\nfunc Do() {}\n",
		"feat: add feature")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{changeID},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	// Amend the change locally (creates a new commit for the same change ID).
	// This simulates the common workflow: send a PR, get feedback, amend, re-send.
	jjRun(t, repoDir, "edit", changeID)
	writeFile(t, repoDir, "feature.go",
		"package feature\n\nimport \"fmt\"\n\nfunc Do() string {\n\treturn fmt.Sprintf(\"done\")\n}\n")
	jjRun(t, repoDir, "new", changeID)

	// Log state for debugging.
	t.Log("--- jj log after amend ---")
	t.Log(jjRun(t, repoDir, "log", "-r", "all()"))

	bookmarkData, err := runner.BookmarkList()
	if err != nil {
		t.Fatalf("BookmarkList: %v", err)
	}
	t.Logf("Bookmark list after amend:\n%s", string(bookmarkData))

	// Parse bookmarks and log the sync state for debugging.
	bookmarks, err := jj.ParseBookmarkList(bookmarkData)
	if err != nil {
		t.Fatalf("ParseBookmarkList: %v", err)
	}
	bmName := findBookmarkForChange(t, runner, changeID)
	for _, b := range bookmarks {
		if b.Name == bmName {
			t.Logf("Bookmark %s: sync=%v remotes=%+v", b.Name, b.SyncWith("origin"), b.Remotes)
		}
	}

	// Re-send: the amended change should be pushed successfully, not skipped.
	// The old commit on origin should be replaced by the new amended commit.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{changeID},
	}, &buf)

	output := buf.String()
	t.Logf("Second send:\n%s", output)

	if err != nil {
		t.Fatalf("second send after amend should succeed, but got: %v\nOutput:\n%s", err, output)
	}

	if strings.Contains(output, "remote is ahead") {
		t.Errorf("should not skip locally amended change, got:\n%s", output)
	}
	if strings.Contains(output, "Skipped") {
		t.Errorf("should not skip any changes, got:\n%s", output)
	}
}

func TestIntegration_SendAllowsPushAfterRebase(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a change and send it.
	writeAndCommit(t, repoDir, "feature.go",
		"package feature\n\nfunc Do() {}\n",
		"feat: add feature")
	changeID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{changeID},
	}, &buf)
	if err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("First send:\n%s", buf.String())

	// Advance main: add 15 commits on main and push.
	// This simulates upstream changes being merged by others.
	for i := 1; i <= 15; i++ {
		jjRun(t, repoDir, "new", "main")
		writeAndCommit(t, repoDir, fmt.Sprintf("other%d.go", i),
			fmt.Sprintf("package other%d\n\nfunc Other%d() {}\n", i, i),
			fmt.Sprintf("feat: unrelated change %d on main", i))
		jjRun(t, repoDir, "bookmark", "set", "main", "-r", "@-")
		jjRun(t, repoDir, "git", "push", "--bookmark", "main")
	}

	// Rebase our change onto the new main.
	// This changes the change's parent (and therefore its commit ID).
	jjRun(t, repoDir, "rebase", "-r", changeID, "-d", "main")

	// Move working copy so revset resolves cleanly.
	jjRun(t, repoDir, "new", changeID)

	// Log state for debugging.
	t.Log("--- jj log after rebase ---")
	t.Log(jjRun(t, repoDir, "log", "-r", "all()"))

	bookmarkData, err := runner.BookmarkList()
	if err != nil {
		t.Fatalf("BookmarkList: %v", err)
	}
	t.Logf("Bookmark list after rebase:\n%s", string(bookmarkData))

	// Parse bookmarks and log the sync state for debugging.
	bookmarks, err := jj.ParseBookmarkList(bookmarkData)
	if err != nil {
		t.Fatalf("ParseBookmarkList: %v", err)
	}
	bmName := findBookmarkForChange(t, runner, changeID)
	for _, b := range bookmarks {
		if b.Name == bmName {
			t.Logf("Bookmark %s: sync=%v remotes=%+v", b.Name, b.SyncWith("origin"), b.Remotes)
		}
	}

	// Re-send: the rebased change should be pushed successfully.
	// Origin has the old commit (pre-rebase), local has the new commit (post-rebase).
	// This should NOT be treated as "remote is ahead" — the local is the authoritative version.
	buf.Reset()
	err = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{changeID},
	}, &buf)

	output := buf.String()
	t.Logf("Second send:\n%s", output)

	if err != nil {
		t.Fatalf("second send after rebase should succeed, but got: %v\nOutput:\n%s", err, output)
	}

	if strings.Contains(output, "remote is ahead") {
		t.Errorf("should not skip rebased change, got:\n%s", output)
	}
	if strings.Contains(output, "Skipped") {
		t.Errorf("should not skip any changes, got:\n%s", output)
	}
}

func TestIntegration_SendSkipsEmptyDescription(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a normal change followed by one with an empty description.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: normal change")

	// Create an empty-description change: write a file, then commit with empty message.
	writeFile(t, repoDir, "b.go", "package b")
	jjRun(t, repoDir, "commit", "-m", "")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Should return an error because of skipped changes.
	if err == nil {
		t.Fatal("expected error from send with empty description, got nil")
	}

	// The empty description change should be reported.
	if !strings.Contains(output, "no description") {
		t.Errorf("expected 'no description' in output, got:\n%s", output)
	}

	// The normal change should still be sent.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR (normal change), got %d", len(mock.prs))
	}
}

func TestIntegration_SendSkipsDescendantsOfEmptyDescription(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create: normal → empty description → descendant of empty.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: normal change")

	writeFile(t, repoDir, "b.go", "package b")
	jjRun(t, repoDir, "commit", "-m", "")

	writeAndCommit(t, repoDir, "c.go", "package c", "feat: descendant of empty")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	if err == nil {
		t.Fatal("expected error from send with empty description, got nil")
	}

	// Should skip 2 changes (empty + its descendant).
	if !strings.Contains(output, "Skipped 2 change(s)") {
		t.Errorf("expected 'Skipped 2 change(s)' in output, got:\n%s", output)
	}

	if !strings.Contains(output, "ancestor") {
		t.Errorf("expected 'ancestor' in output for descendant skip, got:\n%s", output)
	}

	// The normal change should still be sent.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR (normal change), got %d", len(mock.prs))
	}
}

func TestIntegration_SendSkipsPrivateCommits(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Configure git.private-commits in the test repo.
	jjRun(t, repoDir, "config", "set", "--repo", "git.private-commits", "description(glob:'private:*')")

	// Create a normal change and a private change (two independent branches).
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: normal change")
	normalID := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "b.go", "package b", "private: local merge")
	privateID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{normalID, privateID},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Skipping a private commit is expected, not a failure.
	if err != nil {
		t.Fatalf("expected no error skipping private commit, got: %v", err)
	}

	// The private change should be reported.
	if !strings.Contains(output, "private") {
		t.Errorf("expected 'private' in output, got:\n%s", output)
	}

	// The normal change should still be sent.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR (normal change), got %d", len(mock.prs))
	}
}

func TestIntegration_SendSkipsDescendantsOfPrivate(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Configure git.private-commits in the test repo.
	jjRun(t, repoDir, "config", "set", "--repo", "git.private-commits", "description(glob:'private:*')")

	// Create: normal change (off main), then private → descendant of private.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: normal change")
	normalID := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "b.go", "package b", "private: local only")
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: child of private")
	childID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{normalID, childID},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	// Skipping a private commit (and its cascade) is expected, not a failure.
	if err != nil {
		t.Fatalf("expected no error skipping private commit, got: %v", err)
	}

	// Should skip 2 changes (private + descendant).
	if !strings.Contains(output, "Skipped 2 change(s)") {
		t.Errorf("expected 'Skipped 2 change(s)' in output, got:\n%s", output)
	}

	// Normal change should still be sent.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR (normal change), got %d", len(mock.prs))
	}
}

func TestIntegration_SendNoBookmarksForSkippedChanges(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Configure git.private-commits.
	jjRun(t, repoDir, "config", "set", "--repo", "git.private-commits", "description(glob:'private:*')")

	// Create a private change and one with empty description (two branches).
	writeAndCommit(t, repoDir, "a.go", "package a", "private: secret")
	privateID := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeFile(t, repoDir, "b.go", "package b")
	jjRun(t, repoDir, "commit", "-m", "")
	emptyID := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	_ = executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{privateID, emptyID},
	}, &buf)

	t.Logf("Output:\n%s", buf.String())

	// Verify no jip/ bookmarks were created for skipped changes.
	bookmarkData, err := runner.BookmarkList()
	if err != nil {
		t.Fatalf("listing bookmarks: %v", err)
	}
	bookmarks, err := jj.ParseBookmarkList(bookmarkData)
	if err != nil {
		t.Fatalf("parsing bookmarks: %v", err)
	}
	for _, b := range bookmarks {
		if strings.HasPrefix(b.Name, "jip/") {
			t.Errorf("unexpected jip bookmark created for skipped change: %s", b.Name)
		}
	}
}

func TestIntegration_SendPushFailureDoesNotAbort(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	realRunner := jj.NewRunner(repoDir)

	// Create two independent changes off main.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: change A")
	changeA := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: change B")
	changeB := getChangeID(t, repoDir, "@-")

	// Simulate change B's remote being unreachable.
	runner := &failingPushRunner{
		Runner:        realRunner,
		failChangeIDs: map[string]bool{changeB[:8]: true},
	}

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "main",
		remote:  "origin",
		revsets: []string{changeA, changeB},
	}, &buf)

	output := buf.String()
	t.Logf("Output:\n%s", output)

	if err == nil {
		t.Fatal("expected error due to skipped changes, got nil")
	}

	// Change A should still get a PR despite change B's push failure.
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Errorf("expected 1 PR for change A, got %d", len(mock.prs))
	}
}

func TestIntegration_SendAcceptsAlternateBaseBranch(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// Create a "develop" branch on the remote.
	jjRun(t, repoDir, "bookmark", "set", "develop", "-r", "main")
	jjRun(t, repoDir, "git", "push", "--bookmark", "develop")

	// Stack a change on top.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: targets develop")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "develop",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(mock.prs))
	}
	for _, pr := range mock.prs {
		if pr.BaseRefName != "develop" {
			t.Errorf("PR base is %q, expected \"develop\"", pr.BaseRefName)
		}
	}
}

func TestIntegration_SendResolvesTrunkRevset(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: trunk default")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:    "trunk()",
		remote:  "origin",
		revsets: []string{"@-"},
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(mock.prs))
	}
	for _, pr := range mock.prs {
		if pr.BaseRefName != "main" {
			t.Errorf("PR base is %q, expected \"main\" (resolved from trunk())", pr.BaseRefName)
		}
	}
}

// findBookmarkForChange returns the bookmark name associated with a change ID.
func findBookmarkForChange(t *testing.T, runner jj.Runner, changeID string) string {
	t.Helper()
	bookmarkData, err := runner.BookmarkList()
	if err != nil {
		t.Fatalf("listing bookmarks: %v", err)
	}
	bookmarks, err := jj.ParseBookmarkList(bookmarkData)
	if err != nil {
		t.Fatalf("parsing bookmarks: %v", err)
	}
	for _, b := range bookmarks {
		if b.ChangeID == changeID {
			return b.Name
		}
	}
	t.Fatalf("bookmark not found for change %s", changeID)
	return ""
}

// gitRun runs a plain git command in the given directory (or without -C if dir is empty).
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// writeFile writes content to a file without committing.
func writeFile(t *testing.T, dir, filename, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644); err != nil {
		t.Fatalf("writing %s: %v", filename, err)
	}
}

// failingPushRunner wraps a real Runner and simulates push failures for
// bookmarks belonging to specific change IDs (matched by checking whether the
// bookmark name contains the change ID prefix).
type failingPushRunner struct {
	jj.Runner
	failChangeIDs map[string]bool // short or full change IDs
}

func (u *failingPushRunner) GitPush(bookmarks []string, remote string) error {
	for _, b := range bookmarks {
		for id := range u.failChangeIDs {
			if strings.Contains(b, id) {
				return fmt.Errorf("jj git push: simulated push failure for bookmark %s", b)
			}
		}
	}
	return u.Runner.GitPush(bookmarks, remote)
}

// spyRunner wraps a real Runner and records remotes passed to GitFetch/GitPush/Rebase.
type spyRunner struct {
	jj.Runner
	fetchRemotes []string
	pushRemote   string
	rebaseCalls  []rebaseCall
}

type rebaseCall struct {
	revsets     []string
	destination string
}

func (s *spyRunner) GitFetch(remote string) error {
	s.fetchRemotes = append(s.fetchRemotes, remote)
	return s.Runner.GitFetch(remote)
}

func (s *spyRunner) GitPush(bookmarks []string, remote string) error {
	s.pushRemote = remote
	return s.Runner.GitPush(bookmarks, remote)
}

func (s *spyRunner) Rebase(revsets []string, destination string) error {
	s.rebaseCalls = append(s.rebaseCalls, rebaseCall{revsets: revsets, destination: destination})
	return s.Runner.Rebase(revsets, destination)
}

func TestIntegration_WorkspaceRunnerFromSubdirectory(t *testing.T) {
	checkJJ(t)

	repoDir, _ := initTestRepoWithRemote(t)
	sub := filepath.Join(repoDir, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)

	runner, root, err := workspaceRunner()
	if err != nil {
		t.Fatalf("workspaceRunner from subdirectory: %v", err)
	}

	// jj canonicalizes the root path, so compare with symlinks resolved.
	wantRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	gotRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != wantRoot {
		t.Errorf("root = %q, want %q", root, repoDir)
	}

	// The runner must work from the subdirectory: jj -R does not search
	// parent directories, so a runner anchored at the cwd would fail here.
	if _, err := runner.BookmarkList(); err != nil {
		t.Errorf("runner from subdirectory: %v", err)
	}
}

func TestIntegration_WorkspaceRunnerOutsideRepo(t *testing.T) {
	checkJJ(t)

	t.Chdir(t.TempDir())

	_, _, err := workspaceRunner()
	if err == nil {
		t.Fatal("expected error outside a jj repository")
	}
	if !strings.Contains(err.Error(), "not in a jj repository") {
		t.Errorf("unexpected error: %v", err)
	}
}

// --- Test helpers ---

func checkJJ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("jj not found in PATH; install jj in CI (see .github/actions/setup-jj)")
		}
		t.Skip("jj not found in PATH, skipping integration test")
	}
}

func initTestRepoWithRemote(t *testing.T) (string, string) {
	t.Helper()

	remoteDir, err := os.MkdirTemp("", "jip-remote-*")
	if err != nil {
		t.Fatalf("creating remote dir: %v", err)
	}
	repoDir, err := os.MkdirTemp("", "jip-integration-*")
	if err != nil {
		t.Fatalf("creating repo dir: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(repoDir)
		os.RemoveAll(remoteDir)
	})

	// Bare git remote.
	gitCmd := exec.Command("git", "init", "--bare", remoteDir)
	if out, err := gitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	// Init jj repo.
	cmd := exec.Command("jj", "git", "init", repoDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("jj git init: %v\n%s", err, out)
	}

	jjRun(t, repoDir, "config", "set", "--repo", "user.email", "test@jip.dev")
	jjRun(t, repoDir, "config", "set", "--repo", "user.name", "Test User")
	jjRun(t, repoDir, "git", "remote", "add", "origin", remoteDir)

	// Initial commit and push.
	writeAndCommit(t, repoDir, "README.md", "# test repo", "initial commit")
	jjRun(t, repoDir, "bookmark", "set", "main", "-r", "@-")
	jjRun(t, repoDir, "git", "push", "--bookmark", "main")

	return repoDir, remoteDir
}

func jjRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("jj", append([]string{"-R", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("jj %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func getChangeID(t *testing.T, dir, rev string) string {
	t.Helper()
	out := jjRun(t, dir, "log", "--no-graph", "-r", rev, "-T", "change_id")
	return strings.TrimSpace(out)
}

func getCommitID(t *testing.T, dir, rev string) string {
	t.Helper()
	out := jjRun(t, dir, "log", "--no-graph", "-r", rev, "-T", "commit_id")
	return strings.TrimSpace(out)
}

// editFile rewrites a file in an existing change and leaves the working copy on
// a fresh child so the change resolves as @-.
func editFile(t *testing.T, dir, changeID, filename, content string) {
	t.Helper()
	jjRun(t, dir, "edit", changeID)
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644); err != nil {
		t.Fatalf("writing %s: %v", filename, err)
	}
	jjRun(t, dir, "new", changeID)
}

func assertPRRefsInBody(t *testing.T, pr *gh.PRInfo, shouldRef, shouldNotRef []*gh.PRInfo) {
	t.Helper()
	for _, ref := range shouldRef {
		s := fmt.Sprintf("#%d", ref.Number)
		if !strings.Contains(pr.Body, s) {
			t.Errorf("PR #%d (%s) body should reference %s but doesn't:\n%s",
				pr.Number, pr.Title, s, pr.Body)
		}
	}
	for _, ref := range shouldNotRef {
		s := fmt.Sprintf("#%d", ref.Number)
		if strings.Contains(pr.Body, s) {
			t.Errorf("PR #%d (%s) body should NOT reference %s but does:\n%s",
				pr.Number, pr.Title, s, pr.Body)
		}
	}
}

func writeAndCommit(t *testing.T, dir, filename, content, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0644); err != nil {
		t.Fatalf("writing %s: %v", filename, err)
	}
	jjRun(t, dir, "commit", "-m", message)
}

// singleStackPRNumbers returns the PR numbers of the single stack in the
// mock, bottom to top. Fails the test unless exactly one stack exists.
func singleStackPRNumbers(t *testing.T, m *mockService) []int {
	t.Helper()
	if len(m.stacks) != 1 {
		t.Fatalf("expected exactly 1 GitHub stack, got %d", len(m.stacks))
	}
	for _, st := range m.stacks {
		var nums []int
		for _, p := range st.PullRequests {
			nums = append(nums, p.Number)
		}
		return nums
	}
	return nil
}

func TestIntegration_SendNativeStackCreates(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two\n\nMore detail.")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{"@-"},
		stackMode: stackModeNative,
	}, &buf)
	if err != nil {
		t.Fatalf("send --stack=gh-native failed: %v\nOutput:\n%s", err, buf.String())
	}
	output := buf.String()
	t.Logf("Output:\n%s", output)

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 2 {
		t.Fatalf("expected 2 PRs, got %d", len(mock.prs))
	}
	bottom, top := mock.prs[1], mock.prs[2]

	// Bases must be chained: bottom targets main, top targets bottom's branch.
	if bottom.BaseRefName != "main" {
		t.Errorf("bottom PR base = %q, want main", bottom.BaseRefName)
	}
	if top.BaseRefName != bottom.HeadRefName {
		t.Errorf("top PR base = %q, want bottom head %q", top.BaseRefName, bottom.HeadRefName)
	}

	// One native stack with both PRs, bottom to top.
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{1, 2}) {
		t.Errorf("stack PRs = %v, want [1 2]", nums)
	}

	// Bodies carry the commit message and the pushed-commit marker, but no
	// jip stack navigation (GitHub's UI shows the stack).
	for _, pr := range mock.prs {
		if strings.Contains(pr.Body, "stacked PR") || strings.Contains(pr.Body, "PRs:") {
			t.Errorf("PR #%d body should not contain jip stack navigation:\n%s", pr.Number, pr.Body)
		}
		if !strings.Contains(pr.Body, "jip:pushed-commit=") {
			t.Errorf("PR #%d body missing pushed-commit marker:\n%s", pr.Number, pr.Body)
		}
	}
	if !strings.Contains(top.Body, "More detail.") {
		t.Errorf("top PR body missing commit message body:\n%s", top.Body)
	}

	if !strings.Contains(output, "GitHub stack #1: linked 2 PR(s)") {
		t.Errorf("expected stack link message in output, got:\n%s", output)
	}
}

func TestIntegration_SendNativeStackSplitsAtPrivateMerge(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)
	jjRun(t, repoDir, "config", "set", "--repo", "git.private-commits", "description(glob:'private:*')")

	// Two independent stacks are connected only by a private merge:
	// main -> A -> B -> C -> D --\
	// main -> X ---------------- private merge
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: A")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: B")
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: C")
	writeAndCommit(t, repoDir, "d.go", "package d", "feat: D")
	chainTip := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", "main")
	writeAndCommit(t, repoDir, "x.go", "package x", "feat: X")
	standalone := getChangeID(t, repoDir, "@-")

	jjRun(t, repoDir, "new", chainTip, standalone)
	writeAndCommit(t, repoDir, "merge.go", "package merge", "private: local merge")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{"@-"},
		stackMode: stackModeNative,
	}, &buf)
	if err != nil {
		t.Fatalf("send --stack=gh-native failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 5 {
		t.Fatalf("expected 5 PRs, got %d", len(mock.prs))
	}
	if len(mock.stacks) != 1 {
		t.Fatalf("expected one four-PR native stack and one standalone PR, got %d native stacks", len(mock.stacks))
	}

	var stack *gh.Stack
	for _, st := range mock.stacks {
		stack = st
	}
	if len(stack.PullRequests) != 4 {
		t.Fatalf("native stack has %d PRs, want 4", len(stack.PullRequests))
	}
	stackTitles := make(map[string]bool)
	for _, p := range stack.PullRequests {
		stackTitles[mock.prs[p.Number].Title] = true
	}
	for _, title := range []string{"feat: A", "feat: B", "feat: C", "feat: D"} {
		if !stackTitles[title] {
			t.Errorf("native stack missing %q", title)
		}
	}
	for _, pr := range mock.prs {
		if pr.Title == "feat: X" && pr.BaseRefName != "main" {
			t.Errorf("standalone PR base = %q, want main", pr.BaseRefName)
		}
	}
}

func TestIntegration_SendNativeStackAppend(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// New change on top of the stack: append, don't recreate.
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: part three")
	buf.Reset()
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if mock.addToStackCalls != 1 {
		t.Errorf("addToStackCalls = %d, want 1", mock.addToStackCalls)
	}
	if mock.unstackCalls != 0 {
		t.Errorf("unstackCalls = %d, want 0 (append must not recreate the stack)", mock.unstackCalls)
	}
	if mock.createStackCalls != 1 {
		t.Errorf("createStackCalls = %d, want 1", mock.createStackCalls)
	}
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{1, 2, 3}) {
		t.Errorf("stack PRs = %v, want [1 2 3]", nums)
	}
	if !strings.Contains(buf.String(), "GitHub stack #1: added 1 PR(s)") {
		t.Errorf("expected append message in output, got:\n%s", buf.String())
	}
}

func TestIntegration_SendNativeStackUpToDate(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	buf.Reset()
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.unstackCalls != 0 || mock.addToStackCalls != 0 || mock.createStackCalls != 1 {
		t.Errorf("unchanged resend must not touch the stack: unstack=%d add=%d create=%d",
			mock.unstackCalls, mock.addToStackCalls, mock.createStackCalls)
	}
	if !strings.Contains(buf.String(), "GitHub stack #1: up to date") {
		t.Errorf("expected up-to-date message in output, got:\n%s", buf.String())
	}
}

func TestIntegration_SendNativeStackRestructure(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: part three")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Remove the middle change: the append-only stack API cannot express
	// this, so jip must dissolve and recreate the stack.
	midID := getChangeID(t, repoDir, "@--")
	jjRun(t, repoDir, "abandon", "-r", midID)

	buf.Reset()
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if mock.unstackCalls != 1 {
		t.Errorf("unstackCalls = %d, want 1", mock.unstackCalls)
	}
	if mock.createStackCalls != 2 {
		t.Errorf("createStackCalls = %d, want 2", mock.createStackCalls)
	}
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{1, 3}) {
		t.Errorf("stack PRs = %v, want [1 3]", nums)
	}
	// The top PR must have been retargeted onto the bottom PR's branch.
	if mock.prs[3].BaseRefName != mock.prs[1].HeadRefName {
		t.Errorf("top PR base = %q, want %q", mock.prs[3].BaseRefName, mock.prs[1].HeadRefName)
	}
	if !strings.Contains(buf.String(), "Dissolved GitHub stack #1") {
		t.Errorf("expected dissolve message in output, got:\n%s", buf.String())
	}
}

func TestIntegration_SendNativeStackPartialSend(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: part three")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Re-send only the bottom two changes. The remote stack extends above
	// them, but nothing local contradicts it — jip must leave it alone rather
	// than dissolving a stack the user did not ask about.
	buf.Reset()
	opts.revsets = []string{"@--"}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("partial send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if mock.unstackCalls != 0 {
		t.Errorf("unstackCalls = %d, want 0", mock.unstackCalls)
	}
	if mock.createStackCalls != 1 {
		t.Errorf("createStackCalls = %d, want 1", mock.createStackCalls)
	}
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{1, 2, 3}) {
		t.Errorf("stack PRs = %v, want [1 2 3]", nums)
	}
	// The untouched top PR must keep its chained base.
	if mock.prs[3].BaseRefName != mock.prs[2].HeadRefName {
		t.Errorf("top PR base = %q, want %q", mock.prs[3].BaseRefName, mock.prs[2].HeadRefName)
	}
}

func TestIntegration_SendNativeStackInsertBelow(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	idBottom := getChangeID(t, repoDir, "@-")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")
	idTop := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Insert a new change between the two: an existing PR ends up above a
	// new one, which the append-only stack API cannot express — jip must
	// dissolve and recreate the stack, retargeting the top PR mid-run.
	jjRun(t, repoDir, "new", "--insert-after", idBottom)
	writeAndCommit(t, repoDir, "m.go", "package m", "feat: part one and a half")

	buf.Reset()
	opts.revsets = []string{idTop}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("second send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if mock.unstackCalls != 1 {
		t.Errorf("unstackCalls = %d, want 1", mock.unstackCalls)
	}
	if mock.createStackCalls != 2 {
		t.Errorf("createStackCalls = %d, want 2", mock.createStackCalls)
	}
	// Stack order is bottom to top: old bottom, inserted change, old top.
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{1, 3, 2}) {
		t.Errorf("stack PRs = %v, want [1 3 2]", nums)
	}
	// Bases must be re-chained through the inserted PR.
	if mock.prs[3].BaseRefName != mock.prs[1].HeadRefName {
		t.Errorf("inserted PR base = %q, want %q", mock.prs[3].BaseRefName, mock.prs[1].HeadRefName)
	}
	if mock.prs[2].BaseRefName != mock.prs[3].HeadRefName {
		t.Errorf("top PR base = %q, want %q", mock.prs[2].BaseRefName, mock.prs[3].HeadRefName)
	}
	if !strings.Contains(buf.String(), "Dissolved GitHub stack #1") {
		t.Errorf("expected dissolve message in output, got:\n%s", buf.String())
	}
}

func TestIntegration_SendNativeStackReorder(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, remoteDir := initTestRepoWithRemote(t)
	mock.remoteDir = remoteDir
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	idBottom := getChangeID(t, repoDir, "@-")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")
	idTop := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("first send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Swap the two changes. Pushing the old bottom on top of the old top
	// makes the old bottom's branch contain the old top's head, so GitHub
	// would mark the old top PR merged unless jip retargets it first.
	jjRun(t, repoDir, "rebase", "-r", idBottom, "--insert-after", idTop)

	buf.Reset()
	opts.revsets = []string{idBottom}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("reorder send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if len(mock.prs) != 2 {
		t.Errorf("expected the 2 existing PRs to be reused, got %d PRs", len(mock.prs))
	}
	for n, pr := range mock.prs {
		if pr.State != "OPEN" {
			t.Errorf("PR #%d state = %s, want OPEN", n, pr.State)
		}
	}
	if nums := singleStackPRNumbers(t, mock); !slices.Equal(nums, []int{2, 1}) {
		t.Errorf("stack PRs = %v, want [2 1]", nums)
	}
	if mock.prs[2].BaseRefName != "main" {
		t.Errorf("new bottom PR base = %q, want main", mock.prs[2].BaseRefName)
	}
	if mock.prs[1].BaseRefName != mock.prs[2].HeadRefName {
		t.Errorf("new top PR base = %q, want %q", mock.prs[1].BaseRefName, mock.prs[2].HeadRefName)
	}
}

func TestIntegration_SendDefaultWarnsOnChainedBase(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: part two")

	var buf bytes.Buffer
	opts := sendOpts{base: "main", remote: "origin", revsets: []string{"@-"}, stackMode: stackModeNative}
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("gh-native send failed: %v\nOutput:\n%s", err, buf.String())
	}

	// Switching back to default mode must not silently keep the top PR
	// targeting the bottom PR's branch — merging it would land there
	// instead of main. jip warns but does not retarget.
	buf.Reset()
	opts.stackMode = stackModeDefault
	if err := executeSend(runner, mock, opts, &buf); err != nil {
		t.Fatalf("default send failed: %v\nOutput:\n%s", err, buf.String())
	}
	t.Logf("Output:\n%s", buf.String())

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !strings.Contains(buf.String(), "warning: PR #2 targets") {
		t.Errorf("expected chained-base warning in output, got:\n%s", buf.String())
	}
	if mock.prs[2].BaseRefName != mock.prs[1].HeadRefName {
		t.Errorf("default mode must not retarget: PR #2 base = %q", mock.prs[2].BaseRefName)
	}
}

func TestIntegration_SendNativeStackNotEnabled(t *testing.T) {
	checkJJ(t)

	mock := newMockService() // stacksEnabled defaults to false
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: part one")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{"@-"},
		stackMode: stackModeNative,
	}, &buf)
	if err == nil {
		t.Fatal("expected error when stacked PRs are not enabled")
	}
	if !strings.Contains(err.Error(), "not enabled") || !strings.Contains(err.Error(), "stacksbeta") {
		t.Errorf("error should explain the preview gate, got: %v", err)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 0 {
		t.Errorf("no PRs must be created when the check fails, got %d", len(mock.prs))
	}
}

func TestIntegration_SendNativeStackSinglePR(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: standalone")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{"@-"},
		stackMode: stackModeNative,
	}, &buf)
	if err != nil {
		t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 1 {
		t.Fatalf("expected 1 PR, got %d", len(mock.prs))
	}
	if mock.createStackCalls != 0 || len(mock.stacks) != 0 {
		t.Errorf("a single PR must not create a stack (calls=%d, stacks=%d)",
			mock.createStackCalls, len(mock.stacks))
	}
}

func TestIntegration_SendNativeStackNonLinear(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	// A fork: two children on top of the same change.
	writeAndCommit(t, repoDir, "a.go", "package a", "feat: base change")
	idA := getChangeID(t, repoDir, "@-")
	writeAndCommit(t, repoDir, "b.go", "package b", "feat: branch B")
	idB := getChangeID(t, repoDir, "@-")
	jjRun(t, repoDir, "new", idA)
	writeAndCommit(t, repoDir, "c.go", "package c", "feat: branch C")
	idC := getChangeID(t, repoDir, "@-")

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		revsets:   []string{idB, idC},
		stackMode: stackModeNative,
	}, &buf)
	if err == nil {
		t.Fatal("expected error for non-linear stack in gh-native mode")
	}
	if !strings.Contains(err.Error(), "linear") {
		t.Errorf("error should mention linearity, got: %v", err)
	}
}

func TestIntegration_SendNativeStackCrossFork(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	mock.stacksEnabled = true
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	var buf bytes.Buffer
	err := executeSend(runner, mock, sendOpts{
		base:      "main",
		remote:    "origin",
		upstream:  "upstream",
		revsets:   []string{"@-"},
		stackMode: stackModeNative,
	}, &buf)
	if err == nil {
		t.Fatal("expected error for --upstream with gh-native stacks")
	}
	if !strings.Contains(err.Error(), "forks") {
		t.Errorf("error should mention forks, got: %v", err)
	}
}

// Several PR bookmarks require an explicit choice.
func TestIntegration_SendSeveralPRBookmarks(t *testing.T) {
	checkJJ(t)

	mock := newMockService()
	repoDir, _ := initTestRepoWithRemote(t)
	runner := jj.NewRunner(repoDir)

	writeAndCommit(t, repoDir, "a.go", "package a", "feat: initial feature")
	for _, b := range []string{"beta", "alpha"} {
		jjRun(t, repoDir, "bookmark", "set", b, "-r", "@-")
		jjRun(t, repoDir, "git", "push", "--bookmark", b)
		if _, err := mock.CreatePR(b, "main", "feat: initial feature", "", false); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		revset, want string
	}{
		{"beta", "beta"},
		{"beta@origin", "beta"},
	} {
		var buf bytes.Buffer
		if err := executeSend(runner, mock, sendOpts{
			base:    "main",
			remote:  "origin",
			revsets: []string{tc.revset},
		}, &buf); err != nil {
			t.Fatalf("send %s failed: %v\nOutput:\n%s", tc.revset, err, buf.String())
		}
		out := buf.String()
		if !strings.Contains(out, "PRs on other bookmarks") || !strings.Contains(out, fmt.Sprintf("using %q", tc.want)) {
			t.Errorf("send %s: expected warning choosing %q, got:\n%s", tc.revset, tc.want, out)
		}
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.prs) != 2 {
		t.Errorf("expected no new PRs, got %d", len(mock.prs))
	}
}

// Naming a bookmark without a PR must select it and report any PRs left alone.
func TestIntegration_SendNamedBookmarkWithoutPR(t *testing.T) {
	for _, name := range []string{"custom-feature", "jip/custom-feature"} {
		t.Run(name, func(t *testing.T) {
			checkJJ(t)
			mock := newMockService()
			repoDir, _ := initTestRepoWithRemote(t)
			runner := jj.NewRunner(repoDir)

			writeAndCommit(t, repoDir, "a.go", "package a", "feat: initial feature")
			jjRun(t, repoDir, "bookmark", "set", "existing-pr", name, "jip/unused", "-r", "@-")
			jjRun(t, repoDir, "git", "push", "--bookmark", "existing-pr")
			oldPR, err := mock.CreatePR("existing-pr", "main", "old title", "old body", false)
			if err != nil {
				t.Fatal(err)
			}

			var buf bytes.Buffer
			if err := executeSend(runner, mock, sendOpts{
				base: "main", remote: "origin", revsets: []string{name},
			}, &buf); err != nil {
				t.Fatalf("send failed: %v\nOutput:\n%s", err, buf.String())
			}

			mock.mu.Lock()
			defer mock.mu.Unlock()
			if len(mock.prs) != 2 || mock.prs[2].HeadRefName != name {
				t.Errorf("expected a new PR for %q, got %+v\nOutput:\n%s", name, mock.prs, buf.String())
			}
			if oldPR.Title != "old title" || oldPR.Body != "old body" || len(mock.comments[oldPR.Number]) != 0 {
				t.Error("the other bookmark's PR was modified")
			}
			for _, want := range []string{fmt.Sprintf("using %q", name), "existing-pr", "left untouched"} {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("expected warning containing %q, got:\n%s", want, buf.String())
				}
			}
		})
	}
}
