package proc

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHelperProcess is re-executed as a child: it spawns a grandchild that
// sleeps, prints the grandchild pid, then sleeps itself.
func TestHelperProcess(t *testing.T) {
	switch os.Getenv("AGYX_PROC_HELPER") {
	case "parent":
		c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
		if err := c.Start(); err != nil {
			os.Exit(3)
		}
		os.Stdout.WriteString(strconv.Itoa(c.Process.Pid) + "\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	case "sleeper":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "spawn-exit":
		// A leader that leaves a member of its group behind.
		c := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(), "AGYX_PROC_HELPER=sleeper")
		if err := c.Start(); err != nil {
			os.Exit(3)
		}
		os.Stdout.WriteString(strconv.Itoa(c.Process.Pid) + "\n")
		os.Exit(0)
	}
}

func TestGroupKillsGrandchildren(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	cmd.Env = append(os.Environ(), "AGYX_PROC_HELPER=parent")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	g, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	go g.Wait()
	buf := make([]byte, 64)
	n, err := out.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	grand, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		t.Fatalf("bad pid %q", buf[:n])
	}
	if !Alive(grand) {
		t.Fatal("grandchild not alive")
	}
	if err := g.Terminate(500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-g.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not exit")
	}
	deadline := time.Now().Add(5 * time.Second)
	for Alive(grand) && !zombie(grand) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived group termination", grand)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// zombie reports an exited-but-unreaped process (its parent was killed, so it
// is reparented and reaped by init shortly; treat as dead).
func zombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	f := strings.Fields(string(b))
	return len(f) > 2 && f[2] == "Z"
}

func TestAlive(t *testing.T) {
	if !Alive(os.Getpid()) {
		t.Fatal("self not alive")
	}
	if Alive(0) || Alive(-1) {
		t.Fatal("invalid pid alive")
	}
}
