package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/protocol"
)

const (
	// stderrTailBytes is how much trailing stderr Classify sees.
	stderrTailBytes = 64 << 10
	// reportBudget bounds the daemon report after a classified failure.
	reportBudget = 300 * time.Millisecond
	// exitCannotRun is returned when the command could not be started safely.
	exitCannotRun = 126
	// exitTimeout follows timeout(1).
	exitTimeout = 124
	// exitUsage is returned for malformed sbx arguments.
	exitUsage = 2
	// signalGrace is how long a forwarded SIGINT/SIGTERM waits before SIGKILL.
	signalGrace = 2 * time.Second
	// timeoutGrace is how long a timed-out tree gets between SIGTERM and SIGKILL.
	timeoutGrace = 500 * time.Millisecond
	// outputDrain bounds how long output from processes that escaped the
	// group is forwarded after the command's tree has been killed.
	outputDrain = 2 * time.Second

	landlockExecFlag = "--landlock-exec"
)

const sbxUsage = `usage: agy-x sbx --ws <workspace> [--profile P] [--wt <worktree>] [--cwd <dir>]
                 [--conv <id>] [--hash <hash>] [--shell powershell|pwsh|cmd]
                 (-c <command> | --cmd-b64 <base64>)
Every value flag also accepts a --<flag>-b64 <base64> form.
`

// Main implements `agy-x sbx <flags> (-c <cmd> | --cmd-b64 <b64>)`: loads
// config.Load(ws), builds SpecFor, runs ShellArgv(command) under Command with
// proc.Start (tree kill on timeout/signal), streams stdio unchanged, keeps a
// 64 KiB stderr tail, and on a classified sandbox failure prints one hint line
// to stderr and reports protocol.SandboxReportParams via ipc.CallOnce with a
// 300 ms budget (failure to report is non-fatal). Exit code = child's.
// Also implements the internal re-exec helper `agy-x sbx --landlock-exec ...`
// on Linux.
//
// The command never runs unsandboxed unless the profile is full-access, or a
// host OS sandbox already confines this process and the profile fails open
// (one stderr note says so). Otherwise an unavailable sandbox exits 126.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == landlockExecFlag {
		return landlockExecMain(args[1:], stderr)
	}
	opts, err := parseSbxArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x sbx: %v\n%s", err, sbxUsage)
		return exitUsage
	}
	if strings.TrimSpace(opts.Workspace) == "" {
		fmt.Fprintf(stderr, "agy-x sbx: --ws is required\n%s", sbxUsage)
		return exitUsage
	}
	cfg := loadConfig(opts.Workspace, stderr)
	spec, err := SpecFor(cfg, opts.Profile, opts.Workspace, opts.Worktree, opts.Cwd)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x: cannot prepare the sandbox for this command: %v\n", err)
		return exitCannotRun
	}
	failMode := config.FailClosed
	if p, err := lookupProfile(cfg, opts.Profile); err == nil && p.FailMode != "" {
		failMode = p.FailMode
	}
	shell := opts.Shell
	if shell == "" {
		shell = cfg.Sandbox.WindowsShell
	}
	r := &runner{
		opts:     opts,
		spec:     spec,
		failMode: failMode,
		argv:     ShellArgv(opts.Command, shell),
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
	}
	return r.run()
}

func loadConfig(workspace string, stderr io.Writer) *config.Config {
	l, err := config.Load(workspace)
	if err != nil || l == nil || l.Config == nil {
		fmt.Fprintf(stderr, "agy-x: could not load agy-x.toml (%v); using built-in defaults\n", err)
		return config.Defaults()
	}
	if l.HasErrors() {
		var msgs []string
		for _, i := range l.Issues {
			if i.Severity == config.SeverityError {
				msgs = append(msgs, i.String())
			}
		}
		fmt.Fprintf(stderr, "agy-x: agy-x.toml has errors (%s); invalid layers were ignored\n", oneLine(strings.Join(msgs, "; "), 300))
	}
	return l.Config
}

type runner struct {
	opts     sbxOptions
	spec     Spec
	failMode string
	argv     []string
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
}

