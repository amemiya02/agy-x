package gate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	// terminateGrace is how long a timed-out tree gets between SIGTERM (or
	// CTRL_BREAK) and SIGKILL.
	terminateGrace = 500 * time.Millisecond
	// reapBound bounds the wait for the leader after the tree was killed.
	reapBound = 5 * time.Second
	// captureHead and captureTail bound the combined output kept per process:
	// the head holds compiler errors, the tail test failures and summaries.
	captureHead = 64 << 10
	captureTail = 192 << 10
	// launcherProbeTimeout bounds the confirmation probe of a suspected
	// sandbox launcher failure.
	launcherProbeTimeout = 15 * time.Second
)

// outcome is the result of one process.
type outcome struct {
	exitCode int
	output   string
	timedOut bool
	canceled bool
	// startErr is set when the process could not be started at all.
	startErr error
	duration time.Duration
}

// capture keeps the first captureHead and the last captureTail bytes written
// to it. It is used as both Stdout and Stderr of one command; os/exec calls
// Write from one goroutine at a time when both are the same writer, and the
// mutex keeps reads after a timeout safe as well.
type capture struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	dropped int64
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if room := captureHead - len(c.head); room > 0 {
		k := min(room, len(p))
		c.head = append(c.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		c.tail = append(c.tail, p...)
		if over := len(c.tail) - captureTail; over > 0 {
			c.dropped += int64(over)
			c.tail = append(c.tail[:0], c.tail[over:]...)
		}
	}
	return n, nil
}

func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dropped == 0 {
		return string(c.head) + string(c.tail)
	}
	return string(c.head) + fmt.Sprintf("\n…[%d bytes of output omitted]…\n", c.dropped) + string(c.tail)
}

// execute runs argv under spec until it exits, the deadline passes or ctx is
// canceled. The process runs in its own process group (POSIX) or Job Object
// (Windows) via proc.Start; on the deadline the whole tree is terminated,
// then killed after terminateGrace, and stragglers left in the group after a
// normal exit are killed too. ctx cancellation kills the tree immediately
// (sandbox.Command wires cmd.Cancel to a tree kill).
func execute(ctx context.Context, spec sandbox.Spec, argv []string, deadline time.Time) outcome {
	start := time.Now()
	var out outcome
	cmd, cleanup, err := sandbox.Command(ctx, spec, argv)
	if err != nil {
		out.startErr = err
		return out
	}
	defer cleanup()
	buf := &capture{}
	cmd.Stdout = buf
	cmd.Stderr = buf
	cmd.Stdin = nil
	g, err := proc.Start(cmd)
	if err != nil {
		out.startErr = err
		return out
	}
	defer g.Close()
	waitErr := make(chan error, 1)
	go func() { waitErr <- g.Wait() }()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	reaped := false
	select {
	case <-waitErr:
		reaped = true
	case <-timer.C:
		out.timedOut = true
		_ = g.Terminate(terminateGrace)
		_ = g.Kill()
		reaped = awaitLeader(waitErr)
	case <-ctx.Done():
		out.canceled = true
		_ = g.Kill()
		reaped = awaitLeader(waitErr)
	}
	// Sweep anything the command left running in its group.
	_ = g.Kill()
	out.duration = time.Since(start)
	out.output = buf.String()
	out.exitCode = -1
	// ProcessState is only safe to read once Wait has returned.
	if reaped && cmd.ProcessState != nil {
		out.exitCode = cmd.ProcessState.ExitCode()
	}
	return out
}

// awaitLeader waits up to reapBound for Wait to return and reports whether
// it did.
func awaitLeader(waitErr <-chan error) bool {
	select {
	case <-waitErr:
		return true
	case <-time.After(reapBound):
		return false
	}
}

// startFailure explains why a command could not be started.
func startFailure(err error) string {
	switch {
	case errors.Is(err, sandbox.ErrNestedSandbox):
		return "OS sandbox unavailable: a host sandbox is already active and agy-x cannot layer its own inside it; the check was not run unsandboxed"
	case errors.Is(err, sandbox.ErrUnavailable):
		return "OS sandbox unavailable (" + oneLine(err.Error(), 300) + "); the check was not run unsandboxed"
	case errors.Is(err, exec.ErrNotFound):
		return "shell not found: " + oneLine(err.Error(), 300)
	default:
		return "could not start the check: " + oneLine(err.Error(), 300)
	}
}

// launcherPrefix is how the platform's sandbox launcher starts its own
// error messages ("" where the sandbox has no separate launcher process).
func launcherPrefix() string {
	switch runtime.GOOS {
	case "darwin":
		return "sandbox-exec: "
	case "linux":
		return "bwrap: "
	}
	return ""
}

// launcherSuspect reports whether a failed command's output starts like a
// sandbox launcher error (for example sandbox-exec failing to apply its
// profile inside a host sandbox, or bubblewrap failing to create its
// namespaces). The command's own output cannot prove that the sandbox was
// unusable, since agent-written code can print the same line, so callers
// confirm it with launcherBroken.
func launcherSuspect(spec sandbox.Spec, o outcome) bool {
	prefix := launcherPrefix()
	if prefix == "" || o.exitCode == 0 || spec.Mode == config.SandboxFullAccess {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(firstLine(textutil.StripANSI(o.output))), prefix)
}

// launcherBroken confirms a suspected launcher failure independently: the
// same sandbox must also fail to start the shell running "exit 0", with the
// launcher's own error. It returns the launcher's message when it does.
func launcherBroken(ctx context.Context, spec sandbox.Spec, windowsShell string) (string, bool) {
	o := execute(ctx, spec, sandbox.ShellArgv("exit 0", windowsShell), time.Now().Add(launcherProbeTimeout))
	if o.startErr != nil {
		return startFailure(o.startErr), true
	}
	if o.exitCode != 0 && strings.HasPrefix(strings.TrimSpace(firstLine(o.output)), launcherPrefix()) {
		return oneLine(firstLine(o.output), 300), true
	}
	return "", false
}

