package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/daemon"
	"github.com/amemiya02/agy-x/internal/hook"
	"github.com/amemiya02/agy-x/internal/mcpserver"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

func init() {
	commands["daemon"] = runDaemon
	commands["hook"] = hook.Main
	commands["sbx"] = sandbox.Main
	commands["ctl"] = runCtl
	commands["mcp-server"] = mcpserver.Main
}

func runDaemon(args []string, _ io.Reader, _ io.Writer, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fg := fs.Bool("foreground", false, "also log to stderr")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := daemon.Run(ctx, daemon.Options{Foreground: *fg, LimitMemory: true})
	if errors.Is(err, daemon.ErrAlreadyRunning) {
		if *fg {
			fmt.Fprintln(stderr, "agy-x: daemon already running")
		}
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "agy-x daemon: %v\n", err)
		return 1
	}
	return 0
}

const ctlUsage = `Usage: agy-x ctl <command> [args]

  status                     daemon status (JSON with --json)
  ping                       check the daemon is reachable (no spawn)
  shutdown                   stop the daemon
  profile [name|--clear]     show or hot-switch the workspace profile
  checkpoints [-n N]         list shadow-git checkpoints
  checkpoint [label]         create a checkpoint now
  rewind <id> [paths...]     rewind the workspace (--dry-run to preview)
  policy <command...>        explain the policy decision for a command
  init [--print] [--force]   write an agy-x.toml template into the workspace
  validate [path]            validate an agy-x.toml (default: workspace + global)
  trust [--revoke|--list]    trust the workspace agy-x.toml as it is now (its
                             settings are ignored until trusted, and again
                             after any change)
  gc [--all]                 apply retention now: expire old records and
                             prune Shadow Git checkpoints (workspace, or
                             every recently active one with --all)
  tool <name> [json-args]    call any agy-x tool (debugging)

Flags: --workspace <dir> (default: git toplevel of the current directory)
`

