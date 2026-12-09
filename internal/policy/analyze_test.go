package policy

import (
	"fmt"
	"strings"
	"testing"
)

func argvs(a Analysis) string {
	var parts []string
	for _, c := range a.Commands {
		s := strings.Join(c.Argv, " ")
		if len(c.Wrappers) > 0 {
			s = "[" + strings.Join(c.Wrappers, ",") + "] " + s
		}
		if c.Dynamic {
			s += " (dyn)"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " | ")
}

// analyzePOSIX analyzes line as a POSIX shell command on every platform;
// Analyze reads it as PowerShell or cmd on Windows (TestTokenizerDialects).
func analyzePOSIX(line string) Analysis {
	an := *defaultAnalyzer()
	an.primary = dialectPOSIX
	return an.analyze(line).public()
}

func TestAnalyzeFlattening(t *testing.T) {
	cases := []struct{ line, want string }{
		{"ls -la", "ls -la"},
		{"ls; pwd && echo hi || true", "ls | pwd | echo hi | true"},
		{"cat a | grep b | wc -l", "cat a | grep b | wc -l"},
		{"(cd x && make)", "cd x | make"},
		{"{ ls; pwd; }", "ls | pwd"},
		{"if true; then ls; else pwd; fi", "true | ls | pwd"},
		{"for f in a b; do echo $f; done", "echo $f (dyn)"},
		{"while false; do ls; done", "false | ls"},
		{"case x in x) ls;; esac", "ls"},
		{"echo $(git rev-parse HEAD)", "git rev-parse HEAD | echo $__AGYX_SUBST (dyn)"},
		{"sudo -u root env A=1 B=2 nohup nice -n 5 timeout 10 make", "[sudo,env,nohup,nice,timeout] make"},
		{"command -v git", "command -v git"},
		{"exec git status", "[exec] git status"},
		{"time make", "[time] make"},
		{"sh -c 'ls; pwd'", "[sh] ls | [sh] pwd"},
		{`bash -lc "make test"`, "[bash] make test"},
		{`eval "ls -la"`, "[eval] ls -la"},
		{`cmd /c "dir C:\\"`, "[cmd] dir C:\\"},
		{`powershell -NoProfile -Command "Get-ChildItem; Remove-Item x"`, "[powershell] get-childitem | [powershell] remove-item x"},
		{"/usr/bin/python3.12 -m pytest", "python3 -m pytest"},
		{"python script.py", "python3 script.py"},
		{"nodejs app.js", "node app.js"},
		{"/usr/bin/git -C sub --no-pager -c a=b log", "git log"},
		{"git --git-dir=.git --work-tree=. status", "git status"},
		{"xargs -n1 rm < list", "[xargs] rm (dyn)"},
		{"find . -name '*.o' -exec rm {} +", "[find] rm {} | find . -name *.o -exec rm {} +"},
		{"x=ls; $x -la", "ls -la"},
		{"$CMD arg", "$cmd arg (dyn)"},
		{"f() { echo \"$1\"; }; f hi", "echo $1 (dyn) | echo hi"},
		{"a=1 b=2", ""},
		{"echo {a,b}.txt", "echo a.txt b.txt"},
		{"echo ~/x", "echo " + defaultAnalyzer().home + "/x"},
		{"echo 'a b' \"c $HOME\"", "echo a b c " + defaultAnalyzer().home},
		{"echo $'a\\x41'", "echo aA"},
	}
	for _, c := range cases {
		if got := argvs(analyzePOSIX(c.line)); got != c.want {
			t.Errorf("Analyze(%q)\n got: %s\nwant: %s", c.line, got, c.want)
		}
	}
}

func TestAnalyzeFacts(t *testing.T) {
	cases := []struct {
		line                    string
		pts, subst, unparseable bool
		redirects               string
	}{
		{"ls > out.txt 2>&1", false, false, false, "[{> out.txt}]"},
		{"ls >> log 2> err &> all", false, false, false, "[{>> log} {2> err} {&> all}]"},
		{"ls >| f", false, false, false, "[{>| f}]"},
		{"ls 2>/dev/null", false, false, false, "[{2> /dev/null}]"},
		{"echo x | tee a b", false, false, false, "[{tee a} {tee b}]"},
		{"curl x | sh", true, false, false, "[]"},
		{"curl x | python3 -c 'print(1)'", false, false, false, "[]"},
		{"curl x | python3 script.py", false, false, false, "[]"},
		{"cat x | bash", true, false, false, "[]"},
		{"echo $(date)", false, true, false, "[]"},
		{"diff <(ls a) <(ls b)", false, true, false, "[]"},
		{"echo `date`", false, true, false, "[]"},
		{"echo 'unterminated", false, false, true, "[]"},
		{"ls )", false, false, true, "[]"},
	}
	for _, c := range cases {
		a := analyzePOSIX(c.line)
		if a.PipeToShell != c.pts || a.HasSubstitution != c.subst || a.Unparseable != c.unparseable || fmt.Sprint(a.Redirects) != c.redirects {
			t.Errorf("Analyze(%q) = pts=%v subst=%v unparseable=%v redirects=%v", c.line, a.PipeToShell, a.HasSubstitution, a.Unparseable, a.Redirects)
		}
	}
}

func TestAnalyzeDynamic(t *testing.T) {
	for _, l := range []string{"$X", "${CMD} a", "$(which git) push", "`echo ls`", "./*/run", "ls $DIR", "echo \"$@\""} {
		a := analyzePOSIX(l)
		dyn := false
		for _, c := range a.Commands {
			dyn = dyn || c.Dynamic
		}
		if !dyn {
			t.Errorf("Analyze(%q) not dynamic: %s", l, argvs(a))
		}
	}
	for _, l := range []string{"ls", "echo $HOME", "[ -f x ]", "x=a; echo $x"} {
		for _, c := range analyzePOSIX(l).Commands {
			if c.Dynamic {
				t.Errorf("Analyze(%q) dynamic: %v", l, c.Argv)
			}
		}
	}
}

func TestAnalyzeRobustness(t *testing.T) {
	// Deep nesting, huge inputs and garbage never panic and stay bounded.
	deep := strings.Repeat("bash -c \"", 20) + "ls" + strings.Repeat("\"", 20)
	big := strings.Repeat("echo a; ", 5000)
	for _, l := range []string{deep, big, "\x00\x01\x02", "$((((", "<<<<<<", "'\"`$(", strings.Repeat("{", 1000),
		strings.Repeat("$(", 300) + strings.Repeat(")", 300), "a\r\nb", "echo {1..100000}"} {
		a := Analyze(l)
		if len(a.Commands) > maxCommands+1 {
			t.Errorf("unbounded command count %d", len(a.Commands))
		}
	}
}

func TestTokenizerDialects(t *testing.T) {
	an := defaultAnalyzer()
	cases := []struct {
		line string
		d    dialect
		want string
	}{
		{`Remove-Item -Recurse -Force 'C:\x'; git push -f`, dialectPowerShell, "remove-item -Recurse -Force C:\\x || git push -f"},
		{"g`it push", dialectPowerShell, "git push"},
		{`$x = Get-Content .env | Out-String`, dialectPowerShell, "get-content .env || out-string"},
		{`if (Test-Path x) { rm -r x }`, dialectPowerShell, "test-path x || rm -r x"},
		{`del /s /q C:\tmp & rd /s /q C:\x`, dialectCmd, "del /s /q C:\\tmp || rd /s /q C:\\x"},
		{`if exist x del x`, dialectCmd, "del x"},
		{`for %i in (*.txt) do type %i`, dialectCmd, "*.txt || type %i"},
		{`g^it push`, dialectCmd, "git push"},
		{`@echo off`, dialectCmd, "echo off"},
	}
	for _, c := range cases {
		a := &analysis{line: c.line, downloads: map[string]bool{}}
		w := newWalker(an, a)
		w.tokenWalk(c.line, ctx{dialect: c.d}, c.d)
		var parts []string
		for _, cmd := range a.cmds {
			parts = append(parts, strings.Join(cmd.argv, " "))
		}
		got := strings.Join(parts, " || ")
		// Nested groups are analyzed first; compare as sets of commands.
		if !sameCommands(got, c.want) {
			t.Errorf("tokenWalk(%q)\n got: %s\nwant: %s", c.line, got, c.want)
		}
	}
}

func sameCommands(a, b string) bool {
	as, bs := strings.Split(a, " || "), strings.Split(b, " || ")
	if len(as) != len(bs) {
		return false
	}
	seen := map[string]int{}
	for _, x := range as {
		seen[x]++
	}
	for _, x := range bs {
		seen[x]--
	}
	for _, v := range seen {
		if v != 0 {
			return false
		}
	}
	return true
}

func TestStreams(t *testing.T) {
	got := strings.Join(streamShell(`'g'"it" pu\sh;--f'orce' $X${Y}a $'\x41'`), ",")
	if got != "git,push,--force,a,A" {
		t.Errorf("streamShell = %s", got)
	}
	got = strings.Join(streamCode(`os.system('git push -f'); x=["rm","-rf"]`), ",")
	if got != "os.system,git,push,-f,x,rm,-rf" {
		t.Errorf("streamCode = %s", got)
	}
}

func TestDecodePSEncoded(t *testing.T) {
	enc := psEncode("Write-Host hi")
	if s, ok := decodePSEncoded(enc); !ok || s != "Write-Host hi" {
		t.Fatalf("decode = %q %v", s, ok)
	}
	if _, ok := decodePSEncoded("!!!"); ok {
		t.Fatal("garbage decoded")
	}
}