func (r *runner) run() int {
	if r.spec.Mode == config.SandboxFullAccess {
		return r.direct("").code
	}
	cmd, cleanup, err := Command(context.Background(), r.spec, r.argv)
	if errors.Is(err, ErrNestedSandbox) {
		return r.nested()
	}
	if err != nil {
		fmt.Fprintf(r.stderr, "agy-x: OS sandbox unavailable; refusing to run the command unsandboxed: %v\n", err)
		return exitCannotRun
	}
	res := r.execute(cmd, applyFailurePrefix())
	cleanup()
	if res.startErr != nil {
		fmt.Fprintf(r.stderr, "agy-x: could not start the sandboxed command: %v\n", res.startErr)
		return exitCannotRun
	}
	if res.applyFailed {
		// The launcher failed before running the command. Only an
		// independent probe (not the command's own output) may conclude that
		// a host sandbox is in the way.
		if nestedNow() {
			return r.nested()
		}
		res.releaseHeld()
	}
	if res.timedOut {
		fmt.Fprintf(r.stderr, "agy-x: command timed out after %s; process tree killed\n", r.spec.Timeout)
		return exitTimeout
	}
	if res.code != 0 && !res.interrupted {
		if f, ok := Classify(r.spec, res.code, res.tail); ok {
			r.hint(f)
			r.report(f, res.code)
		}
	}
	return res.code
}

// nested handles a host sandbox that prevents layering ours.
func (r *runner) nested() int {
	if r.failMode != config.FailOpen {
		fmt.Fprintln(r.stderr, "agy-x: a host OS sandbox is already active and agy-x cannot layer its own sandbox inside it; this profile fails closed, so the command was not run")
		return exitCannotRun
	}
	res := r.direct("agy-x: host sandbox already active; running under it (agy-x sandbox not layered)")
	return res.code
}

// direct runs the command without an agy-x sandbox (full-access, or under a
// host sandbox), still in its own process group / job.
func (r *runner) direct(note string) runResult {
	if note != "" {
		fmt.Fprintln(r.stderr, note)
	}
	cmd := exec.CommandContext(context.Background(), r.argv[0], r.argv[1:]...)
	cmd.Dir = r.spec.cwdOrPrimary()
	cmd.Env = r.spec.Env
	prepareCommand(cmd)
	res := r.execute(cmd, "")
	if res.startErr != nil {
		fmt.Fprintf(r.stderr, "agy-x: could not start the command: %v\n", res.startErr)
		res.code = 127
	}
	if res.timedOut {
		fmt.Fprintf(r.stderr, "agy-x: command timed out after %s; process tree killed\n", r.spec.Timeout)
		res.code = exitTimeout
	}
	return res
}

func (r *runner) hint(f Failure) {
	detail := oneLine(f.Detail, 200)
	what := f.Kind
	if detail != "" {
		what += ": " + detail
	}
	fmt.Fprintf(r.stderr, "agy-x: blocked by sandbox (%s). Re-run the same command to request approval to run it outside the sandbox.\n", what)
}

func (r *runner) report(f Failure, code int) {
	l, err := paths.Resolve()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportBudget)
	defer cancel()
	_ = ipc.CallOnce(ctx, l.Endpoint(), protocol.MethodSandboxReport, protocol.SandboxReportParams{
		ConversationID: r.opts.ConversationID,
		Workspace:      r.spec.Workspace,
		CommandHash:    r.opts.CommandHash,
		Command:        r.opts.Command,
		ExitCode:       code,
		Kind:           f.Kind,
		Detail:         oneLine(f.Detail, 1000),
		Mode:           r.spec.Mode,
		Network:        r.spec.Network,
	}, nil)
}

type runResult struct {
	code        int
	startErr    error
	timedOut    bool
	interrupted bool
	applyFailed bool
	tail        []byte
	sink        *stderrSink
}

// releaseHeld forwards stderr that was withheld while it looked like a
// launcher failure.
func (res *runResult) releaseHeld() {
	if res.sink != nil {
		res.sink.release()
	}
}

