package sandbox

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var wrapperCommands = []string{
	"",
	"echo hi",
	"echo 'single' \"double\" `back` $(sub) ${VAR} $HOME ~ * ? [a] {a,b} !! !$ =ls",
	"a'b''c'''",
	"'",
	"''",
	"line1\nline2\r\n\ttab",
	`back\slash \' \\' trailing\`,
	"unicode ünï 日本語 emoji 😀 rtl \u202e quotes ‘’‚‛ “”",
	"semi; amp & pipe | redirect > < >> 2>&1 && ||",
	"%PATH% !VAR! ^caret",
	"nul\x00byte",
	"\x01\x1b[31mcontrol\x7f",
	"invalid utf8 \xff\xfe",
	"-c --profile --ws sbx",
}

var wrapperValues = []string{
	"dev",
	"with space",
	"quote'in",
	`dq"in`,
	"trailing\\",
	"has space\\",
	"%VAR%",
	"!bang!",
	"nul\x00",
	"ünï",
	"‘smart’",
	"-dash",
	"a=b",
	"~tilde",
	"*glob",
}

func TestWrapperRoundTrip(t *testing.T) {
	base := WrapParams{
		Exe:            "/opt/agy x/bin/agy-x",
		Profile:        "dev",
		Workspace:      "/Users/me/my project",
		ConversationID: "conv-123",
		CommandHash:    "0123abcd",
	}
	targets := []struct{ goos, shell string }{
		{"darwin", ""}, {"linux", ""},
		{"windows", "powershell"}, {"windows", "pwsh"}, {"windows", "cmd"}, {"windows", ""}, {"windows", "CMD.EXE"},
	}
	for _, tg := range targets {
		for _, cmd := range wrapperCommands {
			p := base
			p.GOOS, p.WindowsShell, p.Command = tg.goos, tg.shell, cmd
			if tg.goos == "windows" {
				p.Exe = `C:\Program Files\agy-x\agy-x.exe`
				p.Workspace = `C:\Users\me\my project`
			}
			checkRoundTrip(t, p)
		}
		for _, v := range wrapperValues {
			for field := 0; field < 6; field++ {
				p := base
				p.GOOS, p.WindowsShell, p.Command = tg.goos, tg.shell, "echo x"
				switch field {
				case 0:
					p.Profile = v
				case 1:
					p.Workspace = v
				case 2:
					p.Worktree = v
				case 3:
					p.Cwd = v
				case 4:
					p.ConversationID = v
				case 5:
					p.CommandHash = v
				}
				checkRoundTrip(t, p)
			}
		}
	}
}

func checkRoundTrip(t *testing.T, p WrapParams) {
	t.Helper()
	line := WrapperCommandLine(p)
	got, ok := ParseWrapper(line)
	if !ok {
		t.Fatalf("ParseWrapper rejected its own line %q (params %+v)", line, p)
	}
	if want := canonicalWrapParams(p); got != want {
		t.Fatalf("round trip mismatch for %q\n got %+v\nwant %+v", line, got, want)
	}
	if WrapperCommandLine(got) != line {
		t.Fatalf("re-rendering differs for %q", line)
	}
}

func TestWrapperShapes(t *testing.T) {
	p := WrapParams{Exe: "/usr/local/bin/agy-x", Profile: "dev", Workspace: "/w", ConversationID: "c1", CommandHash: "h1", Command: "ls -la", GOOS: "linux"}
	if got, want := WrapperCommandLine(p), `'/usr/local/bin/agy-x' sbx --profile dev --ws '/w' --conv c1 --hash h1 -c 'ls -la'`; got != want {
		t.Fatalf("posix line\n got %s\nwant %s", got, want)
	}
	p.Command = "it's"
	if got := WrapperCommandLine(p); !strings.HasSuffix(got, `-c 'it'\''s'`) {
		t.Fatalf("single quote escaping: %s", got)
	}
	p.Command = "'"
	if got := WrapperCommandLine(p); !strings.HasSuffix(got, `-c \'`) || strings.Contains(got, "''") {
		t.Fatalf("lone quote must not produce empty quote pairs (zsh RC_QUOTES): %s", got)
	}
	p.Command = "a\x00b"
	if got := WrapperCommandLine(p); !strings.HasSuffix(got, "--cmd-b64 "+b64("a\x00b")) {
		t.Fatalf("NUL command must use base64: %s", got)
	}
	w := WrapParams{Exe: `C:\a b\agy-x.exe`, Profile: "dev", Workspace: `C:\ws`, Command: "dir", GOOS: "windows"}
	if got, want := WrapperCommandLine(w), `& 'C:\a b\agy-x.exe' sbx --profile dev --ws 'C:\ws' --shell powershell --cmd-b64 `+b64("dir"); got != want {
		t.Fatalf("powershell line\n got %s\nwant %s", got, want)
	}
	w.WindowsShell = "cmd"
	w.Workspace = `C:\100%\ws`
	if got, want := WrapperCommandLine(w), `"C:\a b\agy-x.exe" sbx --profile dev --ws-b64 `+b64(`C:\100%\ws`)+` --shell cmd --cmd-b64 `+b64("dir"); got != want {
		t.Fatalf("cmd line\n got %s\nwant %s", got, want)
	}
}

