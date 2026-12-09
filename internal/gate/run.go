package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	// outputMaxBytes and outputMaxLines bound CheckResult.Output.
	outputMaxBytes = 4096
	outputMaxLines = 80
	// defaultGateTimeout applies when the configuration has no positive timeout.
	defaultGateTimeout = 120 * time.Second
	// defaultReportBytes applies when max_report_bytes is not positive.
	defaultReportBytes = 6000
)

// Run selects the checks for the run, expands their command templates, runs
// them inside the OS sandbox and aggregates the outcome.
//
// Selection: a check runs when it is not disabled, its profiles list is
// empty or contains in.Profile (cfg.Profile when empty), at least one scope
// file matches its doublestar match globs (root-relative slash paths), and
// its require_file exists under Root; a matched check whose require_file is
// missing is reported as skipped. The scope is in.Changed, git's changed
// files under Root when in.Changed is nil, or every project file when in.All
// is set. in.Only restricts the run to the named checks (an unknown name is
// an error) and reports named checks that cannot run as skipped. languages is
// informational.
//
// Expansion: see expandCheck. Each item is quoted for the shell
// sandbox.ShellArgv uses (POSIX sh syntax on Unix; PowerShell or cmd.exe per
// sandbox.windows_shell on Windows).
//
// Execution: at most max(1, GOMAXPROCS/2) checks run at once. Every process
// runs through sandbox.Command(sandbox.ShellArgv(...)) with Cwd = Root (or the
// nested Go module's directory) in its own process group / Job Object, with
// stdout and stderr combined. A check's deadline is its timeout (default
// gate.timeout) capped by the run's overall gate.timeout; on the deadline the
// process tree is terminated, killed after a short grace period, and the
// check becomes "timeout". Checks still queued when the overall budget runs
// out are skipped. Spec.Timeout (sandbox.command_timeout) is not used: the
// gate has its own timeouts. Toolchain caches and temp directories are made
// writable as described in toolenv.go.
//
// Outcomes per check: exit 0 → pass; the shell reporting that the program
// the check starts is not installed → skipped ("tool not installed: <name>"); a
// sandbox that cannot be used (sandbox.ErrUnavailable, ErrNestedSandbox, or
// the launcher, sandbox-exec or bubblewrap, failing to apply the sandbox,
// which an independent "exit 0" probe in the same sandbox must confirm) →
// error, and the check is never rerun unsandboxed; a nonzero exit
// sandbox.Classify attributes to the sandbox → error naming the denial; any
// other nonzero exit → fail.
//
// Result.Status is fail when any check failed or timed out, else error when
// any check errored, else pass when any check passed, else skipped (nothing
// selected, or everything skipped). Result.Files is the diff scope (with
// in.All, the union of the files the selected checks matched).
//
// Run returns an error for invalid input (nil config, missing root, unknown
// check name) or when the scope cannot be computed. When ctx is canceled it
// returns the partial result together with ctx.Err().
func Run(ctx context.Context, in Input) (Result, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if in.Config == nil {
		return Result{}, errors.New("gate: nil config")
	}
	if strings.TrimSpace(in.Root) == "" {
		return Result{}, errors.New("gate: root is required")
	}
	root, err := canonicalExisting(in.Root)
	if err != nil {
		return Result{}, fmt.Errorf("gate: root: %w", err)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return Result{}, fmt.Errorf("gate: root %s is not a directory", root)
	}
	cfg := in.Config
	profile := in.Profile
	if profile == "" {
		profile = cfg.Profile
	}
	scope, err := resolveScope(ctx, root, in)
	if err != nil {
		return Result{}, err
	}
	plans, err := selectChecks(cfg.Gate.Checks, profile, root, scope, in.Only)
	if err != nil {
		return Result{}, err
	}
	res := Result{Files: scope}
	if in.All {
		res.Files = unionFiles(plans)
	}
	budget := cfg.Gate.Timeout.Duration
	if budget <= 0 {
		budget = defaultGateTimeout
	}
	reportMax := cfg.Gate.MaxReportBytes
	if reportMax <= 0 {
		reportMax = defaultReportBytes
	}
	dialect := shellDialect(cfg.Sandbox.WindowsShell)

	var te *toolEnv
	if anyRunnable(plans) {
		te, err = prepareToolEnv(in.Spec, root)
		if err != nil {
			return Result{}, err
		}
		defer te.cleanup()
	}
	r := &runner{
		root:         root,
		dialect:      dialect,
		windowsShell: cfg.Sandbox.WindowsShell,
		env:          te,
		deadline:     start.Add(budget),
		budget:       budget,
		defTimeout:   budget,
	}
	res.Checks = r.runAll(ctx, plans)
	res.Status = aggregateStatus(res.Checks)
	norm := hashNormalizer(root, in.Root, te)
	if res.Status == StatusFail {
		res.ErrorHash = errorHash(res.Checks, norm)
	}
	res.Duration = time.Since(start)
	res.Report = buildReport(res, root, reportMax)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}

