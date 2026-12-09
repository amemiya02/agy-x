package policy

import (
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"
)

func TestClassifyTool(t *testing.T) {
	cases := map[string]Class{
		"view_file": ClassRead, "read_file": ClassRead, "grep_search": ClassRead, "find_by_name": ClassRead,
		"list_dir": ClassRead, "list_directory": ClassRead, "codebase_search": ClassRead, "view_file_outline": ClassRead,
		"view_code_item": ClassRead, "find": ClassRead,
		"write_file": ClassWrite, "write_to_file": ClassWrite, "edit_file": ClassWrite, "replace_file_content": ClassWrite,
		"multi_replace_file_content": ClassWrite, "delete_file": ClassWrite, "delete_directory": ClassWrite,
		"move": ClassWrite, "code_action": ClassWrite, "delete_anything": ClassWrite, "rename_symbol": ClassWrite,
		"run_command": ClassCommand, "shell_exec": ClassCommand, "send_command_input": ClassCommand,
		"execute_shell_script": ClassCommand,
		"mcp_tool":             ClassMCP, "mcp_github_create_issue": ClassMCP, "github.mcp.search": ClassMCP,
		"browser_navigate": ClassBrowser, "browser_click": ClassBrowser,
		"read_url_content": ClassNetwork, "search_web": ClassNetwork, "fetch_webpage": ClassNetwork,
		"default_api:view_file": ClassRead, "Run_Command": ClassCommand,
		"get_weather": ClassRead, "frobnicate": ClassOther, "": ClassOther,
	}
	for name, want := range cases {
		if got := ClassifyTool(name); got != want {
			t.Errorf("ClassifyTool(%q) = %s, want %s", name, got, want)
		}
	}
}

