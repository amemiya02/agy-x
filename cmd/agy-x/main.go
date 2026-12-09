// Command agy-x is the single binary behind the agy-x Antigravity plugin.
//
//	agy-x daemon            long-lived service (auto-spawned by hooks/MCP)
//	agy-x mcp-server        stdio MCP server launched by Antigravity
//	agy-x hook <event>      lifecycle hook adapter (stdin JSON -> stdout JSON)
//	agy-x sbx -- <cmd>      sandboxed command runner (injected by PreToolUse)
//	agy-x doctor [--fix]    environment diagnostics
//	agy-x ctl <subcommand>  operator commands (status, profile, rewind, ...)
//	agy-x version
package main

import (
	"os"

	"github.com/amemiya02/agy-x/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
