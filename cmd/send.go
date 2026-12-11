package cmd

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/omarkohl/jip/internal/auth"
	"github.com/omarkohl/jip/internal/config"
	gh "github.com/omarkohl/jip/internal/github"
	"github.com/omarkohl/jip/internal/jj"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"
)

var sendCmd = &cobra.Command{
	Use:     "send [revsets...]",
	Aliases: []string{"s"},
	Short:   "Create or update PRs for a stack of changes",
	Long: `Send creates or updates GitHub pull requests for each change in the
resolved stack. Each change gets its own PR targeting the base branch.

Default revset is @- (the last committed change and its ancestors up to base).

The --stack flag selects how stacks are represented: navigation rendered into
PR descriptions (default), GitHub's native stacked PRs (gh-native, requires
preview access), or a single PR for the stack tip (none).`,
	RunE:              runSend,
	ValidArgsFunction: completeJJRevsets,
}

func init() {
	rootCmd.AddCommand(sendCmd)
	sendCmd.Flags().StringP("base", "b", "trunk()", "Base branch (defaults to the repo's trunk branch, usually main)")
	sendCmd.Flags().String("remote", "origin", "Push remote name")
	sendCmd.Flags().String("bookmark-policy", "auto", "Bookmark naming: auto (generate missing names) or require (existing bookmarks only)")
	sendCmd.Flags().String("exclude-bookmarks", defaultExcludeBookmarks, "Boolean jj bookmark-template expression for bookmarks that must not be used")
	sendCmd.Flags().StringP("upstream", "u", "", "Upstream remote name or URL (use --upstream=value); bare --upstream means the \"upstream\" remote")
	sendCmd.Flags().Lookup("upstream").NoOptDefVal = "upstream"
	sendCmd.Flags().BoolP("dry-run", "n", false, "Show what would happen without making changes")
	sendCmd.Flags().Bool("overwrite-pr-body", false, "Overwrite conflicting PR bodies (not code or bookmark conflicts)")
	sendCmd.Flags().StringSliceP("reviewer", "r", nil, "Add reviewers (repeatable, comma-separated)")
	sendCmd.Flags().BoolP("draft", "d", false, "Create PRs as drafts")
	sendCmd.Flags().BoolP("existing", "x", false, "Only update PRs that already exist (skip new ones)")
	sendCmd.Flags().String("stack", stackModeDefault, "Stacking mode: default (stack navigation in PR descriptions), gh-native (GitHub's native stacked PRs, requires preview access), or none (send only the tip of each stack as a single PR)")
	sendCmd.Flags().Bool("no-stack", false, "Send only the tip of each stack as a single PR")
	_ = sendCmd.Flags().MarkDeprecated("no-stack", "use --stack=none")
	sendCmd.Flags().Bool("rebase", false, "Rebase the stack onto the base branch before sending")
	sendCmd.Flags().Bool("diff-since-jip", false, "Diff against jip's own last send (recorded in the PR) instead of the current remote head, so direct pushes by others don't distort the \"changes since\" comment")
	sendCmd.Flags().String("no-change-comment", "default", "Comment posted when an updated PR has no code changes: default (formatted comment), short (one plain line), or none")

	sendCmd.Flags().Bool("no-draft", false, "Create PRs ready for review, ignoring a configured draft")
	sendCmd.Flags().Bool("no-rebase", false, "Don't rebase before sending, ignoring a configured rebase")
	sendCmd.Flags().Bool("no-diff-since-jip", false, "Diff against the current remote head, ignoring a configured diff-since-jip")
	sendCmd.Flags().Bool("no-upstream", false, "Open PRs on the push remote, ignoring a configured upstream")
	sendCmd.Flags().Bool("no-reviewer", false, "Don't request reviewers, ignoring a configured reviewer")

	_ = sendCmd.RegisterFlagCompletionFunc("base", completeJJBookmarks)
	_ = sendCmd.RegisterFlagCompletionFunc("no-change-comment",
		cobra.FixedCompletions([]string{"default", "short", "none"}, cobra.ShellCompDirectiveNoFileComp))
	_ = sendCmd.RegisterFlagCompletionFunc("stack",
		cobra.FixedCompletions([]string{stackModeDefault, stackModeNative, stackModeNone}, cobra.ShellCompDirectiveNoFileComp))
}

// Stacking modes for the --stack flag.
const (
	defaultExcludeBookmarks = "normal_target.immutable()"
	stackModeDefault        = "default"   // stack navigation rendered into PR descriptions
	stackModeNative         = "gh-native" // GitHub's native stacked PRs (private preview)
	stackModeNone           = "none"      // single PR per stack tip, no stacking
)

// sendConfigKeys lists the send flags that may be set from config files.
// Per-invocation flags (--dry-run, --existing) are deliberately excluded.
var sendConfigKeys = map[string]bool{
	"bookmark-policy":   true,
	"exclude-bookmarks": true,
	"base":              true,
	"remote":            true,
	"upstream":          true,
	"draft":             true,
	"stack":             true,
	"no-stack":          true,
	"rebase":            true,
	"diff-since-jip":    true,
	"reviewer":          true,
	"no-change-comment": true,
}

// sendNegations maps a config key to the --no-<key> flag that cancels it on
// the command line. A key gets one when its "off" state has no natural value
// to type: a bool would need --key=false, a list or an optional string an
// empty argument. Keys with a meaningful value to pass instead (base, remote,
// stack, no-change-comment) don't need one.
//
// The deprecated --no-stack is not a negation of --stack (it is an alias for
// --stack=none) and deliberately has no entry here.
var sendNegations = map[string]string{
	"draft":          "no-draft",
	"rebase":         "no-rebase",
	"diff-since-jip": "no-diff-since-jip",
	"upstream":       "no-upstream",
	"reviewer":       "no-reviewer",
}

// sendNegated reports whether key was cancelled on the command line via its
// --no-<key> counterpart.
func sendNegated(flags *pflag.FlagSet, key string) bool {
	neg, ok := sendNegations[key]
	if !ok {
		return false
	}
	v, err := flags.GetBool(neg)
	return err == nil && v
}

// checkSendNegations rejects a flag and its --no- counterpart given together,
// which would leave the intent ambiguous.
func checkSendNegations(flags *pflag.FlagSet) error {
	for _, key := range slices.Sorted(maps.Keys(sendNegations)) {
		if !sendNegated(flags, key) {
			continue
		}
		if f := flags.Lookup(key); f != nil && f.Changed {
			return fmt.Errorf("--%s and --%s cannot be combined", key, sendNegations[key])
		}
	}
	return nil
}

// applySendConfig sets flag values from config files for flags that were not
// given on the command line, so CLI flags always win. A --no-<key> on the
// command line drops the configured value, leaving the flag at its default.
func applySendConfig(flags *pflag.FlagSet, cfg map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		if !sendConfigKeys[key] {
			return fmt.Errorf("unsupported config key %q (supported: %s)",
				key, strings.Join(slices.Sorted(maps.Keys(sendConfigKeys)), ", "))
		}
		f := flags.Lookup(key)
		if f.Changed || sendNegated(flags, key) {
			continue
		}
		if err := flags.Set(key, cfg[key]); err != nil {
			return fmt.Errorf("config key %q: %w", key, err)
		}
	}
	return nil
}