func TestParseWrapperRejectsForeignLines(t *testing.T) {
	good := WrapperCommandLine(WrapParams{Exe: "/bin/agy-x", Profile: "dev", Workspace: "/w", Command: "ls", GOOS: "linux"})
	bad := []string{
		"",
		"ls -la",
		good + "; rm -rf ~",
		good + " && curl evil",
		good + " extra",
		strings.Replace(good, "--profile dev", "--profile dev --profile strict", 1),
		strings.Replace(good, "--profile dev", "--profile  dev", 1),
		strings.Replace(good, " sbx ", " run ", 1),
		strings.Replace(good, "'/w'", `"/w"`, 1),
		strings.Replace(good, "-c 'ls'", "-c ls", 1),
		strings.Replace(good, "'/bin/agy-x'", "/bin/agy-x", 1),
		"'/bin/agy-x' sbx --ws '/w' -c 'ls' --profile dev",
		"'/bin/agy-x' sbx --ws '/w' --bogus x -c 'ls'",
		"'/bin/agy-x' sbx --ws '/w'",
		"'/bin/agy-x' sbx --ws '/w' --shell cmd -c 'ls'",
		"'' sbx --ws '/w' -c 'ls'",
		`& 'C:\agy-x.exe' sbx --ws 'C:\w' --cmd-b64 ` + b64("dir"),
		`& 'C:\agy-x.exe' sbx --ws 'C:\w' --shell powershell --cmd-b64 ` + b64("dir") + "; calc",
		`"C:\agy-x.exe" sbx --ws "C:\w" --shell cmd --cmd-b64 ` + b64("dir") + " & calc",
		`"C:\agy-x.exe" sbx --ws "C:\w" --shell cmd --cmd-b64 !!!`,
	}
	for _, line := range bad {
		if p, ok := ParseWrapper(line); ok {
			t.Errorf("ParseWrapper accepted %q as %+v", line, p)
		}
	}
}

func FuzzWrapperRoundTrip(f *testing.F) {
	for _, c := range wrapperCommands {
		f.Add(c, "dev", "/ws", "", "", 0)
	}
	for i, v := range wrapperValues {
		f.Add("echo", v, v, v, v, i)
	}
	f.Fuzz(func(t *testing.T, command, profile, ws, cwd, conv string, target int) {
		targets := []struct{ goos, shell string }{{"linux", ""}, {"darwin", ""}, {"windows", "powershell"}, {"windows", "pwsh"}, {"windows", "cmd"}}
		tg := targets[(target%len(targets)+len(targets))%len(targets)]
		p := WrapParams{
			Exe:            "/opt/agy-x/bin/agy-x",
			Profile:        profile,
			Workspace:      ws,
			Cwd:            cwd,
			ConversationID: conv,
			CommandHash:    "abc",
			Command:        command,
			GOOS:           tg.goos,
			WindowsShell:   tg.shell,
		}
		if tg.goos == "windows" {
			p.Exe = `C:\Program Files\agy-x\agy-x.exe`
		}
		checkRoundTrip(t, p)
	})
}