func anyRunnable(plans []plannedCheck) bool {
	for _, p := range plans {
		if p.skip == "" && p.invalid == "" {
			return true
		}
	}
	return false
}

func unionFiles(plans []plannedCheck) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range plans {
		for _, f := range p.files {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	sort.Strings(out)
	return out
}

// runner executes the planned checks of one run.
type runner struct {
	root         string
	dialect      string
	windowsShell string
	env          *toolEnv
	deadline     time.Time     // overall deadline of the run
	budget       time.Duration // overall gate timeout
	defTimeout   time.Duration // per-check timeout when the check has none
}

// concurrency is the number of checks run at once: max(1, GOMAXPROCS/2).
func concurrency() int {
	return max(1, runtime.GOMAXPROCS(0)/2)
}

// runAll runs the plans and returns results in plan order. Checks start in
// configuration order, at most concurrency() at a time; once the run's
// budget is spent (or ctx is canceled) the checks not yet started are
// reported without running.
func (r *runner) runAll(ctx context.Context, plans []plannedCheck) []CheckResult {
	results := make([]CheckResult, len(plans))
	sem := make(chan struct{}, concurrency())
	var wg sync.WaitGroup
	stopped := "" // why the remaining checks do not start
	for i, p := range plans {
		base := CheckResult{Name: p.check.Name, Files: p.files, Command: p.check.Command, Status: StatusSkipped}
		switch {
		case p.invalid != "":
			base.Status = StatusError
			base.Reason = p.invalid
			results[i] = base
			continue
		case p.skip != "":
			base.Reason = p.skip
			results[i] = base
			continue
		}
		if stopped == "" {
			stopped = r.acquire(ctx, sem)
		}
		if stopped != "" {
			base.Reason = stopped
			if ctx.Err() != nil {
				base.Status = StatusError
			}
			results[i] = base
			continue
		}
		wg.Add(1)
		go func(i int, p plannedCheck, base CheckResult) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = r.runCheck(ctx, p, base)
		}(i, p, base)
	}
	wg.Wait()
	return results
}

// acquire takes a concurrency slot. It returns "" on success, or why the
// check cannot start: the run's budget is spent or ctx was canceled.
func (r *runner) acquire(ctx context.Context, sem chan struct{}) string {
	budgetSpent := fmt.Sprintf("not started: the gate time budget (%s) ran out", r.budget)
	if ctx.Err() != nil {
		return "canceled before the check started"
	}
	if !time.Now().Before(r.deadline) {
		return budgetSpent
	}
	wait := time.NewTimer(time.Until(r.deadline))
	defer wait.Stop()
	select {
	case sem <- struct{}{}:
		return ""
	case <-wait.C:
		return budgetSpent
	case <-ctx.Done():
		return "canceled before the check started"
	}
}

// invResult is the classified outcome of one invocation.
type invResult struct {
	status   string
	reason   string
	exitCode int
	output   string
}

// runCheck expands and runs one check.
func (r *runner) runCheck(ctx context.Context, p plannedCheck, cr CheckResult) CheckResult {
	start := time.Now()
	cr.Command = p.check.Command
	exp, err := expandCheck(p.check.Command, r.root, r.dialect, p.files)
	if err != nil {
		cr.Status = StatusError
		cr.Reason = "cannot expand the command: " + err.Error()
		return finish(cr, start)
	}
	if exp.skip != "" {
		cr.Status = StatusSkipped
		cr.Reason = exp.skip
		return finish(cr, start)
	}
	timeout := p.check.Timeout.Duration
	if timeout <= 0 {
		timeout = r.defTimeout
	}
	deadline := start.Add(timeout)
	capped := false
	if r.deadline.Before(deadline) {
		deadline = r.deadline
		capped = true
	}
	var displays []string
	for _, inv := range exp.invocations {
		displays = append(displays, inv.display)
	}
	cr.Command = strings.Join(displays, "\n")

	var outputs []string
	var results []invResult
	for _, inv := range exp.invocations {
		if time.Now().After(deadline) {
			results = append(results, invResult{status: StatusTimeout, exitCode: -1, reason: r.timeoutReason(timeout, capped)})
			break
		}
		ir := r.runInvocation(ctx, inv, deadline)
		if ir.status == StatusTimeout {
			ir.reason = r.timeoutReason(timeout, capped)
		}
		results = append(results, ir)
		if ir.output != "" {
			text := ir.output
			if inv.dir != "." {
				text = "[in " + inv.dir + "]\n" + rebaseAnchors(text, inv.dir)
			}
			outputs = append(outputs, text)
		}
		if ir.status == StatusTimeout || ctx.Err() != nil {
			break
		}
	}
	cr.Status, cr.Reason, cr.ExitCode = combine(results)
	if len(exp.notes) > 0 {
		// Files left out of {packages} are reported, never dropped silently.
		note := "not checked: " + strings.Join(exp.notes, "; ")
		if cr.Reason != "" {
			note = cr.Reason + "; " + note
		}
		cr.Reason = textutil.TruncateHead(note, 2000)
	}
	cr.Output = formatOutput(strings.Join(outputs, "\n"))
	return finish(cr, start)
}