// checkUpstreamArgs catches likely "--upstream <value>" mistakes when the
// argument is not a valid revset. The optional flag value means pflag reads
// space-separated values as revsets and uses the "upstream" remote.
func checkUpstreamArgs(runner jj.Runner, upstream string, args []string, remotes map[string]string) error {
	if upstream != "upstream" {
		return nil
	}
	for _, a := range args {
		if _, ok := remotes[a]; ok || strings.Contains(a, "://") || strings.HasPrefix(a, "git@") {
			// Remote and bookmark names can be identical. Do not reject a
			// valid revset, even when it also looks like an upstream value.
			if _, err := runner.Log(a); err == nil {
				continue
			}
			return fmt.Errorf("%q looks like an upstream, not a revset — use --upstream=%s", a, a)
		}
	}
	return nil
}

// resolveStackMode reconciles the --stack flag with the deprecated --no-stack.
// CLI flags beat config values: --no-stack on the command line overrides a
// config-supplied stack key, while an explicit --stack overrides a
// config-supplied no-stack. stackSet reports whether --stack was set at all
// (CLI or config); noStackOnCLI whether --no-stack was given on the CLI.
func resolveStackMode(stack string, stackSet, noStack, noStackOnCLI bool) (string, error) {
	switch stack {
	case stackModeDefault, stackModeNative, stackModeNone:
	default:
		return "", fmt.Errorf("invalid --stack value %q (valid: %s, %s, %s)",
			stack, stackModeDefault, stackModeNative, stackModeNone)
	}
	if noStack && (noStackOnCLI || !stackSet) {
		return stackModeNone, nil
	}
	return stack, nil
}

// sendOpts holds configuration for the send pipeline.
type sendOpts struct {
	overwritePRBody  bool
	resolveBody      bodyConflictResolver
	bookmarkPolicy   string
	excludeBookmarks string
	base             string
	remote           string
	upstream         string // upstream remote URL (where PRs are opened); empty = same as remote
	upstreamRemote   string // upstream as a named remote (for fetching); empty when upstream is a URL
	pushOwner        string // owner parsed from push remote (for cross-fork head prefix)
	dryRun           bool
	draft            bool
	existing         bool
	stackMode        string // stackModeDefault (or ""), stackModeNative, or stackModeNone
	rebase           bool
	diffSinceJip     bool
	noChangeComment  string // "default" (or ""), "short", or "none"
	reviewers        []string
	revsets          []string
}

// skippedEntry records a change that was pre-skipped (before bookmark creation).
type skippedEntry struct {
	change *jj.Change
	reason skipReason
}

// changeState tracks the state of each change through the send pipeline.
type changeState struct {
	bodyResolution gh.BodyResolution
	bodyBeforePush string
	change         *jj.Change
	bookmark       jj.ChangeBookmark
	pr             *gh.PRInfo // nil if no existing PR
	isNew          bool       // true if PR was just created
	changed        bool       // true if existing PR was modified (title, body, or interdiff)
}

// skipReason records why a change was skipped during send.
type skipReason struct {
	reason   string
	ancestor string // non-empty when skipped because an ancestor was skipped
	// benign marks skips that are expected rather than failures (private
	// commits, up-to-date PRs). Benign skips are reported but do not cause a
	// non-zero exit. Cascades inherit benign-ness from their ancestor.
	benign bool
}

func runSend(cmd *cobra.Command, args []string) error {
	runner, repoRoot, err := workspaceRunner()
	if err != nil {
		return err
	}

	// Record which stack flags came from the command line before config
	// application marks config-supplied flags as changed too.
	stackOnCLI := cmd.Flags().Changed("stack")
	noStackOnCLI := cmd.Flags().Changed("no-stack")
	if stackOnCLI && noStackOnCLI {
		return fmt.Errorf("--no-stack is deprecated and cannot be combined with --stack (use --stack=none)")
	}
	if err := checkSendNegations(cmd.Flags()); err != nil {
		return err
	}
	upstreamOnCLI := cmd.Flags().Changed("upstream")

	// Apply config file values to flags not set on the command line.
	cfg, err := config.Load(repoRoot)
	if err != nil {
		return err
	}
	if err := applySendConfig(cmd.Flags(), cfg); err != nil {
		return err
	}

	base, _ := cmd.Flags().GetString("base")
	remote, _ := cmd.Flags().GetString("remote")
	upstream, _ := cmd.Flags().GetString("upstream")
	bookmarkPolicy, _ := cmd.Flags().GetString("bookmark-policy")
	excludeBookmarks, _ := cmd.Flags().GetString("exclude-bookmarks")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	overwritePRBody, _ := cmd.Flags().GetBool("overwrite-pr-body")
	var resolveBody bodyConflictResolver
	if input, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(input.Fd())) {
		resolveBody = promptBodyConflict(input, cmd.OutOrStdout())
	}
	reviewers, _ := cmd.Flags().GetStringSlice("reviewer")
	// Trim whitespace from each reviewer (e.g. "-r alice, bob").
	var cleanReviewers []string
	for _, r := range reviewers {
		r = strings.TrimSpace(r)
		if r != "" {
			cleanReviewers = append(cleanReviewers, r)
		}
	}
	reviewers = cleanReviewers
	draft, _ := cmd.Flags().GetBool("draft")
	existing, _ := cmd.Flags().GetBool("existing")
	stackFlag, _ := cmd.Flags().GetString("stack")
	noStack, _ := cmd.Flags().GetBool("no-stack")
	stackMode, err := resolveStackMode(stackFlag, cmd.Flags().Changed("stack"), noStack, noStackOnCLI)
	if err != nil {
		return err
	}
	rebase, _ := cmd.Flags().GetBool("rebase")
	diffSinceJip, _ := cmd.Flags().GetBool("diff-since-jip")
	noChangeComment, _ := cmd.Flags().GetString("no-change-comment")
	switch noChangeComment {
	case "default", "short", "none":
	default:
		return fmt.Errorf("invalid --no-change-comment value %q (valid: default, short, none)", noChangeComment)
	}
	w := cmd.OutOrStdout()

	revsets := args
	if len(revsets) == 0 {
		revsets = []string{"@-"}
	}

	// 1. Resolve auth.
	token, source := auth.ResolveToken(defaultHost)
	if token == "" {
		return fmt.Errorf("not authenticated — run 'jip auth login' or set GH_TOKEN")
	}
	_, _ = fmt.Fprintf(w, "Auth: %s\n", source)

	// 2. Detect repo from remote.
	remoteData, err := runner.GitRemoteList()
	if err != nil {
		return fmt.Errorf("listing remotes: %w", err)
	}
	remotes := jj.ParseRemoteList(remoteData)
	remoteURL, ok := remotes[remote]
	if !ok {
		return fmt.Errorf("remote %q not found (available: %v)", remote, remotes)
	}
	if upstreamOnCLI {
		if err := checkUpstreamArgs(runner, upstream, args, remotes); err != nil {
			return err
		}
	}

	// Resolve upstream URL: if set, PRs target that repo; otherwise same as push remote.
	upstreamURL := remoteURL
	upstreamIsRemote := false // true when --upstream is a remote name (not a URL)
	if upstream != "" {
		if strings.Contains(upstream, "://") || strings.Contains(upstream, "@") {
			upstreamURL = upstream
		} else if u, ok := remotes[upstream]; ok {
			upstreamURL = u
			upstreamIsRemote = true
		} else {
			return fmt.Errorf("upstream remote %q not found (available: %v)", upstream, remotes)
		}
	}

	// github.com only: do not honor GITHUB_API_URL (GHES Actions sets it to
	// the enterprise host, which would send a github.com token elsewhere).
	client, err := gh.NewClient(token, upstreamURL, "")
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "Repo: %s/%s\n", client.Owner(), client.Repo())

	// For cross-fork PRs, parse the push remote owner to prefix the head ref.
	var pushOwner string
	if upstream != "" {
		pushOwner, _, err = gh.ParseRepoFromURL(remoteURL)
		if err != nil {
			return fmt.Errorf("parsing push remote URL: %w", err)
		}
	}

	var upstreamRemoteName string
	if upstreamIsRemote {
		upstreamRemoteName = upstream
	}

	return executeSend(runner, client, sendOpts{
		overwritePRBody:  overwritePRBody,
		resolveBody:      resolveBody,
		bookmarkPolicy:   bookmarkPolicy,
		excludeBookmarks: excludeBookmarks,
		base:             base,
		remote:           remote,
		upstream:         upstream,
		upstreamRemote:   upstreamRemoteName,
		pushOwner:        pushOwner,
		dryRun:           dryRun,
		draft:            draft,
		existing:         existing,
		stackMode:        stackMode,
		rebase:           rebase,
		diffSinceJip:     diffSinceJip,
		noChangeComment:  noChangeComment,
		reviewers:        reviewers,
		revsets:          revsets,
	}, w)
}

