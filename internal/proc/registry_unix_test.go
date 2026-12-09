//go:build !windows

package proc

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRegistryHelper is re-executed as a fake daemon: it records its groups
// in $AGYX_REGISTRY_DIR, starts a group, prints its pgid and waits to be
// killed. With AGYX_GROUP_MODE=spawn-exit the group's leader exits first and
// leaves a member behind.
func TestRegistryHelper(t *testing.T) {
	dir := os.Getenv("AGYX_REGISTRY_DIR")
	if os.Getenv("AGYX_PROC_HELPER") != "owner" || dir == "" {
		return
	}
	if err := SetRegistry(dir); err != nil {
		os.Exit(3)
	}
	mode := os.Getenv("AGYX_GROUP_MODE")
	if mode == "" {
		mode = "sleeper"
	}
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER="+mode)
	out, err := c.StdoutPipe()
	if err != nil {
		os.Exit(4)
	}
	g, err := Start(c)
	if err != nil {
		os.Exit(4)
	}
	if mode == "spawn-exit" {
		if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			os.Exit(5)
		}
		_ = g.Wait() // the leader is gone, its member runs on
	}
	os.Stdout.WriteString(strconv.Itoa(g.Pid()) + "\n")
	time.Sleep(time.Minute)
	os.Exit(0)
}

// orphan starts a fake daemon that records a group in dir, kills the daemon
// with SIGKILL (no cleanup runs) and returns the surviving group.
func orphan(t *testing.T, dir, mode string) int {
	t.Helper()
	owner := exec.Command(os.Args[0], "-test.run=TestRegistryHelper")
	owner.Env = append(os.Environ(), "AGYX_PROC_HELPER=owner", "AGYX_REGISTRY_DIR="+dir, "AGYX_GROUP_MODE="+mode)
	out, err := owner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("owner output: %v", err)
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("bad pgid %q", line)
	}
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = owner.Wait()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	if !groupExists(pgid) {
		t.Fatalf("the group %d died with its owner; nothing to test", pgid)
	}
	return pgid
}

func waitGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for groupExists(pgid) && !zombie(pgid) {
		if time.Now().After(deadline) {
			t.Fatalf("group %d still runs", pgid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSweepKillsTheGroupsOfADeadOwner(t *testing.T) {
	dir := t.TempDir()
	pgid := orphan(t, dir, "sleeper")
	if _, err := os.Stat(filepath.Join(dir, strconv.Itoa(pgid)+".json")); err != nil {
		t.Fatalf("no record for the group: %v", err)
	}
	killed, err := Sweep(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(killed) != 1 || killed[0].PGID != pgid || !strings.Contains(killed[0].Cmd, "TestHelperProcess") {
		t.Fatalf("killed %+v, want group %d", killed, pgid)
	}
	waitGroupGone(t, pgid)
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("records left: %v", left)
	}
	// A second sweep finds nothing.
	if again, err := Sweep(dir); err != nil || len(again) != 0 {
		t.Fatalf("second sweep: %+v %v", again, err)
	}
}

func TestSweepLeavesAReusedPIDAlone(t *testing.T) {
	// A live group that is not the recorded one: same pgid, other start time.
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
	g, err := Start(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Kill(); _ = g.Wait() }()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skip("no true(1):", err)
	}
	dir := t.TempDir()
	rec, _ := json.Marshal(Record{PGID: g.Pid(), Start: "not-its-start-time", Owner: dead.Process.Pid, OwnerStart: "gone"})
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(g.Pid())+".json"), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	killed, err := Sweep(dir)
	if err != nil || len(killed) != 0 {
		t.Fatalf("sweep killed %+v (%v); the group is not the recorded one", killed, err)
	}
	if !groupExists(g.Pid()) {
		t.Fatal("a foreign group was killed")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("the stale record stayed: %v", left)
	}
}

func TestSweepKeepsTheRecordsOfALiveOwner(t *testing.T) {
	if _, err := startTime(os.Getpid()); err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	dir := t.TempDir()
	// This process owns the group: never swept, even with a matching group.
	if err := SetRegistry(dir); err != nil {
		t.Fatal(err)
	}
	defer ClearRegistry(dir)
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
	g, err := Start(c)
	if err != nil {
		t.Fatal(err)
	}
	go g.Wait()
	path := filepath.Join(dir, strconv.Itoa(g.Pid())+".json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no record: %v", err)
	}
	if killed, err := Sweep(dir); err != nil || len(killed) != 0 {
		t.Fatalf("swept its own process's group: %+v %v", killed, err)
	}
	if !groupExists(g.Pid()) {
		t.Fatal("own group killed")
	}
	// Kill removes the record.
	if err := g.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("record left after Kill: %v", err)
	}
}

