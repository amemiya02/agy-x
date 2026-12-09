package vcs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPruneKeepsIDsAndCutsHistory(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	s.pruneGrace = 0
	now := time.Now()
	clock := now
	s.now = func() time.Time { return clock }
	at := func(ago time.Duration) { clock = now.Add(-ago) }

	writeFile(t, ws, ".gitignore", "*.env\n")
	// An early capture that no kept checkpoint can use.
	at(30 * time.Hour)
	writeFile(t, ws, "early.env", "early capture\n")
	early, err := s.CaptureFiles([]string{"early.env"}, ReasonPreWrite)
	if err != nil {
		t.Fatal(err)
	}
	var a []*Checkpoint
	for i := 0; i < 5; i++ {
		at(time.Duration(20-i) * time.Hour)
		writeFile(t, ws, "a.txt", fmt.Sprintf("a%d\n", i))
		var blobs []PathBlob
		if i == 0 {
			writeFile(t, ws, "first.env", "secret in first\n")
			if blobs, err = s.CaptureFiles([]string{"first.env"}, ReasonIgnored); err != nil {
				t.Fatal(err)
			}
		}
		a = append(a, checkpointT(t, s, CheckpointOpts{ConversationID: "A", TurnIndex: i, Blobs: blobs}))
	}
	// A capture taken after A[3]: kept because A[3] survives.
	at(16*time.Hour + 30*time.Minute)
	writeFile(t, ws, "late.env", "late capture\n")
	late, err := s.CaptureFiles([]string{"late.env"}, ReasonPreWrite)
	if err != nil {
		t.Fatal(err)
	}
	var b []*Checkpoint
	for i := 0; i < 2; i++ {
		at(time.Duration(10-i) * time.Hour)
		writeFile(t, ws, "b.txt", fmt.Sprintf("b%d\n", i))
		b = append(b, checkpointT(t, s, CheckpointOpts{ConversationID: "B", TurnIndex: i}))
	}
	at(time.Minute)
	writeFile(t, ws, "c.txt", "c\n")
	c := checkpointT(t, s, CheckpointOpts{ConversationID: "C"})
	if b[0].Parent != a[4].ID || c.Parent != b[1].ID {
		t.Fatal("unexpected chain layout")
	}
	at(0)

	n, err := s.Prune(ctx, 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("pruned %d, want 3", n)
	}
	listA, err := s.List(ctx, "A", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 2 || listA[0].ID != a[4].ID || listA[1].ID != a[3].ID {
		t.Fatalf("List(A) = %v", ids(listA))
	}
	if listA[1].Parent != "" {
		t.Fatalf("boundary checkpoint still has parent %s", listA[1].Parent)
	}
	all, _ := s.List(ctx, "", 0)
	if len(all) != 5 {
		t.Fatalf("List(all) = %v", ids(all))
	}
	for _, cp := range []*Checkpoint{a[3], a[4], b[0], b[1], c} {
		got, err := s.Get(ctx, cp.ID)
		if err != nil || got.Tree != cp.Tree {
			t.Fatalf("kept checkpoint %s changed: %+v %v", cp.ID, got, err)
		}
	}
	gitDir := "--git-dir=" + s.gitDir
	for _, cp := range a[:3] {
		if _, err := s.Get(ctx, cp.ID); !errors.Is(err, ErrCheckpointNotFound) {
			t.Fatalf("deleted checkpoint %s still readable: %v", cp.ID, err)
		}
	}
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", early[0].OID); err == nil {
		t.Fatal("expired capture survived gc")
	}
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", late[0].OID); err != nil {
		t.Fatalf("capture newer than a kept checkpoint was pruned: %v", err)
	}
	refs := gitT(t, g, ws, gitDir, "for-each-ref", "--format=%(refname)")
	if strings.Contains(refs, refBlobsPrefix+a[0].ID) {
		t.Fatalf("blob anchor of a deleted checkpoint kept:\n%s", refs)
	}
	shallow, _ := os.ReadFile(filepath.Join(s.gitDir, "shallow"))
	if strings.TrimSpace(string(shallow)) != a[3].ID {
		t.Fatalf("shallow = %q", shallow)
	}
	if out := gitT(t, g, ws, gitDir, "fsck", "--connectivity-only"); strings.Contains(out, "missing") {
		t.Fatalf("fsck: %s", out)
	}
	// The oldest kept checkpoint still rewinds correctly.
	rewindT(t, s, a[3].ID, RewindOpts{ConversationID: "A"})
	if readFile(t, ws, "a.txt") != "a3\n" || exists(ws, "b.txt") {
		t.Fatal("rewind to boundary checkpoint failed")
	}
	// New checkpoints continue the kept chain.
	writeFile(t, ws, "a.txt", "a5\n")
	next := checkpointT(t, s, CheckpointOpts{ConversationID: "A"})
	if next.Parent == "" {
		t.Fatal("new checkpoint has no parent")
	}

	// Nothing left to delete with a generous policy.
	if n, err := s.Prune(ctx, 10, 24*time.Hour); err != nil || n != 0 {
		t.Fatalf("second prune = %d, %v", n, err)
	}
	// Drop everything.
	clock = now.Add(time.Hour)
	n, err = s.Prune(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all, _ := s.List(ctx, "", 0); len(all) != 0 || n == 0 {
		t.Fatalf("after full prune: %d deleted, %v left", n, ids(all))
	}
	if refs := gitT(t, g, ws, gitDir, "for-each-ref", "refs/agy-x/checkpoints", "refs/agy-x/all"); refs != "" {
		t.Fatalf("refs left: %s", refs)
	}
	writeFile(t, ws, "a.txt", "fresh\n")
	fresh := checkpointT(t, s, CheckpointOpts{ConversationID: "A"})
	if fresh.Parent != "" {
		t.Fatalf("fresh root has parent %s", fresh.Parent)
	}
	if _, err := s.Prune(ctx, -1, 0); err == nil {
		t.Fatal("negative keep accepted")
	}
}