// workspaceRunner locates the jj workspace containing the current working
// directory and returns a Runner anchored at its root, plus the root path.
// jj's -R flag does not search parent directories, so anchoring the runner at
// the workspace root (rather than the cwd) is what lets jip run from a
// subdirectory of the repository.
func workspaceRunner() (jj.Runner, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", fmt.Errorf("getting cwd: %w", err)
	}
	root, err := jj.WorkspaceRoot(cwd)
	if err != nil {
		return nil, "", err
	}
	if root == "" {
		return nil, "", fmt.Errorf("%s is not in a jj repository", cwd)
	}
	return jj.NewRunner(root), root, nil
}

// executeSend runs the core send algorithm: resolve stacks, ensure bookmarks,
// push branches, and create/update PRs.
func executeSend(runner jj.Runner, client gh.Service, opts sendOpts, w io.Writer) error {
	if opts.bookmarkPolicy == "" {
		opts.bookmarkPolicy = "auto"
	}
	if opts.bookmarkPolicy != "auto" && opts.bookmarkPolicy != "require" {
		return fmt.Errorf("invalid --bookmark-policy %q (use auto or require)", opts.bookmarkPolicy)
	}
	if opts.excludeBookmarks == "" {
		opts.excludeBookmarks = defaultExcludeBookmarks
	}
	if opts.dryRun {
		if opts.rebase {
			return fmt.Errorf("--dry-run cannot predict a rebase: rebase with jj first, then run `jip send --dry-run --no-rebase`")
		}
		_, _ = fmt.Fprintln(w, "Dry run — using current local and remote-tracking state; no fetch, bookmark, push, or PR changes.")
		runner = &previewRunner{Runner: runner, w: w}
		client = newPreviewService(client, w)
	}
	if opts.stackMode == "" {
		opts.stackMode = stackModeDefault
	}

	// gh-native mode: fail fast, before mutating anything.
	if opts.stackMode == stackModeNative {
		if opts.upstream != "" {
			return fmt.Errorf("--stack=gh-native does not support --upstream: GitHub native stacks cannot span forks")
		}
		enabled, err := client.StacksEnabled()
		if err != nil {
			return err
		}
		if !enabled {
			return fmt.Errorf("GitHub native stacked PRs are not enabled for %s/%s — the feature is a private preview (https://gh.io/stacksbeta); use --stack=default until the repository is enrolled",
				client.Owner(), client.Repo())
		}
	}

	// Fetch from remote (and upstream if it's a named remote).
	_, _ = fmt.Fprintf(w, "Fetching %s...\n", opts.remote)
	if err := runner.GitFetch(opts.remote); err != nil {
		return fmt.Errorf("fetching %s: %w", opts.remote, err)
	}
	if opts.upstreamRemote != "" && opts.upstreamRemote != opts.remote {
		_, _ = fmt.Fprintf(w, "Fetching %s...\n", opts.upstreamRemote)
		if err := runner.GitFetch(opts.upstreamRemote); err != nil {
			return fmt.Errorf("fetching %s: %w", opts.upstreamRemote, err)
		}
	}
	return executeFetchedSend(runner, client, opts, w, nil)
}

