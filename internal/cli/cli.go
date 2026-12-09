// Package cli dispatches agy-x subcommands.
package cli

import (
	"fmt"
	"io"

	"github.com/amemiya02/agy-x/internal/buildinfo"
)

const usage = `agy-x - native Antigravity plugin runtime

Usage:
  agy-x daemon [--foreground]
  agy-x mcp-server
  agy-x hook <SessionStart|PreInvocation|PostInvocation|PreToolUse|PostToolUse|Stop>
  agy-x sbx [flags] -- <command>
  agy-x doctor [--fix] [--json]
  agy-x ctl <status|ping|shutdown|profile|checkpoints|rewind|gc|memory|init|validate|policy> [args]
  agy-x version
`

// Command is one subcommand implementation.
type Command func(args []string, stdin io.Reader, stdout, stderr io.Writer) int

// commands is populated by the subsystem files of this package.
var commands = map[string]Command{
	"version": runVersion,
	"help":    runHelp,
}

// Main runs the CLI and returns the process exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		name = "help"
	case "-v", "--version":
		name = "version"
	}
	cmd, ok := commands[name]
	if !ok {
		fmt.Fprintf(stderr, "agy-x: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	return cmd(args[1:], stdin, stdout, stderr)
}

func runVersion(_ []string, _ io.Reader, stdout, _ io.Writer) int {
	fmt.Fprintln(stdout, buildinfo.String())
	return 0
}

func runHelp(_ []string, _ io.Reader, stdout, _ io.Writer) int {
	fmt.Fprint(stdout, usage)
	return 0
}
