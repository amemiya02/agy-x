//go:build windows

package sandbox

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/amemiya02/agy-x/internal/config"
)

func requireWindowsSandbox(t *testing.T) {
	t.Helper()
	c := Probe()
	if !c.Available {
		t.Skipf("restricted-token sandbox unavailable: %s", c.Detail)
	}
}

func TestWindowsProbe(t *testing.T) {
	c := Probe()
	t.Logf("Probe: %+v", c)
	if c.Platform != "windows" || c.Mechanism != MechRestrictedToken {
		t.Fatalf("unexpected capabilities %+v", c)
	}
	if c.Network || c.ReadDeny {
		t.Fatalf("a restricted token cannot isolate network or deny reads: %+v", c)
	}
	if c.Available && !c.WriteDeny {
		t.Fatalf("inconsistent capabilities %+v", c)
	}
}

func cmdLine(script string) []string { return []string{"cmd.exe", "/d", "/s", "/c", script} }

func TestWindowsSandboxWrites(t *testing.T) {
	requireWindowsSandbox(t)
	isolateDataDir(t)
	base := tempDir(t)
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mkdirs(t, filepath.Join(ws, ".git", "hooks"), outside)
	mustWrite(t, filepath.Join(ws, ".git", "hooks", "pre-commit"), "original")
	cfg := testConfig(t)
	cfg.Sandbox.DenyWrite = []string{`.git\hooks`}
	spec, err := SpecFor(cfg, config.ProfileDev, ws, "", "")
	if err != nil {
		t.Fatal(err)
	}

	out := runSandboxed(t, spec, nil, cmdLine(`echo inside> inside.txt && mkdir sub && echo x> sub\f.txt && del sub\f.txt`)...)
	if out.code != 0 || !exists(filepath.Join(ws, "inside.txt")) {
		t.Fatalf("write inside root failed: %+v", out)
	}
	target := filepath.Join(outside, "escape.txt")
	out = runSandboxed(t, spec, nil, cmdLine(`echo pwned> "`+target+`"`)...)
	if out.code == 0 || exists(target) {
		t.Fatalf("write outside root succeeded: %+v", out)
	}
	for _, script := range []string{
		`echo pwned> .git\hooks\pre-commit`,
		`echo pwned> .git\hooks\post-checkout`,
		`ren .git git-moved`,
		`ren .git\hooks hooks-moved`,
		`echo pwned> .agy-x\x`,
	} {
		if out := runSandboxed(t, spec, nil, cmdLine(script)...); out.code == 0 {
			t.Errorf("%q succeeded: %+v", script, out)
		}
	}
	if got := mustRead(t, filepath.Join(ws, ".git", "hooks", "pre-commit")); got != "original" {
		t.Fatalf("hook modified: %q", got)
	}
	if exists(filepath.Join(ws, ".git", "hooks", "post-checkout")) || !exists(filepath.Join(ws, ".git")) || exists(filepath.Join(ws, ".agy-x", "x")) {
		t.Fatal("protected tree changed")
	}
	if c := aclCachePath(); c == "" || !exists(c) {
		t.Fatalf("ACL cache %q not written", c)
	}
}

func TestWindowsACLOps(t *testing.T) {
	id, err := currentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ops := winACLOps{sid: id.capability}
	for _, w := range []aclWant{
		{Path: dir, Kind: aclAllowWrite, Dir: true},
		{Path: dir, Kind: aclDenyDelete, Dir: true},
	} {
		if ok, err := ops.Has(w, ""); err != nil || ok {
			t.Fatalf("fresh dir already has %s: %v %v", w.Kind, ok, err)
		}
		if err := ops.Apply(w, ""); err != nil {
			t.Fatalf("apply %s: %v", w.Kind, err)
		}
		if ok, err := ops.Has(w, ""); err != nil || !ok {
			t.Fatalf("%s not present after apply: %v %v", w.Kind, ok, err)
		}
	}
	if !strings.HasPrefix(id.capability.String(), "S-1-15-3-1024-") {
		t.Fatalf("capability SID %s", id.capability)
	}
	if id.capability.String() != capabilitySIDString(id.user.String()) {
		t.Fatal("capability SID not derived from the user SID")
	}
}

func TestSetShellCmdLine(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/d", "/s", "/c", `echo "a b" & echo %PATH%`)
	setShellCmdLine(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CmdLine != `cmd.exe /d /s /c "echo "a b" & echo %PATH%"` {
		t.Fatalf("CmdLine %+v", cmd.SysProcAttr)
	}
	other := exec.Command("powershell.exe", "-Command", "x")
	setShellCmdLine(other)
	if other.SysProcAttr != nil && other.SysProcAttr.CmdLine != "" {
		t.Fatal("non-cmd command line rewritten")
	}
	var out strings.Builder
	run := exec.Command("cmd.exe", "/d", "/s", "/c", `echo "quoted arg"`)
	setShellCmdLine(run)
	run.Stdout = &out
	if err := run.Run(); err != nil || strings.TrimSpace(out.String()) != `"quoted arg"` {
		t.Fatalf("cmd.exe output %q, %v", out.String(), err)
	}
}

func TestUserCanWriteWindows(t *testing.T) {
	dir := t.TempDir()
	if !userCanWrite(filepath.Join(dir, "new.txt")) {
		t.Fatal("temp dir not writable")
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if userCanWrite(filepath.Join(sys, "drivers", "etc", "hosts")) && !isElevated() {
		t.Fatal("system file reported writable for a standard user")
	}
}

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