func TestCloseRemovesTheRecord(t *testing.T) {
	dir := t.TempDir()
	if err := SetRegistry(dir); err != nil {
		t.Fatal(err)
	}
	defer ClearRegistry(dir)
	g, err := Start(exec.Command("true"))
	if err != nil {
		t.Skip("no true(1):", err)
	}
	_ = g.Wait()
	if n, _ := os.ReadDir(dir); len(n) != 1 {
		t.Fatalf("records: %v", n)
	}
	_ = g.Close()
	if n, _ := os.ReadDir(dir); len(n) != 0 {
		t.Fatalf("record left after Close: %v", n)
	}
	ClearRegistry(dir)
	g2, err := Start(exec.Command("true"))
	if err != nil {
		t.Fatal(err)
	}
	_ = g2.Wait()
	if n, _ := os.ReadDir(dir); len(n) != 0 {
		t.Fatalf("recorded after ClearRegistry: %v", n)
	}
}

func TestStartTimeIdentifiesAProcess(t *testing.T) {
	a, err := startTime(os.Getpid())
	if err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	b, err := startTime(os.Getpid())
	if err != nil || a != b || a == "" {
		t.Fatalf("start time not stable: %q %q %v", a, b, err)
	}
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	other, err := startTime(c.Process.Pid)
	if err != nil || other == "" {
		t.Fatalf("child start time: %q %v", other, err)
	}
	if _, err := startTime(1 << 30); err == nil {
		t.Fatal("start time of a pid that cannot exist")
	}
}

func TestSweepKillsALeaderlessGroupOfADeadOwner(t *testing.T) {
	if _, err := startTime(os.Getpid()); err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	dir := t.TempDir()
	pgid := orphan(t, dir, "spawn-exit")
	if Alive(pgid) {
		t.Fatalf("the leader %d still runs", pgid)
	}
	killed, err := Sweep(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(killed) != 1 || killed[0].PGID != pgid {
		t.Fatalf("killed %+v, want the leaderless group %d", killed, pgid)
	}
	waitGroupGone(t, pgid)
}

// A group id reused by an unrelated program (here: a new session whose
// leader exited, as a double-forking daemon leaves it) is not ours, even
// though its leader is gone and the record's owner is dead.
func TestSweepLeavesAReusedLeaderlessGroupAlone(t *testing.T) {
	if _, err := startTime(os.Getpid()); err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER=spawn-exit")
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	pgid := c.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	if _, err := strconv.Atoi(strings.TrimSpace(string(out))); err != nil || !groupExists(pgid) {
		t.Fatalf("no leaderless group %d (%q)", pgid, out)
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skip("no true(1):", err)
	}
	dir := t.TempDir()
	rec, _ := json.Marshal(Record{PGID: pgid, Start: "0", Owner: dead.Process.Pid, OwnerStart: "gone", OwnerSid: sessionID(), Boot: bootID()})
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pgid)+".json"), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	killed, err := Sweep(dir)
	if err != nil || len(killed) != 0 {
		t.Fatalf("sweep killed %+v (%v); the group is in another session", killed, err)
	}
	if !groupExists(pgid) {
		t.Fatal("a foreign group was killed")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("the stale record stayed: %v", left)
	}
}

func TestSweepDropsRecordsOfAnotherBootOrAnotherSelf(t *testing.T) {
	if _, err := startTime(os.Getpid()); err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
	g, err := Start(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Kill(); _ = g.Wait() }()
	leader, err := startTime(g.Pid())
	if err != nil {
		t.Fatal(err)
	}
	write := func(r Record) string {
		dir := t.TempDir()
		b, _ := json.Marshal(r)
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(r.PGID)+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if boot := bootID(); boot != "" {
		// The same pgid and leader start time, but recorded in another boot.
		dir := write(Record{PGID: g.Pid(), Start: leader, Owner: 1 << 30, OwnerStart: "x", Boot: "another-boot"})
		if killed, err := Sweep(dir); err != nil || len(killed) != 0 {
			t.Fatalf("killed a group recorded in another boot: %+v %v", killed, err)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Fatalf("the other boot's record stayed: %v", left)
		}
	}
	// A record naming this pid with another start time was written by an
	// earlier process that had this pid: it is swept, not skipped as ours.
	dir := write(Record{PGID: g.Pid(), Start: leader, Owner: os.Getpid(), OwnerStart: "other", Boot: bootID()})
	killed, err := Sweep(dir)
	if err != nil || len(killed) != 1 {
		t.Fatalf("an earlier owner with this pid: killed %+v %v, want the group", killed, err)
	}
}

func TestCompareStart(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"100", "99", 1, true},
		{"99", "100", -1, true},
		{"100", "100", 0, true},
		{"1700000000.000002", "1700000000.000010", -1, true},
		{"1700000001.000000", "1700000000.999999", 1, true},
		{"1700000000.5", "1700000000.400000", 1, true},
		{"", "1", 0, false},
		{"x", "1", 0, false},
	} {
		got, ok := compareStart(c.a, c.b)
		if got != c.want || ok != c.ok {
			t.Errorf("compareStart(%q, %q) = %d, %v; want %d, %v", c.a, c.b, got, ok, c.want, c.ok)
		}
	}
}