// execute starts cmd in its own process group / job, streams stdio, enforces
// the timeout, forwards termination signals and kills stragglers in the group
// once the command exits. holdPrefix (may be empty) is the launcher's
// sandbox-apply error prefix; stderr matching it is withheld until the outcome
// is known.
func (r *runner) execute(cmd *exec.Cmd, holdPrefix string) runResult {
	var res runResult
	tail := newTailBuffer(stderrTailBytes)
	sink := &stderrSink{out: r.stderr, tail: tail, prefix: holdPrefix, holding: holdPrefix != ""}
	res.sink = sink

	if f, ok := r.stdin.(*os.File); ok {
		cmd.Stdin = f
		detachTerminal(cmd, f)
	} else if r.stdin != nil {
		cmd.Stdin = r.stdin
	}
	var copiers sync.WaitGroup
	var readers []*os.File
	pipeTo := func(dst io.Writer) (*os.File, error) {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		readers = append(readers, pr)
		copiers.Add(1)
		go func() {
			defer copiers.Done()
			copyAll(dst, pr)
		}()
		return pw, nil
	}
	var writers []*os.File
	if f, ok := r.stdout.(*os.File); ok {
		cmd.Stdout = f
	} else {
		w, err := pipeTo(r.stdout)
		if err != nil {
			res.startErr = err
			return res
		}
		writers = append(writers, w)
		cmd.Stdout = w
	}
	w, err := pipeTo(sink)
	if err != nil {
		closeAll(writers)
		closeAll(readers)
		res.startErr = err
		return res
	}
	writers = append(writers, w)
	cmd.Stderr = w

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, forwardedSignals...)
	defer signal.Stop(sigs)

	g, err := proc.Start(cmd)
	closeAll(writers) // the child holds its own copies
	if err != nil {
		closeAll(readers)
		copiers.Wait()
		res.startErr = err
		return res
	}
	defer g.Close()

	waitErr := make(chan error, 1)
	go func() { waitErr <- g.Wait() }()
	var timeout <-chan time.Time
	if r.spec.Timeout > 0 {
		t := time.NewTimer(r.spec.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	terminating := false
loop:
	for {
		select {
		case <-waitErr:
			break loop
		case <-sigs:
			res.interrupted = true
			if !terminating {
				terminating = true
				go func() { _ = g.Terminate(signalGrace) }()
			}
		case <-timeout:
			res.timedOut = true
			if !terminating {
				terminating = true
				go func() { _ = g.Terminate(timeoutGrace) }()
			}
		}
	}
	// Sweep anything the command left running in its group.
	_ = g.Kill()

	drained := make(chan struct{})
	go func() { copiers.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(outputDrain):
		// A process that left the group still holds the pipes.
		closeAll(readers)
		<-drained
	}
	closeAll(readers)

	res.code = exitStatus(cmd.ProcessState)
	res.tail = tail.Bytes()
	if holdPrefix != "" {
		res.applyFailed = sink.withheldApplyFailure() && isNestedApplyError(runtime.GOOS, res.code, sink.held())
		if !res.applyFailed {
			sink.release()
		}
	}
	return res
}

func copyAll(dst io.Writer, src io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			// Keep draining even if the destination fails so the child never
			// blocks on a full pipe.
			_, _ = dst.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func closeAll(fs []*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *tailBuffer) Bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.buf...)
}

// stderrSink forwards the child's stderr to the user and records the tail.
// While holding, bytes that are still a prefix of the launcher's
// sandbox-apply error are withheld so a launcher failure that is handled
// (nested sandbox) does not leak its raw error.
type stderrSink struct {
	mu      sync.Mutex
	out     io.Writer
	tail    *tailBuffer
	prefix  string
	holding bool
	hold    []byte
}

const maxHold = 4096

func (s *stderrSink) Write(p []byte) (int, error) {
	_, _ = s.tail.Write(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.holding {
		_, _ = s.out.Write(p)
		return len(p), nil
	}
	s.hold = append(s.hold, p...)
	// A launcher error is a single line followed by exit; anything after the
	// first line is the command's own output.
	nl := bytes.IndexByte(s.hold, '\n')
	if !prefixCompatible(s.hold, s.prefix) || len(s.hold) > maxHold || (nl >= 0 && nl+1 < len(s.hold)) {
		s.holding = false
		_, _ = s.out.Write(s.hold)
		s.hold = nil
	}
	return len(p), nil
}

func prefixCompatible(b []byte, prefix string) bool {
	if len(b) <= len(prefix) {
		return strings.HasPrefix(prefix, string(b))
	}
	return strings.HasPrefix(string(b), prefix)
}

func (s *stderrSink) withheldApplyFailure() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holding && len(s.hold) >= len(s.prefix) && strings.HasPrefix(string(s.hold), s.prefix)
}

func (s *stderrSink) held() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.hold...)
}

func (s *stderrSink) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.hold) > 0 {
		_, _ = s.out.Write(s.hold)
	}
	s.hold = nil
	s.holding = false
}

// oneLine collapses whitespace runs (including newlines) and truncates.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		cut := max
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}