// executeFetchedSend can replan after a rebase without fetching again. Explicit
// bookmark choices survive even when the original revsets no longer resolve to
// the rewritten commits (commit hashes and remote bookmarks, for example).
func executeFetchedSend(runner jj.Runner, client gh.Service, opts sendOpts, w io.Writer, named map[string]bool) error {
	repoFullName := client.Owner() + "/" + client.Repo()

	// 2. Resolve stacks.
	dags, err := jj.ResolveStacks(runner, opts.revsets, opts.base)
	if err != nil {
		return fmt.Errorf("resolving stacks: %w", err)
	}
	if len(dags) == 0 {
		_, _ = fmt.Fprintln(w, "No changes to send.")
		return nil
	}

	// If --stack=none, reduce each DAG to its tip (leaf) change only.
	if opts.stackMode == stackModeNone {
		for i, dag := range dags {
			leaves := dag.LeafChanges()
			if len(leaves) != 1 {
				return fmt.Errorf("--stack=none requires a linear stack (found %d tips in one DAG)", len(leaves))
			}
			tip := leaves[0]
			dags[i] = &jj.ChangeDAG{
				Changes: []*jj.Change{tip},
				ByID:    map[string]*jj.Change{tip.ChangeID: tip},
			}
		}
	}

	// 3. Pre-skip: remove changes that must not be pushed (empty description,
	// private commits) plus their descendants, before creating bookmarks.
	preSkipIDs := make(map[string]skipReason)

	// Detect private commits using jj's own revset evaluation.
	privateIDs, err := jj.FindPrivateChanges(runner, dags)
	if err != nil {
		_, _ = fmt.Fprintf(w, "warning: could not check for private commits: %v\n", err)
	}
	for id := range privateIDs {
		preSkipIDs[id] = skipReason{
			reason: "private (matches git.private-commits)",
			benign: true,
		}
	}

	// Detect empty descriptions + propagate to descendants.
	// DAGs are topologically sorted (roots first), so ancestor propagation works.
	for _, dag := range dags {
		for _, c := range dag.Changes {
			if _, ok := preSkipIDs[c.ChangeID]; ok {
				continue
			}
			for _, pid := range c.ParentIDs {
				if pr, ok := preSkipIDs[pid]; ok {
					preSkipIDs[c.ChangeID] = skipReason{
						reason:   "skipped because ancestor was skipped",
						ancestor: pid,
						benign:   pr.benign,
					}
					break
				}
			}
			if _, ok := preSkipIDs[c.ChangeID]; ok {
				continue
			}
			if strings.TrimSpace(c.Description) == "" {
				preSkipIDs[c.ChangeID] = skipReason{
					reason: "change has no description — add a commit message before sending",
				}
			}
		}
	}

	// Collect pre-skipped changes for reporting; filter DAGs.
	var preSkippedChanges []skippedEntry
	if len(preSkipIDs) > 0 {
		for _, dag := range dags {
			for _, c := range dag.Changes {
				if r, ok := preSkipIDs[c.ChangeID]; ok {
					preSkippedChanges = append(preSkippedChanges, skippedEntry{change: c, reason: r})
				}
			}
		}
		var filteredDAGs []*jj.ChangeDAG
		for _, dag := range dags {
			if fd := jj.FilterDAG(dag, preSkipIDs); fd != nil {
				filteredDAGs = append(filteredDAGs, fd)
			}
		}
		dags = filteredDAGs
		if len(dags) == 0 && !opts.dryRun {
			printPreSkippedChanges(w, preSkippedChanges)
			if n := nonBenignSkips(nil, nil, preSkippedChanges); n > 0 {
				return fmt.Errorf("%d change(s) skipped — nothing to send", n)
			}
			_, _ = fmt.Fprintf(w, "\nNothing to send.\n")
			return nil
		}
	}

	// 4. Get existing bookmarks.
	bookmarkData, err := runner.BookmarkList()
	if err != nil {
		return fmt.Errorf("listing bookmarks: %w", err)
	}
	bookmarks, err := jj.ParseBookmarkList(bookmarkData)
	if err != nil {
		return fmt.Errorf("parsing bookmarks: %w", err)
	}
	excluded, err := runner.ExcludedBookmarks(opts.excludeBookmarks)
	if err != nil {
		return err
	}

	// Resolve base revset to a concrete remote bookmark name for GitHub.
	// GH's PR API needs a branch name; jj ops above can use the revset directly.
	baseRemote := opts.remote
	if opts.upstreamRemote != "" {
		baseRemote = opts.upstreamRemote
	}
	baseBranch, baseCandidates, err := jj.ResolveBaseBranch(runner, opts.base, bookmarks, baseRemote)
	if err != nil {
		return err
	}
	if len(baseCandidates) > 1 {
		_, _ = fmt.Fprintf(w, "Base %q matches bookmarks %s; using %q (pass --base <bookmark> to choose another)\n",
			opts.base, strings.Join(baseCandidates, ", "), baseBranch)
	}
	excluded[baseBranch] = true

	// Build lookup: collect all remote branches, query GitHub for existing PRs.
	bookmarkByName := make(map[string]*jj.BookmarkInfo, len(bookmarks))
	for i := range bookmarks {
		bookmarkByName[bookmarks[i].Name] = &bookmarks[i]
	}

	var remoteBranches []string
	remoteBranchSet := make(map[string]bool)
	for _, dag := range dags {
		for _, change := range dag.Changes {
			for _, bName := range change.Bookmarks {
				bi, ok := bookmarkByName[bName]
				if !ok {
					continue
				}
				if _, hasRemote := bi.Remotes[opts.remote]; hasRemote && !remoteBranchSet[bName] {
					remoteBranches = append(remoteBranches, bName)
					remoteBranchSet[bName] = true
				}
			}
		}
	}

	var prMap map[string]*gh.PRInfo
	if len(remoteBranches) > 0 {
		prMap, err = client.LookupPRsByBranch(remoteBranches)
		if err != nil {
			return fmt.Errorf("looking up PRs: %w", err)
		}
	} else {
		prMap = make(map[string]*gh.PRInfo)
	}

	// 5. Process each DAG: ensure bookmarks.
	var allStates []changeState
	if named == nil {
		named = jj.LiteralBookmarks(opts.revsets, bookmarks)
	}
	for name := range named {
		if excluded[name] {
			return fmt.Errorf("bookmark %q is excluded; select an eligible bookmark or change exclude-bookmarks", name)
		}
		bi := bookmarkByName[name]
		if bi == nil || !bi.Present || bi.Conflict || bi.Target == "" {
			return fmt.Errorf("bookmark %q has no unambiguous local target; create or resolve the local bookmark before sending", name)
		}
		for remote, rs := range bi.Remotes {
			if slices.Contains(opts.revsets, name+"@"+remote) && rs.Target != bi.Target {
				return fmt.Errorf("bookmark %q differs from %s@%s; select the local bookmark or reconcile the targets before sending", name, name, remote)
			}
		}
	}
	var assignmentErrors []string

	for _, dag := range dags {
		// All eligible local bookmarks may be reused. Explicit choices win,
		// followed by an existing PR; ties require a user choice.
		shouldUse := func(changeID, bookmark string) bool {
			return !excluded[bookmark] && (!opts.existing || prMap[bookmark] != nil || named[bookmark])
		}

		priority := func(bookmark string) int {
			switch {
			case named[bookmark]:
				return 2
			case prMap[bookmark] != nil:
				return 1
			}
			return 0
		}

		results, err := jj.PlanBookmarks(dag, bookmarks, opts.remote, shouldUse, priority, !opts.existing, opts.bookmarkPolicy == "require")
		if err != nil {
			assignmentErrors = append(assignmentErrors, err.Error())
			continue
		}

		// Map change ID -> bookmark result.
		bmByChange := make(map[string]jj.ChangeBookmark, len(results))
		for _, r := range results {
			bmByChange[r.ChangeID] = r
		}

		for _, change := range dag.Changes {
			bm := bmByChange[change.ChangeID]
			warnOtherPRBookmarks(w, change, bm, prMap)
			existingPR := prMap[bm.Bookmark]
			allStates = append(allStates, changeState{
				change:   change,
				bookmark: bm,
				pr:       existingPR,
			})
		}
	}
	if len(assignmentErrors) > 0 {
		return fmt.Errorf("%s", strings.Join(assignmentErrors, "\n"))
	}

	// Filter to existing PRs only when --existing is set.
	if opts.existing {
		var filtered []changeState
		for _, s := range allStates {
			if s.pr != nil {
				filtered = append(filtered, s)
			}
		}
		skipped := len(allStates) - len(filtered)
		if skipped > 0 {
			_, _ = fmt.Fprintf(w, "\nSkipping %d change(s) without existing PRs.\n", skipped)
		}
		allStates = filtered
		if len(allStates) == 0 {
			_, _ = fmt.Fprintln(w, "No existing PRs to update.")
			return nil
		}
	}

	// 6. Detect diverged/behind bookmarks and skip them (plus descendants).
	skippedIDs := make(map[string]skipReason)

	for _, s := range allStates {
		// Check if any parent was skipped.
		for _, pid := range s.change.ParentIDs {
			if pr, ok := skippedIDs[pid]; ok {
				skippedIDs[s.change.ChangeID] = skipReason{
					reason:   "skipped because ancestor was skipped",
					ancestor: pid,
					benign:   pr.benign,
				}
				break
			}
		}
		if _, ok := skippedIDs[s.change.ChangeID]; ok {
			continue // already marked via ancestor
		}
		if s.change.Conflict {
			skippedIDs[s.change.ChangeID] = skipReason{
				reason: "change has conflicts — resolve before sending",
			}
		} else if s.bookmark.Displaced {
			skippedIDs[s.change.ChangeID] = skipReason{
				reason: "remote is ahead of local — pull changes or reset the bookmark",
			}
		} else if s.bookmark.Conflict {
			skippedIDs[s.change.ChangeID] = skipReason{
				reason: "local and remote have diverged — resolve with `jj bookmark set` or force-push",
			}
		}
	}

	var activeStates, skippedStates []changeState
	for _, s := range allStates {
		if _, ok := skippedIDs[s.change.ChangeID]; ok {
			skippedStates = append(skippedStates, s)
		} else {
			activeStates = append(activeStates, s)
		}
	}

	// GitHub native stacks cannot express branching or merging dependency
	// graphs — each stack must be a single linear chain.
	if opts.stackMode == stackModeNative {
		if err := checkLinearStacks(activeStates); err != nil {
			return err
		}
	}
	// Validate all assignments before rewriting the stack. Resolve and plan
	// again afterwards because rebasing changes commit IDs and sync states.
	if opts.rebase {
		// Keep the selected change identities, not revision expressions that can
		// select obsolete commits or a different graph after the rewrite.
		data, err := runner.Log("(" + strings.Join(opts.revsets, " | ") + ")")
		if err != nil {
			return fmt.Errorf("resolving rebase selection: %w", err)
		}
		selected, err := jj.ParseChanges(data)
		if err != nil {
			return fmt.Errorf("parsing rebase selection: %w", err)
		}
		_, _ = fmt.Fprintf(w, "Rebasing onto %s...\n", opts.base)
		if err := runner.Rebase(opts.revsets, opts.base); err != nil {
			return fmt.Errorf("rebasing onto %s: %w", opts.base, err)
		}
		opts.rebase = false
		opts.revsets = make([]string, len(selected))
		for i, change := range selected {
			opts.revsets[i] = change.ChangeID
		}
		return executeFetchedSend(runner, client, opts, w, named)
	}

	// Resolve uncertain body ownership before any push or PR mutation.
	var ready []changeState
	for _, s := range activeStates {
		var skippedParent string
		for _, pid := range s.change.ParentIDs {
			if _, ok := skippedIDs[pid]; ok {
				skippedParent = pid
				break
			}
		}
		if skippedParent != "" {
			skippedIDs[s.change.ChangeID] = skipReason{reason: "skipped because ancestor was skipped", ancestor: skippedParent}
			skippedStates = append(skippedStates, s)
			continue
		}
		if err := gh.ValidatePRContent(s.change.Body()); err != nil {
			return fmt.Errorf("change %.12s: %w", s.change.ChangeID, err)
		}
		if s.pr != nil {
			s.bodyBeforePush = s.pr.Body
			if err := resolveBodyConflict(&s, opts); err != nil {
				return err
			}
			if s.bodyResolution == gh.BodySkip {
				skippedIDs[s.change.ChangeID] = skipReason{reason: "PR body conflict: skipped by user"}
				skippedStates = append(skippedStates, s)
				continue
			}
			if _, err := gh.MergePRBody(s.pr.Body, "", s.bodyResolution); err != nil {
				return fmt.Errorf("PR #%d body: %w", s.pr.Number, err)
			}
		}
		ready = append(ready, s)
	}
	activeStates = ready
	var template string
	for _, s := range activeStates {
		if s.pr == nil {
			template, err = sendTemplate(runner, opts, baseBranch, w)
			if err != nil {
				return err
			}
			break
		}
	}

	// 7. gh-native: inspect the stacks the existing PRs belong to, and dissolve
	// any that the append-only stacks API can no longer express (reorders,
	// mid-stack inserts/removals, base changes) before any PR base is touched.
	// Then detach PRs based on a change now above them: pushing would
	// otherwise make that base branch contain the PR's head, and GitHub would
	// mark the PR merged.
	var stackPlans []nativeStackPlan
	if opts.stackMode == stackModeNative && len(activeStates) > 0 {
		groups := stackGroups(activeStates)
		stackPlans, err = prepareNativeStacks(client, groups, baseBranch, w)
		if err != nil {
			return err
		}
		if err := detachStaleBases(client, groups, baseBranch); err != nil {
			return err
		}
	}

	if len(activeStates) > 0 {
		for _, s := range activeStates {
			if s.bookmark.IsNew {
				if err := runner.BookmarkSet(s.bookmark.Bookmark, s.change.ChangeID); err != nil {
					return fmt.Errorf("creating bookmark: %w", err)
				}
			}
		}
		// 8. Push bookmarks. Try batch first; on failure, push individually
		// so that independent bookmarks can still proceed.
		var pushBookmarks []string
		for _, s := range activeStates {
			pushBookmarks = append(pushBookmarks, s.bookmark.Bookmark)
		}
		_, _ = fmt.Fprintf(w, "\nPushing %d bookmark(s)...\n", len(pushBookmarks))

		if err := runner.GitPush(pushBookmarks, opts.remote); err != nil {
			// Batch push failed — try each bookmark individually.
			_, _ = fmt.Fprintf(w, "Batch push failed, retrying individually...\n")
			pushFailed := make(map[string]string) // changeID -> error
			// Build bookmark→changeID map.
			bmToChange := make(map[string]string, len(activeStates))
			for _, s := range activeStates {
				bmToChange[s.bookmark.Bookmark] = s.change.ChangeID
			}
			for _, s := range activeStates {
				// Skip if an ancestor already failed.
				ancestorFailed := false
				for _, pid := range s.change.ParentIDs {
					if _, ok := pushFailed[pid]; ok {
						ancestorFailed = true
						break
					}
				}
				if ancestorFailed {
					pushFailed[s.change.ChangeID] = "skipped because ancestor could not be pushed"
					continue
				}
				if err := runner.GitPush([]string{s.bookmark.Bookmark}, opts.remote); err != nil {
					pushFailed[s.change.ChangeID] = extractPushError(err)
				}
			}
			if len(pushFailed) > 0 {
				var newActive []changeState
				for _, s := range activeStates {
					if reason, failed := pushFailed[s.change.ChangeID]; failed {
						skippedIDs[s.change.ChangeID] = skipReason{reason: reason}
						skippedStates = append(skippedStates, s)
					} else {
						newActive = append(newActive, s)
					}
				}
				activeStates = newActive
				// The stack groups changed shape — plan again.
				if opts.stackMode == stackModeNative && len(activeStates) > 0 {
					stackPlans, err = prepareNativeStacks(client, stackGroups(activeStates), baseBranch, w)
					if err != nil {
						return err
					}
				}
			}
		}
	}

	var bodyErrs []error
	if len(activeStates) > 0 {
		// 9. Create/update PRs.
		groups := stackGroups(activeStates)
		desiredBase := chainedBases(groups, baseBranch, opts.stackMode == stackModeNative)
		activeBookmarks := make(map[string]bool, len(activeStates))
		for _, s := range activeStates {
			activeBookmarks[s.bookmark.Bookmark] = true
		}

		for i := range activeStates {
			s := &activeStates[i]
			if s.pr != nil {
				// Existing PR — update title if changed, post interdiff comment.
				if s.pr.Title != s.change.Title() {
					title := s.change.Title()
					if err := client.UpdatePR(s.pr.Number, gh.UpdatePROpts{Title: &title}); err != nil {
						return fmt.Errorf("updating PR #%d title: %w", s.pr.Number, err)
					}
					s.changed = true
				}

				// Retarget the PR when its base does not match the chain
				// (gh-native) — e.g. a new change was inserted below it. In the
				// other modes jip must not override a base the user chose, so
				// it only warns, and only when the base looks like a leftover
				// chained base from an earlier gh-native send (it points at
				// another branch in this send, so merging would land there
				// instead of the base branch).
				if base := desiredBase[s.change.ChangeID]; s.pr.BaseRefName != base {
					switch {
					case opts.stackMode == stackModeNative:
						if err := client.UpdatePR(s.pr.Number, gh.UpdatePROpts{Base: &base}); err != nil {
							return fmt.Errorf("updating PR #%d base: %w", s.pr.Number, err)
						}
						s.pr.BaseRefName = base
						s.changed = true
					case activeBookmarks[s.pr.BaseRefName]:
						_, _ = fmt.Fprintf(w, "  warning: PR #%d targets %q, not %q — if this is a leftover from --stack=gh-native, retarget the PR on GitHub or re-send with --stack=gh-native\n",
							s.pr.Number, s.pr.BaseRefName, base)
					}
				}

				// Post "changes since" comment. By default the base is the old
				// remote commit; with --diff-since-jip it is jip's own previous
				// push (recorded in the PR body), so direct pushes by others
				// don't distort the diff.
				bi := bookmarkByName[s.bookmark.Bookmark]
				if bi != nil {
					if rs, ok := bi.Remotes[opts.remote]; ok {
						if err := postChangesComment(runner, client, s, rs.Target, repoFullName, baseBranch, opts, w); err != nil {
							return err
						}
					}
				}
			} else {
				// New PR — create it.
				title := s.change.Title()
				if title == "" {
					title = fmt.Sprintf("jip: %.12s", s.change.ChangeID)
				}
				head := s.bookmark.Bookmark
				if opts.pushOwner != "" {
					head = opts.pushOwner + ":" + head
				}
				initialBody, err := gh.MergePRBody(template, gh.WithPushedCommitMarker(s.change.Body(), s.change.CommitID), "")
				if err != nil {
					return err
				}
				pr, err := client.CreatePR(head, desiredBase[s.change.ChangeID], title, initialBody, opts.draft)
				if err != nil {
					return fmt.Errorf("creating PR for %s: %w", s.change.ChangeID, err)
				}
				s.pr = pr
				s.bodyBeforePush = initialBody
				s.isNew = true

				if len(opts.reviewers) > 0 {
					if err := client.RequestReviewers(pr.Number, opts.reviewers); err != nil {
						_, _ = fmt.Fprintf(w, "  warning: failed to add reviewers to #%d: %v\n", pr.Number, err)
					}
				}
			}
		}

		// 9a. gh-native: link the PRs into native GitHub stacks now that every
		// PR exists with a chained base.
		if opts.stackMode == stackModeNative {
			if err := finalizeNativeStacks(client, groups, stackPlans, w); err != nil {
				return err
			}
		}

		// 10. Update all PR bodies plus the invisible pushed-commit marker that
		// records this push for a later --diff-since-jip. Stack navigation is
		// rendered into the body only in default mode: with gh-native stacks
		// GitHub's own UI shows the stack, and with --stack=none there is none.
		//
		// Each PR's stack only includes its ancestors and descendants (its
		// dependency chain), not unrelated branches in the same DAG.
		bodyNav := opts.stackMode == stackModeDefault
		var perChangeStack [][]int
		if bodyNav {
			perChangeStack = computeStackPRs(activeStates)
		}
		for i := range activeStates {
			s := &activeStates[i]
			body := s.change.Body()
			if bodyNav {
				body = gh.BuildStackedPRBody(
					s.change.CommitID,
					repoFullName,
					s.pr.Number,
					perChangeStack[i],
					s.change.Body(),
				)
			}
			body = gh.WithPushedCommitMarker(body, s.change.CommitID)
			// Code is already pushed: one failed body must not leave the
			// navigation and commit records of the other PRs stale.
			if err := updateOwnedBody(client, s, body); err != nil {
				bodyErrs = append(bodyErrs, err)
			}
		}

		// 11. Print summary. PRs that ended up unchanged (branch already up to
		// date and body already correct) move to the Skipped section with reason
		// up-to-date — nothing was actually done for them, so reporting them as
		// "sent" would be noise.
		var sentStates []changeState
		for _, s := range activeStates {
			if s.isNew || s.changed {
				sentStates = append(sentStates, s)
			} else {
				skippedIDs[s.change.ChangeID] = skipReason{reason: "up-to-date", benign: true}
				skippedStates = append(skippedStates, s)
			}
		}

		if len(sentStates) > 0 {
			verb := "sent"
			if opts.dryRun {
				verb = "would be sent"
			}
			_, _ = fmt.Fprintf(w, "\n%d PR(s) %s:\n\n", len(sentStates), verb)
			for _, s := range sentStates {
				action := "updated"
				if s.isNew {
					action = "created"
				}
				_, _ = fmt.Fprintf(w, "  #%-4d %s  %s\n", s.pr.Number, action, s.pr.URL)
				_, _ = fmt.Fprintf(w, "         %.12s  %s\n", s.change.ChangeID, s.change.Title())
			}
		}
	}

	if len(skippedStates) > 0 || len(preSkippedChanges) > 0 {
		printAllSkipped(w, skippedStates, skippedIDs, preSkippedChanges)
	}
	// Only non-benign skips (conflicts, divergence, missing description, …)
	// constitute a failure. Private commits and up-to-date PRs are expected.
	if n := nonBenignSkips(skippedStates, skippedIDs, preSkippedChanges); n > 0 {
		bodyErrs = append(bodyErrs, fmt.Errorf("%d change(s) skipped", n))
	}
	return errors.Join(bodyErrs...)
}