func runCtl(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ctl", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, ctlUsage) }
	wsFlag := fs.String("workspace", "", "workspace root")
	asJSON := fs.Bool("json", false, "JSON output")
	dry := fs.Bool("dry-run", false, "preview only (rewind)")
	n := fs.Int("n", 20, "number of entries")
	printOnly := fs.Bool("print", false, "print the template instead of writing (init)")
	force := fs.Bool("force", false, "overwrite an existing file (init)")
	clear := fs.Bool("clear", false, "clear the hot-switched profile (profile)")
	revoke := fs.Bool("revoke", false, "forget trust for the workspace config (trust)")
	list := fs.Bool("list", false, "list trusted workspace configs (trust)")
	all := fs.Bool("all", false, "every recently active workspace (gc)")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}
	ws, err := ctlWorkspace(*wsFlag)
	if err != nil && needsWorkspace(rest[0]) {
		fmt.Fprintf(stderr, "agy-x ctl: %v\n", err)
		return 1
	}
	c, err := client.New()
	if err != nil {
		fmt.Fprintf(stderr, "agy-x ctl: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	switch rest[0] {
	case "ping":
		c.NoSpawn = true
		p, err := c.Ping(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "daemon not reachable at %s: %v\n", c.Layout.Endpoint(), err)
			return 1
		}
		fmt.Fprintf(stdout, "pong: pid %d, version %s, protocol %d\n", p.PID, p.Version, p.ProtocolVersion)
		return 0
	case "status":
		c.SpawnWindow = 3 * time.Second
		var st protocol.StatusResult
		if err := c.Call(ctx, protocol.MethodStatus, nil, &st); err != nil {
			fmt.Fprintf(stderr, "agy-x ctl status: %v\n", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, st)
		}
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "pid\t%d\nversion\t%s (protocol %d)\nuptime\t%ds\ndata dir\t%s\nendpoint\t%s\nrss\t%.1f MiB (peak %.1f MiB)\nheap\t%.1f MiB\ngoroutines\t%d\nconversations\t%d\nlsp servers\t%d\njobs\t%d\n",
			st.PID, st.Version, st.ProtocolVersion, st.UptimeSec, st.DataDir, st.Endpoint, float64(st.RSSBytes)/(1<<20), float64(st.PeakRSSBytes)/(1<<20), float64(st.HeapBytes)/(1<<20), st.Goroutines, st.Conversations, st.LSPServers, st.Jobs)
		tw.Flush()
		return 0
	case "shutdown":
		c.NoSpawn = true
		if err := c.Call(ctx, protocol.MethodShutdown, map[string]string{"reason": "ctl shutdown"}, nil); err != nil {
			fmt.Fprintf(stderr, "agy-x ctl shutdown: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "daemon stopping")
		return 0
	case "profile":
		c.SpawnWindow = 3 * time.Second
		var pr protocol.ProfileResult
		method := protocol.MethodProfileGet
		params := protocol.ProfileParams{Workspace: ws}
		if *clear || len(rest) > 1 {
			method = protocol.MethodProfileSet
			if len(rest) > 1 {
				params.Profile = rest[1]
			}
		}
		if err := c.Call(ctx, method, params, &pr); err != nil {
			fmt.Fprintf(stderr, "agy-x ctl profile: %v\n", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, pr)
		}
		fmt.Fprintf(stdout, "%s (%s) — available: %s\n", pr.Profile, pr.Source, strings.Join(pr.Available, ", "))
		return 0
	case "gc":
		target := ws
		if *all {
			target = ""
		}
		var rep struct {
			Rows        map[string]int64 `json:"rows"`
			Checkpoints map[string]int   `json:"checkpoints"`
			Errors      []string         `json:"errors"`
			Duration    string           `json:"duration"`
		}
		if err := c.Call(ctx, protocol.MethodCtlGC, map[string]string{"workspace": target}, &rep); err != nil {
			fmt.Fprintf(stderr, "agy-x ctl gc: %v\n", err)
			return 1
		}
		if *asJSON {
			return printJSON(stdout, rep)
		}
		fmt.Fprintf(stdout, "gc finished in %s\n", rep.Duration)
		for _, k := range slices.Sorted(maps.Keys(rep.Rows)) {
			fmt.Fprintf(stdout, "  %-20s %d row(s) removed\n", k, rep.Rows[k])
		}
		for _, k := range slices.Sorted(maps.Keys(rep.Checkpoints)) {
			fmt.Fprintf(stdout, "  checkpoints pruned in %s: %d\n", k, rep.Checkpoints[k])
		}
		for _, e := range rep.Errors {
			fmt.Fprintf(stdout, "  error: %s\n", e)
		}
		if len(rep.Errors) > 0 {
			return 1
		}
		return 0
	case "checkpoints":
		return ctlTool(ctx, c, stdout, stderr, ws, "x_checkpoint_list", map[string]any{"limit": *n}, *asJSON)
	case "checkpoint":
		label := strings.Join(rest[1:], " ")
		return ctlTool(ctx, c, stdout, stderr, ws, "x_checkpoint_create", map[string]any{"label": label}, *asJSON)
	case "rewind":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "agy-x ctl rewind <checkpoint-id> [paths...]")
			return 2
		}
		return ctlTool(ctx, c, stdout, stderr, ws, "x_rewind", map[string]any{"checkpoint_id": rest[1], "paths": rest[2:], "dry_run": *dry}, *asJSON)
	case "policy":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "agy-x ctl policy <command line>")
			return 2
		}
		return ctlTool(ctx, c, stdout, stderr, ws, "x_policy_explain", map[string]any{"command": strings.Join(rest[1:], " ")}, *asJSON)
	case "tool":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "agy-x ctl tool <name> [json-args]")
			return 2
		}
		var targs map[string]any
		if len(rest) > 2 {
			if err := json.Unmarshal([]byte(rest[2]), &targs); err != nil {
				fmt.Fprintf(stderr, "invalid JSON args: %v\n", err)
				return 2
			}
		}
		return ctlTool(ctx, c, stdout, stderr, ws, rest[1], targs, *asJSON)
	case "init":
		return ctlInit(ws, *printOnly, *force, stdout, stderr)
	case "validate":
		return ctlValidate(ws, rest[1:], stdout, stderr)
	case "trust":
		return ctlTrust(ws, *revoke, *list, *asJSON, stdout, stderr)
	}
	fmt.Fprintf(stderr, "agy-x ctl: unknown command %q\n\n%s", rest[0], ctlUsage)
	return 2
}

func needsWorkspace(cmd string) bool {
	switch cmd {
	case "ping", "status", "shutdown", "gc":
		return false
	}
	return true
}