var (
	// POSIX shells: bash/sh "name: command not found", zsh "command not found:
	// name", dash "sh: 1: name: not found", BusyBox "sh: name: not found" and
	// "sh: line 1: name: not found".
	notFoundBashRE = lazyre.New(`(?m)^(?:[^\s:]+: )?(?:line \d+: )?([^\s:]+): command not found\s*$`)
	notFoundZshRE  = lazyre.New(`(?m)^\S*: command not found: (\S+)\s*$`)
	notFoundDashRE = lazyre.New(`(?m)^\S+: (?:\d+: |line \d+: )?([^\s:]+): not found\s*$`)
	// A path-qualified program that does not exist (./node_modules/.bin/x):
	// bash "bash: ./x: No such file or directory", zsh "zsh:1: no such file
	// or directory: ./x". Counted only with exit status 127, which the
	// shells give it.
	noSuchFileBashRE = lazyre.New(`(?m)^(?:[^\s:]+: )?(?:line \d+: )?([^\s:]+): No such file or directory\s*$`)
	noSuchFileZshRE  = lazyre.New(`(?m)^\S*: no such file or directory: (\S+)\s*$`)
	// cmd.exe.
	notFoundCmdRE = lazyre.New(`'([^']+)' is not recognized as an internal or external command`)
	// PowerShell: the message (5.1 "as the name", 7 "as a name", wrapped
	// anywhere between words) and 5.1's error record, whose category line
	// names the program too.
	notFoundPSRE     = lazyre.New(`The\s+term\s+'([^']+)'\s+is\s+not\s+recognized\s+as\s+(?:the\s+|a\s+)?name\s+of\s+a\s+cmdlet`)
	notFoundPSInfoRE = lazyre.New(`ObjectNotFound:\s+\(([^:()\s]+):String\)\s+\[[^\]]*\],\s+CommandNotFoundException`)
	// npx --no-install [--offline] for a package that is not installed: no
	// bin to run, nothing cached to resolve it from, or a cached package it
	// may not install. npm's own lines start with "npm"; the same words
	// inside a tool's diagnostic (a string literal tsc quotes) do not count.
	npxMissingRE = lazyre.New(`(?m)^npm (?:ERR!|error) (?:could not determine executable to run|code ENOTCACHED|npx canceled due to missing packages)`)
)

// missingTool reports whether a finished command failed because a program
// was not installed, and which one: the shell's own message must name the
// program the command line starts, so a "not found" printed by the tool, by
// a test or by a script the check runs (which exits 127 too) never turns a
// failure into a skip. Exit status 127 alone proves nothing: checks run
// through a shell, and every shell names the program it could not find.
func missingTool(o outcome, cmdline string) (string, bool) {
	if o.exitCode == 0 {
		return "", false
	}
	argv0 := commandName(cmdline)
	text := textutil.StripANSI(o.output)
	name := ""
	// POSIX shells exit 127 when the command itself is missing; requiring
	// exit 127 prevents a failing check (exit 1/2/101) that prints a line
	// shaped like "sh: go: not found" from being treated as skipped.
	if o.exitCode == 127 {
		for _, re := range []*lazyre.Regexp{notFoundBashRE, notFoundZshRE, notFoundDashRE, noSuchFileBashRE, noSuchFileZshRE} {
			if m := re.FindStringSubmatch(text); m != nil {
				name = m[1]
				break
			}
		}
	}
	if name == "" {
		for _, re := range []*lazyre.Regexp{notFoundCmdRE, notFoundPSRE, notFoundPSInfoRE} {
			if m := re.FindStringSubmatch(text); m != nil {
				name = m[1]
				break
			}
		}
	}
	if name != "" && sameProgram(name, argv0) {
		return name, true
	}
	if sameProgram(argv0, "npx") && npxMissingRE.MatchString(text) {
		if t := npxTarget(cmdline); t != "" {
			return t, true
		}
		return argv0, true
	}
	return "", false
}

// sameProgram compares program names ignoring a Windows extension and case.
func sameProgram(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.Trim(s, `"'`))
		if i := strings.LastIndexAny(s, `/\`); i >= 0 {
			s = s[i+1:]
		}
		for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
			s = strings.TrimSuffix(s, ext)
		}
		return s
	}
	return a != "" && norm(a) == norm(b)
}

// commandName returns the first word of a command line (the program it runs).
func commandName(cmdline string) string {
	s := strings.TrimSpace(cmdline)
	if s == "" {
		return ""
	}
	if s[0] == '\'' || s[0] == '"' {
		if end := strings.IndexByte(s[1:], s[0]); end >= 0 {
			return s[1 : 1+end]
		}
	}
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// npxTarget returns the package an npx command line runs ("" when unknown).
func npxTarget(cmdline string) string {
	f := strings.Fields(cmdline)
	for i := 1; i < len(f); i++ {
		if !strings.HasPrefix(f[i], "-") {
			return f[i]
		}
	}
	return ""
}

// classifySandbox reports whether a failed check was caused by the sandbox.
// sandbox.Classify also handles denials split across lines (cargo names the
// path on one line and the error on a later one).
func classifySandbox(spec sandbox.Spec, exitCode int, output string) (sandbox.Failure, bool) {
	return sandbox.Classify(spec, exitCode, []byte(output))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return textutil.TruncateHead(s, max)
}