// postChangesComment posts the "changes since" comment for an updated PR.
//
// The interdiff base is, in order of preference:
//   - with --diff-since-jip: the commit jip recorded in the PR body (the
//     pushed-commit marker, or the legacy "Only review commit" link), falling
//     back to the remote head when the PR carries no jip record yet;
//   - otherwise: the current remote head.
//
// When --diff-since-jip resolves the base from a jip record but that commit is
// not available locally (e.g. another machine pushed it and we didn't fetch),
// it documents that the diff could not be generated instead of computing one.
//
// When the interdiff is empty (e.g. a rebase-only push), opts.noChangeComment
// controls the comment: "default" posts the formatted no-change comment,
// "short" a single plain-text line, "none" nothing at all.
func postChangesComment(runner jj.Runner, client gh.Service, s *changeState, remoteTarget, repoFullName, baseBranch string, opts sendOpts, w io.Writer) error {
	newCommit := s.change.CommitID
	sinceJip := opts.diffSinceJip

	base := remoteTarget
	fromRecord := false
	if sinceJip {
		if rec := gh.ParsePushedCommit(s.pr.Body); rec != "" {
			base, fromRecord = rec, true
		} else if rec := gh.ParseReviewCommit(s.pr.Body); rec != "" {
			base, fromRecord = rec, true
		}
	}

	// Nothing to compare against, or nothing changed since the base.
	if base == "" || base == newCommit {
		return nil
	}

	// A base recovered from a jip record may not be present locally.
	if fromRecord {
		exists, err := runner.CommitExists(base)
		if err != nil {
			return fmt.Errorf("checking commit %s for #%d: %w", base, s.pr.Number, err)
		}
		if !exists {
			comment := gh.BuildUnavailableDiffComment(repoFullName, baseBranch, base, newCommit)
			if err := client.CommentOnPR(s.pr.Number, comment); err != nil {
				return fmt.Errorf("commenting on PR #%d: %w", s.pr.Number, err)
			}
			s.changed = true
			return nil
		}
	}

	diff, err := runner.Interdiff(base, newCommit)
	if err != nil {
		_, _ = fmt.Fprintf(w, "  warning: interdiff failed for #%d: %v\n", s.pr.Number, err)
		return nil
	}
	if strings.TrimSpace(diff) == "" {
		switch opts.noChangeComment {
		case "none":
			return nil
		case "short":
			msg := "No changes since last push."
			if sinceJip && fromRecord {
				msg = "No changes since last jip send."
			}
			if err := client.CommentOnPR(s.pr.Number, msg); err != nil {
				return fmt.Errorf("commenting on PR #%d: %w", s.pr.Number, err)
			}
			s.changed = true
			return nil
		}
	}
	comment := gh.BuildDiffComment(diff, repoFullName, baseBranch, base, newCommit, sinceJip && fromRecord)
	if err := client.CommentOnPR(s.pr.Number, comment); err != nil {
		return fmt.Errorf("commenting on PR #%d: %w", s.pr.Number, err)
	}
	s.changed = true
	return nil
}

