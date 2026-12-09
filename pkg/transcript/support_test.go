package transcript

import "testing"

func TestCompileAllRegexps(t *testing.T) {
	if err := compileAllRegexps(); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyTool(t *testing.T) {
	cases := map[string]ToolClass{
		"view_file":            ClassRead,
		"replace_file_content": ClassWrite,
		"run_command":          ClassCommand,
		"search_web":           ClassNetwork,
		"browser_navigate":     ClassBrowser,
		"mcp_github_issue":     ClassMCP,
		"unknown_tool":         ClassOther,
	}
	for name, want := range cases {
		if got := ClassifyTool(name); got != want {
			t.Errorf("ClassifyTool(%q) = %q, want %q", name, got, want)
		}
	}
}
