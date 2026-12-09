package state

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestProfilesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if _, ok := Profile(dir, "/ws"); ok {
		t.Fatal("unexpected profile")
	}
	if err := SetProfile(dir, "/ws", "strict"); err != nil {
		t.Fatal(err)
	}
	if p, ok := Profile(dir, "/ws"); !ok || p != "strict" {
		t.Fatalf("got %q %v", p, ok)
	}
	if err := SetProfile(dir, "/ws", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := Profile(dir, "/ws"); ok {
		t.Fatal("profile not cleared")
	}
	fi, err := os.Stat(filepath.Join(dir, profilesFile))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("profiles file too open: %v", fi.Mode())
	}
}

func TestCorruptFileIsEmpty(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, profilesFile), []byte("{not json"), 0o600)
	if len(Profiles(dir)) != 0 {
		t.Fatal("corrupt file should read as empty")
	}
}

func TestConcurrentSetProfile(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := SetProfile(dir, fmt.Sprintf("/ws%d", i), "dev"); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if n := len(Profiles(dir)); n != 32 {
		t.Fatalf("lost updates: %d", n)
	}
}

func TestAlertsBounded(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 4000; i++ {
		if err := AppendAlert(dir, Alert{Source: "hook", Message: fmt.Sprintf("daemon unavailable %04d ............................................", i)}); err != nil {
			t.Fatal(err)
		}
	}
	fi, _ := os.Stat(filepath.Join(dir, alertsFile))
	if fi.Size() > 2*maxAlertsBytes {
		t.Fatalf("alerts file unbounded: %d", fi.Size())
	}
	a, err := Alerts(dir, 5)
	if err != nil || len(a) != 5 {
		t.Fatalf("alerts %v %v", len(a), err)
	}
	if a[4].Message[len("daemon unavailable "):len("daemon unavailable ")+4] != "3999" {
		t.Fatalf("newest alert wrong: %q", a[4].Message)
	}
}