func TestExtractSubject(t *testing.T) {
	// On Windows the arguments' rooted paths ("/work/proj/sub") are on the
	// drive of the working directory.
	vol := ""
	if runtime.GOOS == "windows" {
		vol = "C:"
	}
	abs := func(p string) string { return vol + filepath.FromSlash(p) }
	cwd := abs("/work/proj")
	cases := []struct {
		name string
		tool string
		args map[string]any
		want Subject
	}{
		{"run_command", "run_command",
			map[string]any{"CommandLine": "cat a.txt > out.txt", "Cwd": "/work/proj/sub", "BypassSandbox": true, "SafeToAutoRun": true},
			Subject{Class: ClassCommand, Command: "cat a.txt > out.txt", Cwd: abs("/work/proj/sub"),
				Paths: []string{abs("/work/proj/sub/a.txt"), abs("/work/proj/sub/out.txt")}, WritePaths: []string{abs("/work/proj/sub/out.txt")}, Bypass: true}},
		{"command key variants", "shell_exec", map[string]any{"cmd": "ls"},
			Subject{Class: ClassCommand, Command: "ls", Cwd: cwd}},
		{"argv command", "run_command", map[string]any{"command": []any{"git", "commit", "-m", "a b"}},
			// Positional operands are conservatively treated as candidate paths.
			Subject{Class: ClassCommand, Command: "git commit -m 'a b'", Cwd: cwd,
				Paths: []string{abs("/work/proj/a b"), abs("/work/proj/commit")}}},
		{"name-only operands", "run_command", map[string]any{"CommandLine": "ls .env && echo .env"},
			Subject{Class: ClassCommand, Command: "ls .env && echo .env", Cwd: cwd}},
		{"view_file", "view_file", map[string]any{"AbsolutePath": "/work/proj/main.go", "StartLine": 1},
			Subject{Class: ClassRead, Paths: []string{abs("/work/proj/main.go")}, Cwd: cwd}},
		{"view_file uri", "view_file", map[string]any{"AbsolutePath": "file:///work/proj/a%20b.go"},
			Subject{Class: ClassRead, Paths: []string{abs("/work/proj/a b.go")}, Cwd: cwd}},
		{"write_file Path", "write_file", map[string]any{"Path": "pkg/x.go", "Content": "x"},
			Subject{Class: ClassWrite, Paths: []string{abs("/work/proj/pkg/x.go")}, WritePaths: []string{abs("/work/proj/pkg/x.go")}, Cwd: cwd}},
		{"write_file TargetFile", "write_to_file", map[string]any{"TargetFile": "/work/proj/../other/x.go"},
			Subject{Class: ClassWrite, Paths: []string{abs("/work/other/x.go")}, WritePaths: []string{abs("/work/other/x.go")}, Cwd: cwd}},
		{"edit_file edits", "edit_file", map[string]any{"Path": "a.go", "Edits": []any{
			map[string]any{"Path": "b.go", "OldText": "x"}, map[string]any{"path": "/abs/c.go"}}},
			Subject{Class: ClassWrite, Paths: []string{abs("/abs/c.go"), abs("/work/proj/a.go"), abs("/work/proj/b.go")},
				WritePaths: []string{abs("/abs/c.go"), abs("/work/proj/a.go"), abs("/work/proj/b.go")}, Cwd: cwd}},
		{"delete_directory", "delete_directory", map[string]any{"DirectoryPath": "build"},
			Subject{Class: ClassWrite, Paths: []string{abs("/work/proj/build")}, WritePaths: []string{abs("/work/proj/build")}, Cwd: cwd}},
		{"move", "move", map[string]any{"Source": "a.txt", "Destination": "/tmp/b.txt"},
			Subject{Class: ClassWrite, Paths: []string{abs("/tmp/b.txt"), abs("/work/proj/a.txt")}, WritePaths: []string{abs("/tmp/b.txt"), abs("/work/proj/a.txt")}, Cwd: cwd}},
		{"copy reads its source", "copy_file", map[string]any{"from": "a.txt", "to": "b.txt"},
			Subject{Class: ClassWrite, Paths: []string{abs("/work/proj/a.txt"), abs("/work/proj/b.txt")}, WritePaths: []string{abs("/work/proj/b.txt")}, Cwd: cwd}},
		{"grep_search", "grep_search", map[string]any{"SearchPath": "src", "Query": "x"},
			Subject{Class: ClassRead, Paths: []string{abs("/work/proj/src")}, Cwd: cwd}},
		{"case-insensitive keys", "view_file", map[string]any{"ABSOLUTE_PATH": "x.go", "search-directory": "d"},
			Subject{Class: ClassRead, Paths: []string{abs("/work/proj/d"), abs("/work/proj/x.go")}, Cwd: cwd}},
		{"send_command_input", "send_command_input", map[string]any{"CommandId": "7", "Input": "rm x\n"},
			Subject{Class: ClassCommand, Command: "rm x\n", Paths: []string{abs("/work/proj/x")}, Cwd: cwd}},
		{"unknown args ignored", "frobnicate", map[string]any{"Foo": "bar", "Path": 3},
			Subject{Class: ClassOther, Cwd: cwd}},
	}
	for _, c := range cases {
		got := ExtractSubject(c.tool, c.args, cwd)
		c.want.Tool = c.tool
		sort.Strings(c.want.Paths)
		sort.Strings(c.want.WritePaths)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
	if runtime.GOOS == "windows" {
		got := ExtractSubject("view_file", map[string]any{"AbsolutePath": "file:///C:/work/proj/a.go", "Cwd": `D:\other`}, cwd)
		if want := []string{abs("/work/proj/a.go")}; got.Cwd != `D:\other` || !reflect.DeepEqual(got.Paths, want) {
			t.Errorf("drive letter uri: %+v", got)
		}
	}
}

// uriPath reads URIs as fileuri.Path does on Windows; elsewhere a URI naming
// a host or a drive stays absolute.
func TestURIPath(t *testing.T) {
	if got := uriPath("/plain"); got != "/plain" {
		t.Errorf("a plain path changed: %q", got)
	}
	cases := map[string]string{
		"file:///a/b%20c.go": "/a/b c.go",
		"file:///a:b/c":      "/a:b/c",
	}
	if runtime.GOOS == "windows" {
		cases["file:///C:/x/a.go"] = `C:\x\a.go`
		cases["file://C:/x/a.go"] = `C:\x\a.go`
		cases["file://srv/share/a.go"] = `\\srv\share\a.go`
	} else {
		cases["file://C:/x/a.go"] = "/x/a.go"
		cases["file:///C:/x/a.go"] = "/C:/x/a.go"
		cases["file://srv/share/a.go"] = "/share/a.go"
	}
	for in, want := range cases {
		if got := uriPath(in); got != filepath.FromSlash(want) {
			t.Errorf("uriPath(%q) = %q, want %q", in, got, filepath.FromSlash(want))
		}
	}
}