func finish(cr CheckResult, start time.Time) CheckResult {
	cr.Duration = time.Since(start)
	return cr
}

func (r *runner) timeoutReason(timeout time.Duration, capped bool) string {
	if capped {
		return fmt.Sprintf("killed when the gate time budget (%s) ran out", r.budget)
	}
	return fmt.Sprintf("timed out after %s; process tree killed", timeout)
}

// runInvocation runs one process and classifies its outcome.
func (r *runner) runInvocation(ctx context.Context, inv invocation, deadline time.Time) invResult {
	spec := r.env.spec
	spec.Cwd = canonicalLoose(joinRel(r.root, inv.dir))
	argv := sandbox.ShellArgv(inv.cmdline, r.windowsShell)
	o := execute(ctx, spec, argv, deadline)
	switch {
	case o.startErr != nil:
		return invResult{status: StatusError, reason: startFailure(o.startErr), exitCode: -1}
	case o.canceled:
		return invResult{status: StatusError, reason: "canceled", exitCode: o.exitCode, output: o.output}
	case o.timedOut:
		return invResult{status: StatusTimeout, exitCode: o.exitCode, output: o.output}
	case o.exitCode == 0:
		return invResult{status: StatusPass, output: o.output}
	}
	if launcherSuspect(spec, o) {
		if msg, broken := launcherBroken(ctx, spec, r.windowsShell); broken {
			return invResult{status: StatusError, exitCode: o.exitCode, output: o.output,
				reason: "OS sandbox unavailable: the sandbox could not be applied (" + msg + "); the check was not run unsandboxed"}
		}
	}
	if name, ok := missingTool(o, inv.cmdline); ok {
		return invResult{status: StatusSkipped, reason: "tool not installed: " + name, exitCode: o.exitCode, output: o.output}
	}
	if f, ok := classifySandbox(spec, o.exitCode, o.output); ok {
		what := f.Kind
		if f.Detail != "" {
			what += ": " + f.Detail
		}
		return invResult{status: StatusError, exitCode: o.exitCode, output: o.output,
			reason: "blocked by the OS sandbox (" + oneLine(what, 300) + "); this is an environment limit, not a code failure"}
	}
	return invResult{status: StatusFail, exitCode: o.exitCode, output: o.output}
}

// combine folds invocation results into one check status: timeout, then
// fail, then error, then skipped, then pass. The exit code and reason come
// from the first invocation with the winning status.
func combine(rs []invResult) (string, string, int) {
	if len(rs) == 0 {
		return StatusSkipped, "nothing to run", 0
	}
	for _, st := range []string{StatusTimeout, StatusFail, StatusError, StatusSkipped} {
		for _, ir := range rs {
			if ir.status == st {
				return st, ir.reason, ir.exitCode
			}
		}
	}
	return StatusPass, "", 0
}

// formatOutput is CheckResult.Output: the error lines of the combined output,
// at most outputMaxBytes.
func formatOutput(out string) string {
	if strings.TrimSpace(out) == "" {
		return ""
	}
	lines := textutil.ErrorLines(textutil.StripANSI(out), outputMaxLines, outputMaxBytes)
	return textutil.Truncate(strings.Join(lines, "\n"), outputMaxBytes)
}

// rebaseAnchors rewrites file:line anchors that a tool running in the nested
// module directory dir printed relative to its working directory (go vet and
// compiler errors: "x/x.go:5:2: ...", "./x.go:3: ...") so they are relative to
// the gate root. Only unindented lines are rewritten: indented anchors are
// go test messages, which name a file relative to its package directory.
// Windows tools print "x\x.go": the anchor keeps that separator.
func rebaseAnchors(out, dir string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		m := relAnchorRE.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		sep := "/"
		if runtime.GOOS == "windows" && strings.ContainsRune(m[0], '\\') {
			sep = `\`
		}
		lines[i] = m[1] + strings.ReplaceAll(dir, "/", sep) + sep + l[len(m[1]):]
	}
	return strings.Join(lines, "\n")
}

// aggregateStatus derives Result.Status from the check results.
func aggregateStatus(checks []CheckResult) string {
	has := map[string]bool{}
	for _, c := range checks {
		has[c.Status] = true
	}
	switch {
	case has[StatusFail] || has[StatusTimeout]:
		return StatusFail
	case has[StatusError]:
		return StatusError
	case has[StatusPass]:
		return StatusPass
	default:
		return StatusSkipped
	}
}

func joinRel(root, rel string) string {
	if rel == "" || rel == "." {
		return root
	}
	return root + string(os.PathSeparator) + strings.ReplaceAll(rel, "/", string(os.PathSeparator))
}
