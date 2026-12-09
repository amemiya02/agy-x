package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRestrictivePatterns(t *testing.T) {
	an := defaultAnalyzer()
	cases := []struct {
		pat, cmd string
		want     bool
	}{
		{"git push --force", "git push --force", true},
		{"git push --force", "git push origin main --force", true},
		{"git push --force", "git push --force=yes", true},
		{"git push --force", "git push --force-with-lease", false},
		{"git push --force*", "git push --force-with-lease", true},
		{"git push -f", "git push -uf origin", true},
		{"git push -f", "git push -F", true},
		{"git push -f", "git push --follow-tags", false},
		{"git push", "git pull", false},
		{"kubectl delete", "kubectl -n prod delete pod x", true},
		{"kubectl delete", "kubectl get pods", false},
		{"python manage.py migrate", "python3 ./manage.py migrate --plan", true},
		{"python manage.py migrate", "python3 manage.py makemigrations", false},
		{"aws s3 sync --delete", "aws s3 sync . s3://b --delete", true},
		{"terraform state rm", "terraform state rm aws_x.y", true},
		{"helm *", "helm list", true},
		{"rm -r", "rm -fR x", true},
		{"rm -r", "rm --recursive x", false},
		{"remove-item -recurse", "Remove-Item -Recurse:$true x", true},
		{"format c:", "format C:", true},
		{"init 0", "init 6", false},
	}
	for _, c := range cases {
		p := compilePattern(c.pat, an)
		argv := strings.Fields(c.cmd)
		prog := an.norm(argv[0])
		got := p.progMatch(prog, "") && p.matchRestrictive(lowerAll(argv[1:]))
		if got != c.want {
			t.Errorf("restrictive %q vs %q = %v, want %v", c.pat, c.cmd, got, c.want)
		}
	}
}

func TestAllowPatterns(t *testing.T) {
	an := defaultAnalyzer()
	cases := []struct {
		pat, cmd string
		want     bool
	}{
		{"git status", "git status", true},
		{"git status", "git status --short", true},
		{"git status", "git -C x status", false},
		{"git remote -v", "git remote add x", false},
		{"npm run test", "npm run test -- --watch", true},
		{"npm run test", "npm run build", false},
		{"go *", "go anything", true},
		{"go test **", "go test ./... -run X", true},
		{"python --version", "python3 --version", true},
	}
	for _, c := range cases {
		p := compilePattern(c.pat, an)
		argv := strings.Fields(c.cmd)
		got := p.progMatch(an.norm(argv[0]), "") && p.matchAllow(argv[1:])
		if got != c.want {
			t.Errorf("allow %q vs %q = %v, want %v", c.pat, c.cmd, got, c.want)
		}
	}
	// Dynamic program positions match only patterns with arguments when
	// fully unknown, and by glob otherwise.
	p := compilePattern("git push -f", an)
	if !p.progMatch("", "*") || !p.progMatch("", "g*") || p.progMatch("", "ls*") {
		t.Error("dynamic program matching")
	}
	if compilePattern("reboot", an).progMatch("", "*") {
		t.Error("an unknown program must not match every argument-less pattern")
	}
}

func TestGlobMatching(t *testing.T) {
	home, _ := os.UserHomeDir()
	pc := &pathCtx{e: &Engine{}, ws: filepath.FromSlash("/ws"), home: home}
	cases := []struct {
		glob, path string
		want       bool
	}{
		{"**/.env", "/ws/.env", true},
		{"**/.env", "/ws/a/b/.env", true},
		{"**/.env", "/ws/.env.local", false},
		{"**/.env.*", "/ws/.env.local", true},
		{"**/*.pem", "/x/key.pem", true},
		{"**/.ssh/**", "/home/u/.ssh", true},
		{"**/.ssh/**", "/home/u/.ssh/id_rsa", true},
		{"**/.kube/config", "/home/u/.kube/config", true},
		{"**/.kube/config", "/home/u/.kube/cache", false},
		{"**/service-account*.json", "/ws/service-account-prod.json", true},
		{"docs/**", "/ws/docs/a.md", true},
		{"docs/**", "/other/docs/a.md", false},
		{"/etc/**", "/etc/passwd", true},
		{"~/.aws/**", filepath.Join(home, ".aws", "credentials"), true},
	}
	for _, c := range cases {
		g := compileGlob(c.glob)
		p := filepath.FromSlash(c.path)
		if runtime.GOOS == "windows" && strings.HasPrefix(c.path, "/") {
			p = "C:" + p
			if strings.HasPrefix(c.glob, "/") {
				g = compileGlob("C:" + c.glob)
			}
			if c.glob == "docs/**" {
				pc.ws = `C:\ws`
			}
		}
		if got := g.match(pc.forms(canon(p))); got != c.want {
			t.Errorf("glob %q vs %q = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}