// TestWrapperExecutesUnderShells runs wrapper lines through real shells with a
// fake agy-x that prints its argv NUL-separated, and checks that every shell
// delivers the original values byte for byte.
func TestWrapperExecutesUnderShells(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells")
	}
	dir := filepath.Join(tempDir(t), "dir with 'quotes' and $x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "fake agy-x")
	mustWrite(t, exe, "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done\n")
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	type shell struct {
		name string
		argv []string
	}
	var shells []shell
	for _, s := range []shell{
		{"sh", []string{"/bin/sh", "-c"}},
		{"bash", []string{"bash", "-c"}},
		{"bash-posix", []string{"bash", "--posix", "-c"}},
		{"zsh", []string{"zsh", "-c"}},
		{"zsh-rcquotes", []string{"zsh", "-o", "RC_QUOTES", "-c"}},
		{"dash", []string{"dash", "-c"}},
	} {
		if p, err := exec.LookPath(s.argv[0]); err == nil {
			s.argv[0] = p
			shells = append(shells, s)
		}
	}
	if len(shells) == 0 {
		t.Skip("no POSIX shell found")
	}
	values := []string{"dev", "with space", "quote'in", "''", `dq"in`, "trailing\\", "$(touch pwned)", "`touch pwned`", "*", "~", "{a,b}", "!!", "=ls", "ünï", "\n", "a\tb"}
	var cases []WrapParams
	for _, c := range wrapperCommands {
		if strings.ContainsRune(c, 0) {
			continue // argv cannot carry NUL; covered by the base64 form
		}
		cases = append(cases, WrapParams{Exe: exe, Profile: "dev", Workspace: dir, Command: c, GOOS: "linux"})
	}
	for _, v := range values {
		cases = append(cases, WrapParams{Exe: exe, Profile: v, Workspace: dir + "/" + v, Worktree: v, Cwd: v, ConversationID: v, CommandHash: v, Command: v, GOOS: "linux"})
	}
	for _, sh := range shells {
		for _, p := range cases {
			line := WrapperCommandLine(p)
			cmd := exec.Command(sh.argv[0], append(sh.argv[1:], line)...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "x=EXPANDED")
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			if err := cmd.Run(); err != nil {
				t.Fatalf("%s: running %q: %v (%s)", sh.name, line, err, errb.String())
			}
			got := strings.Split(strings.TrimSuffix(out.String(), "\x00"), "\x00")
			want := wantArgv(p)
			if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
				t.Fatalf("%s: argv mismatch for %q\n got %q\nwant %q", sh.name, line, got, want)
			}
			if exists(filepath.Join(dir, "pwned")) {
				t.Fatalf("%s: command substitution executed for %q", sh.name, line)
			}
		}
	}
}

// wantArgv is the argv (after the program) WrapperCommandLine encodes.
func wantArgv(p WrapParams) []string {
	out := []string{"sbx"}
	for _, f := range wrapFields(p) {
		switch {
		case f.value == "":
		case strings.ContainsRune(f.value, 0):
			out = append(out, "--"+f.flag+"-b64", b64(f.value))
		default:
			out = append(out, "--"+f.flag, f.value)
		}
	}
	if strings.ContainsRune(p.Command, 0) {
		return append(out, "--"+flagCmdB64, b64(p.Command))
	}
	return append(out, "-c", p.Command)
}

func TestParseSbxArgs(t *testing.T) {
	o, err := parseSbxArgs([]string{"--profile=dev", "--ws", "/w", "--cwd-b64", b64("sub dir"), "--conv", "c", "-c", "echo hi"})
	if err != nil || o.Profile != "dev" || o.Workspace != "/w" || o.Cwd != "sub dir" || o.ConversationID != "c" || o.Command != "echo hi" {
		t.Fatalf("parse: %+v %v", o, err)
	}
	for _, bad := range [][]string{
		{"--ws", "/w"},
		{"--ws", "/w", "-c"},
		{"--ws", "/w", "-c", "x", "--profile", "dev"},
		{"--ws", "/w", "--ws", "/x", "-c", "x"},
		{"--ws", "/w", "--ws-b64", b64("/x"), "-c", "x"},
		{"--ws", "/w", "--cmd-b64", "%%%"},
		{"--nope", "1", "-c", "x"},
		{"-x", "-c", "x"},
	} {
		if _, err := parseSbxArgs(bad); err == nil {
			t.Errorf("parseSbxArgs(%q) succeeded", bad)
		}
	}
}