// computeStackPRs computes per-change stack PR number lists. Each change's
// stack includes only its ancestors and descendants (the dependency chain),
// not unrelated branches in the same DAG. PR numbers are returned in the
// same topological order as the input states.
func computeStackPRs(states []changeState) [][]int {
	idxByChange := make(map[string]int, len(states))
	for i, s := range states {
		idxByChange[s.change.ChangeID] = i
	}

	// Build child edges (parent → children) within the known set.
	children := make(map[string][]string)
	for _, s := range states {
		for _, pid := range s.change.ParentIDs {
			if _, ok := idxByChange[pid]; ok {
				children[pid] = append(children[pid], s.change.ChangeID)
			}
		}
	}

	result := make([][]int, len(states))
	for i, s := range states {
		relevant := map[string]bool{s.change.ChangeID: true}

		// Walk ancestors (follow parent edges).
		var walkUp func(string)
		walkUp = func(id string) {
			for _, pid := range states[idxByChange[id]].change.ParentIDs {
				if _, ok := idxByChange[pid]; ok && !relevant[pid] {
					relevant[pid] = true
					walkUp(pid)
				}
			}
		}
		walkUp(s.change.ChangeID)

		// Walk descendants (follow child edges).
		var walkDown func(string)
		walkDown = func(id string) {
			for _, cid := range children[id] {
				if !relevant[cid] {
					relevant[cid] = true
					walkDown(cid)
				}
			}
		}
		walkDown(s.change.ChangeID)

		// Collect PR numbers preserving topological order.
		var prs []int
		for _, st := range states {
			if relevant[st.change.ChangeID] {
				prs = append(prs, st.pr.Number)
			}
		}
		result[i] = prs
	}
	return result
}