func ctlWorkspace(flagVal string) (string, error) {
	if flagVal != "" {
		return filepath.Abs(paths.ExpandHome(flagVal))
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return paths.WorkspaceRoot(nil, cwd)
}

func ctlTool(ctx context.Context, c *client.Client, stdout, stderr io.Writer, ws, name string, args map[string]any, asJSON bool) int {
	c.SpawnWindow = 3 * time.Second
	if args == nil {
		args = map[string]any{}
	}
	args["workspace"] = ws
	raw, _ := json.Marshal(args)
	var res protocol.ToolCallResult
	if err := c.Call(ctx, protocol.MethodToolCall, protocol.ToolCallParams{Name: name, Arguments: raw, Client: "ctl", Cwd: ws}, &res); err != nil {
		fmt.Fprintf(stderr, "agy-x ctl: %v\n", err)
		return 1
	}
	if asJSON {
		printJSON(stdout, res)
	} else {
		for _, t := range res.Content {
			fmt.Fprintln(stdout, strings.TrimRight(t.Text, "\n"))
		}
	}
	if res.IsError {
		return 1
	}
	return 0
}

func ctlInit(ws string, printOnly, force bool, stdout, stderr io.Writer) int {
	tmpl := config.DefaultsTOML()
	if printOnly {
		stdout.Write(tmpl)
		return 0
	}
	path := config.WorkspacePath(ws)
	if _, err := os.Stat(path); err == nil && !force {
		fmt.Fprintf(stderr, "%s already exists (use --force to overwrite)\n", path)
		return 1
	}
	if err := os.WriteFile(path, tmpl, 0o644); err != nil {
		fmt.Fprintf(stderr, "agy-x ctl init: %v\n", err)
		return 1
	}
	// The user just created this file from the built-in template.
	if _, err := config.Trust(path, tmpl); err != nil {
		fmt.Fprintf(stderr, "agy-x ctl init: wrote %s but could not trust it: %v\n", path, err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s (trusted)\n", path)
	return 0
}

// ctlTrust trusts, revokes or lists workspace configs. It writes the trust
// store directly (never through the daemon): the store lives in the agy-x
// state directory, which no sandbox profile makes writable.
func ctlTrust(ws string, revoke, list, asJSON bool, stdout, stderr io.Writer) int {
	if list {
		entries, err := config.TrustEntries()
		if err != nil {
			fmt.Fprintf(stderr, "agy-x ctl trust: %v\n", err)
			return 1
		}
		if asJSON {
			return printJSON(stdout, entries)
		}
		if len(entries) == 0 {
			fmt.Fprintln(stdout, "no trusted workspace configs")
		}
		for _, e := range entries {
			fmt.Fprintf(stdout, "%s  %s  %s\n", e.TrustedAt.Local().Format(time.DateTime), e.Hash[:12], e.Path)
		}
		return 0
	}
	path := config.WorkspacePath(ws)
	if revoke {
		if err := config.Revoke(path); err != nil {
			fmt.Fprintf(stderr, "agy-x ctl trust: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "trust revoked for %s\n", path)
		return 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x ctl trust: %v\n", err)
		return 1
	}
	l, err := config.LoadBytes(path, data)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x ctl trust: %v\n", err)
		return 1
	}
	if l.HasErrors() {
		for _, is := range l.Issues {
			fmt.Fprintf(stderr, "%s: %s: %s\n", is.Severity, is.Path, is.Message)
		}
		fmt.Fprintf(stderr, "agy-x ctl trust: %s has errors; fix them first\n", path)
		return 1
	}
	e, err := config.Trust(path, data)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x ctl trust: %v\n", err)
		return 1
	}
	if asJSON {
		return printJSON(stdout, e)
	}
	c := l.Config
	fmt.Fprintf(stdout, "trusted %s (sha256 %s)\n", e.Path, e.Hash[:12])
	fmt.Fprintf(stdout, "  default profile: %s; rules: %d; extra writable: %s\n", c.Profile, len(c.Rules), strings.Join(c.Sandbox.ExtraWritable, ", "))
	fmt.Fprintln(stdout, "  any later edit to the file must be trusted again")
	return 0
}

func ctlValidate(ws string, args []string, stdout, stderr io.Writer) int {
	var l *config.Loaded
	var err error
	if len(args) > 0 {
		b, rerr := os.ReadFile(args[0])
		if rerr != nil {
			fmt.Fprintf(stderr, "%v\n", rerr)
			return 1
		}
		l, err = config.LoadBytes(args[0], b)
	} else {
		l, err = config.Load(ws)
	}
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	for _, s := range l.Sources {
		state := "missing"
		if s.Exists {
			state = "loaded"
		}
		fmt.Fprintf(stdout, "%-9s %-7s %s\n", s.Layer, state, s.Path)
	}
	if len(l.Issues) == 0 {
		fmt.Fprintln(stdout, "OK: no issues")
		return 0
	}
	for _, is := range l.Issues {
		fmt.Fprintf(stdout, "%s: %s: %s\n", is.Severity, is.Path, is.Message)
	}
	if l.HasErrors() {
		return 1
	}
	return 0
}

func printJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

// reorderFlags lets flags appear after the subcommand (`ctl rewind abc --dry-run`).
func reorderFlags(args []string) []string {
	var flags, pos []string
	valued := map[string]bool{"-workspace": true, "--workspace": true, "-n": true, "--n": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			if valued[a] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}
