package policy

import "strings"

// Class groups tools by what they can affect.
type Class string

// Tool classes.
const (
	ClassRead    Class = "read"    // view_file, read_file, grep_search, find, list_directory, codebase_search...
	ClassWrite   Class = "write"   // write_file, edit_file, replace_file_content, delete_*, move, code_action...
	ClassCommand Class = "command" // run_command, shell_exec, send_command_input
	ClassMCP     Class = "mcp"     // mcp_tool and names containing "mcp"
	ClassBrowser Class = "browser" // browser_*
	ClassNetwork Class = "network" // read_url_content, search_web, ...
	ClassOther   Class = "other"
)

var toolClasses = map[string]Class{
	// read
	"view_file": ClassRead, "read_file": ClassRead, "view_file_outline": ClassRead, "view_code_item": ClassRead,
	"view_content_chunk": ClassRead, "grep_search": ClassRead, "find": ClassRead, "find_by_name": ClassRead,
	"list_directory": ClassRead, "list_dir": ClassRead, "codebase_search": ClassRead, "search_files": ClassRead,
	"file_search": ClassRead, "glob": ClassRead, "grep": ClassRead, "read_many_files": ClassRead, "ls": ClassRead,
	"read_terminal": ClassRead, "command_status": ClassRead, "read_resource": ClassRead, "list_resources": ClassRead,
	"view": ClassRead, "read": ClassRead, "search": ClassRead,
	// write
	"write_file": ClassWrite, "write_to_file": ClassWrite, "edit_file": ClassWrite, "replace_file_content": ClassWrite,
	"multi_replace_file_content": ClassWrite, "multi_edit": ClassWrite, "multiedit": ClassWrite, "edit": ClassWrite,
	"write": ClassWrite, "create_file": ClassWrite, "delete_file": ClassWrite, "delete_directory": ClassWrite,
	"delete": ClassWrite, "move": ClassWrite, "move_file": ClassWrite, "rename": ClassWrite, "rename_file": ClassWrite,
	"copy_file": ClassWrite, "create_directory": ClassWrite, "make_directory": ClassWrite, "mkdir": ClassWrite,
	"code_action": ClassWrite, "apply_patch": ClassWrite, "apply_diff": ClassWrite, "notebook_edit": ClassWrite,
	"insert_code": ClassWrite, "str_replace_editor": ClassWrite,
	// command
	"run_command": ClassCommand, "shell_exec": ClassCommand, "send_command_input": ClassCommand,
	"execute_command": ClassCommand, "run_shell_command": ClassCommand, "bash": ClassCommand, "shell": ClassCommand,
	"exec": ClassCommand, "run_terminal_command": ClassCommand, "terminal": ClassCommand, "powershell": ClassCommand,
	// network
	"read_url_content": ClassNetwork, "search_web": ClassNetwork, "web_search": ClassNetwork, "fetch": ClassNetwork,
	"fetch_url": ClassNetwork, "web_fetch": ClassNetwork, "webfetch": ClassNetwork, "websearch": ClassNetwork,
	"view_web_document_content_chunk": ClassNetwork, "http_request": ClassNetwork, "download_file": ClassNetwork,
	// mcp
	"mcp_tool": ClassMCP,
}

func normToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexAny(n, ":/"); i >= 0 && i+1 < len(n) {
		n = n[i+1:]
	}
	return strings.ReplaceAll(n, "-", "_")
}

// ClassifyTool maps an Antigravity tool name to its class. Unknown names
// are classified by keywords; the result is never more permissive than the
// name suggests (anything that sounds like it writes is a write).
func ClassifyTool(name string) Class {
	full := strings.ToLower(name)
	n := normToolName(name)
	if c, ok := toolClasses[n]; ok {
		return c
	}
	if strings.Contains(full, "mcp") {
		return ClassMCP
	}
	if strings.HasPrefix(n, "browser") {
		return ClassBrowser
	}
	for _, p := range [...]string{"delete", "remove", "move", "rename", "write", "edit", "create", "replace", "apply",
		"patch", "insert", "append", "update", "save", "modify", "copy", "mkdir", "rmdir", "truncate", "chmod", "set_"} {
		if strings.HasPrefix(n, p) || strings.Contains(n, "_"+p) {
			return ClassWrite
		}
	}
	for _, k := range [...]string{"command", "shell", "exec", "terminal", "bash", "powershell", "script", "spawn", "process"} {
		if strings.Contains(n, k) {
			return ClassCommand
		}
	}
	for _, k := range [...]string{"url", "web", "http", "fetch", "download", "browse", "internet", "online"} {
		if strings.Contains(n, k) {
			return ClassNetwork
		}
	}
	for _, p := range [...]string{"view", "read", "list", "grep", "find", "search", "get", "show", "glob", "outline", "stat", "lookup", "inspect", "query"} {
		if strings.HasPrefix(n, p) || strings.Contains(n, "_"+p) {
			return ClassRead
		}
	}
	return ClassOther
}

// isCopyTool reports tools whose source operand is only read.
func isCopyTool(n string) bool { return strings.Contains(n, "copy") }

// isInputTool reports tools that type text into a running process.
func isInputTool(n string) bool {
	return n == "send_command_input" || strings.Contains(n, "command_input") || strings.Contains(n, "send_input") || strings.Contains(n, "write_stdin")
}