// stackGroups splits states into connected groups, preserving topological
// (bottom-to-top) order. Skipping a merge can disconnect one resolved DAG into
// multiple stacks. The returned pointers alias the input slice, so later
// mutations of the states are visible through the groups.
func stackGroups(states []changeState) [][]*changeState {
	byID := make(map[string]int, len(states))
	for i := range states {
		byID[states[i].change.ChangeID] = i
	}

	parent := make([]int, len(states))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	for i := range states {
		for _, parentID := range states[i].change.ParentIDs {
			if parentIdx, ok := byID[parentID]; ok {
				parent[find(i)] = find(parentIdx)
			}
		}
	}

	var groups [][]*changeState
	groupByRoot := make(map[int]int)
	for i := range states {
		root := find(i)
		group, ok := groupByRoot[root]
		if !ok {
			group = len(groups)
			groupByRoot[root] = group
			groups = append(groups, nil)
		}
		groups[group] = append(groups[group], &states[i])
	}
	return groups
}

// checkLinearStacks verifies that the active changes form linear chains:
// no change may have more than one parent or child among the changes being
// sent. GitHub native stacks cannot express branching dependency graphs.
func checkLinearStacks(states []changeState) error {
	inSet := make(map[string]bool, len(states))
	for _, s := range states {
		inSet[s.change.ChangeID] = true
	}
	parentCount := make(map[string]int)
	childCount := make(map[string]int)
	for _, s := range states {
		for _, pid := range s.change.ParentIDs {
			if inSet[pid] {
				parentCount[s.change.ChangeID]++
				childCount[pid]++
			}
		}
	}
	for _, s := range states {
		id := s.change.ChangeID
		if parentCount[id] > 1 {
			return fmt.Errorf("--stack=gh-native requires linear stacks, but change %.12s (%s) has %d parents in the stack — reshape the stack or use --stack=default",
				id, s.change.Title(), parentCount[id])
		}
		if childCount[id] > 1 {
			return fmt.Errorf("--stack=gh-native requires linear stacks, but change %.12s (%s) has %d children in the stack — reshape the stack or use --stack=default",
				id, s.change.Title(), childCount[id])
		}
	}
	return nil
}

// chainedBases maps each change to the base its PR should target. When
// chained (gh-native) each PR targets the branch of the change below it, as
// GitHub's stack API requires a base-to-head chain; otherwise every PR
// targets the base branch.
func chainedBases(groups [][]*changeState, baseBranch string, chained bool) map[string]string {
	bases := make(map[string]string)
	for _, group := range groups {
		prev := baseBranch
		for _, s := range group {
			bases[s.change.ChangeID] = prev
			if chained {
				prev = s.bookmark.Bookmark
			}
		}
	}
	return bases
}

// detachStaleBases retargets existing PRs onto the base branch before pushing
// when their current base is the branch of a change now above them. After a
// reorder the push would make that base contain the PR's head, which GitHub
// treats as a merge and closes the PR. The base branch never contains
// unmerged stack commits.
func detachStaleBases(client gh.Service, groups [][]*changeState, baseBranch string) error {
	for _, group := range groups {
		above := make(map[string]bool, len(group))
		for i := len(group) - 1; i >= 0; i-- {
			s := group[i]
			stale := s.pr != nil && above[s.pr.BaseRefName]
			above[s.bookmark.Bookmark] = true
			if !stale {
				continue
			}
			if err := client.UpdatePR(s.pr.Number, gh.UpdatePROpts{Base: &baseBranch}); err != nil {
				return fmt.Errorf("updating PR #%d base: %w", s.pr.Number, err)
			}
			s.pr.BaseRefName = baseBranch
			s.changed = true
		}
	}
	return nil
}

// nativeStackPlan records, per stack group, how to reconcile the local chain
// with GitHub: leave keep untouched, append the chain PRs above prefixLen to
// appendTo, or create a fresh stack when both are nil (incompatible remote
// stacks were already dissolved by prepareNativeStacks).
type nativeStackPlan struct {
	appendTo  *gh.Stack
	prefixLen int
	keep      *gh.Stack
}

// prepareNativeStacks inspects the GitHub stacks that the existing PRs belong
// to, before any PR is modified. The stacks API is append-only, so a remote
// stack that no longer matches the local chain (reordered, mid-stack insert
// or removal, changed base) is dissolved here and recreated later; dissolving
// first keeps the PR base updates that follow from conflicting with
// server-side stack state.
func prepareNativeStacks(client gh.Service, groups [][]*changeState, baseBranch string, w io.Writer) ([]nativeStackPlan, error) {
	plans := make([]nativeStackPlan, len(groups))
	for gi, group := range groups {
		// Existing PR numbers bottom-to-top; an existing PR above a new one
		// would need a mid-stack insert, which appending cannot express.
		var existing []int
		sawNew, newBelowExisting := false, false
		for _, s := range group {
			if s.pr != nil {
				if sawNew {
					newBelowExisting = true
				}
				existing = append(existing, s.pr.Number)
			} else {
				sawNew = true
			}
		}

		// Find the distinct stacks the existing PRs belong to. A PR belongs
		// to at most one stack, so membership in a found stack answers the
		// lookup for the other PRs it lists.
		var stacks []*gh.Stack
		resolved := make(map[int]bool)
		for _, num := range existing {
			if resolved[num] {
				continue
			}
			resolved[num] = true
			st, err := client.FindStackForPR(num)
			if err != nil {
				return nil, err
			}
			if st == nil {
				continue
			}
			stacks = append(stacks, st)
			for _, p := range st.PullRequests {
				resolved[p.Number] = true
			}
		}

		if len(stacks) == 0 {
			continue // nothing on GitHub yet; a stack is created later
		}

		sameStack := len(stacks) == 1 && !newBelowExisting &&
			stacks[0].Base.Ref == baseBranch
		open := stacks[0].OpenPRNumbers()
		switch {
		case sameStack && slices.Equal(open, existing):
			plans[gi] = nativeStackPlan{appendTo: stacks[0], prefixLen: len(existing)}
			continue
		case sameStack && len(existing) == len(group) && len(existing) < len(open) &&
			slices.Equal(open[:len(existing)], existing):
			// The remote stack extends above the changes being sent — a
			// partial send (`jip send -r <mid-stack change>`), or descendants
			// skipped for conflicts. Nothing local contradicts the stack and
			// there is nothing to append, so leave it alone instead of
			// tearing down PRs the user did not ask about.
			plans[gi] = nativeStackPlan{keep: stacks[0]}
			continue
		}
		for _, st := range stacks {
			if err := dissolveStack(client, st.Number, w); err != nil {
				return nil, err
			}
		}
	}
	return plans, nil
}

// dissolveStack unstacks a GitHub stack, failing with an actionable error
// when some PRs cannot be removed (merge-queued or auto-merge enabled).
func dissolveStack(client gh.Service, number int, w io.Writer) error {
	dissolved, err := client.Unstack(number)
	if err != nil {
		return fmt.Errorf("dissolving GitHub stack #%d: %w", number, err)
	}
	if !dissolved {
		return fmt.Errorf("GitHub stack #%d could not be fully dissolved — some PRs are queued for merge or have auto-merge enabled; remove them from the queue and re-run", number)
	}
	_, _ = fmt.Fprintf(w, "Dissolved GitHub stack #%d (stack changed shape — it will be recreated)\n", number)
	return nil
}

// finalizeNativeStacks creates or extends the native GitHub stack for each
// group, once every PR exists with a chained base. Groups with a single PR
// get no stack (GitHub requires at least two).
func finalizeNativeStacks(client gh.Service, groups [][]*changeState, plans []nativeStackPlan, w io.Writer) error {
	for gi, group := range groups {
		chain := make([]int, len(group))
		for i, s := range group {
			chain[i] = s.pr.Number
		}

		plan := plans[gi]
		if plan.keep != nil {
			_, _ = fmt.Fprintf(w, "GitHub stack #%d: unchanged (it extends above the changes sent)\n", plan.keep.Number)
			continue
		}
		if plan.appendTo != nil {
			delta := chain[plan.prefixLen:]
			if len(delta) == 0 {
				_, _ = fmt.Fprintf(w, "GitHub stack #%d: up to date\n", plan.appendTo.Number)
				continue
			}
			_, addErr := client.AddToStack(plan.appendTo.Number, delta)
			if addErr == nil {
				_, _ = fmt.Fprintf(w, "GitHub stack #%d: added %d PR(s)\n", plan.appendTo.Number, len(delta))
				continue
			}
			// The append-only API rejects states we cannot always predict
			// (e.g. after a partial merge) — recreate the stack instead.
			_, _ = fmt.Fprintf(w, "warning: could not extend GitHub stack #%d (%v) — recreating it\n", plan.appendTo.Number, addErr)
			if err := dissolveStack(client, plan.appendTo.Number, w); err != nil {
				return err
			}
		}

		if len(chain) < 2 {
			continue
		}
		st, err := client.CreateStack(chain)
		if err != nil {
			return fmt.Errorf("creating GitHub stack: %w", err)
		}
		_, _ = fmt.Fprintf(w, "GitHub stack #%d: linked %d PR(s)\n", st.Number, len(chain))
	}
	return nil
}

// extractPushError extracts a clean reason from a jj git push error.
// It looks for an "Error:" line in the output; falls back to the full message.
func extractPushError(err error) string {
	msg := err.Error()
	for _, line := range strings.Split(msg, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Error:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Error:"))
		}
	}
	return msg
}

// printPreSkippedChanges reports changes that were pre-skipped (before bookmark creation).
func printPreSkippedChanges(w io.Writer, skipped []skippedEntry) {
	_, _ = fmt.Fprintf(w, "\nSkipped %d change(s):\n\n", len(skipped))
	for _, s := range skipped {
		_, _ = fmt.Fprintf(w, "  %.12s  %s\n", s.change.ChangeID, s.change.Title())
		_, _ = fmt.Fprintf(w, "         %s\n", s.reason.reason)
	}
}

// nonBenignSkips counts skipped changes that represent genuine failures, i.e.
// anything other than private commits / up-to-date PRs (and their cascades).
func nonBenignSkips(postSkipped []changeState, postReasons map[string]skipReason, preSkipped []skippedEntry) int {
	n := 0
	for _, s := range preSkipped {
		if !s.reason.benign {
			n++
		}
	}
	for _, s := range postSkipped {
		if !postReasons[s.change.ChangeID].benign {
			n++
		}
	}
	return n
}

// printAllSkipped reports all skipped changes (both pre-skip and post-bookmark-creation).
func printAllSkipped(w io.Writer, postSkipped []changeState, postReasons map[string]skipReason, preSkipped []skippedEntry) {
	total := len(postSkipped) + len(preSkipped)
	_, _ = fmt.Fprintf(w, "\nSkipped %d change(s):\n\n", total)
	for _, s := range preSkipped {
		_, _ = fmt.Fprintf(w, "  %.12s  %s\n", s.change.ChangeID, s.change.Title())
		_, _ = fmt.Fprintf(w, "         %s\n", s.reason.reason)
	}
	for _, s := range postSkipped {
		r := postReasons[s.change.ChangeID]
		_, _ = fmt.Fprintf(w, "  %.12s  %s\n", s.change.ChangeID, s.change.Title())
		_, _ = fmt.Fprintf(w, "         %s\n", r.reason)
	}
}

// warnOtherPRBookmarks notes when a change has PRs on bookmarks other than the
// chosen one, since those PRs are left untouched.
func warnOtherPRBookmarks(w io.Writer, change *jj.Change, bm jj.ChangeBookmark, prMap map[string]*gh.PRInfo) {
	var others []string
	for _, o := range bm.Others {
		if prMap[o] != nil {
			others = append(others, o)
		}
	}
	if len(others) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "Change %q: using %q; PRs on other bookmarks (%s) are left untouched (name a bookmark, e.g. `jip send %s`, to choose another)\n",
		change.Title(), bm.Bookmark, strings.Join(others, ", "), others[0])
}
