package proc

// The child registry: the daemon records every process group it starts, so
// the next daemon can end the groups a crash left behind.
//
// Why: on POSIX a process group outlives its parent. A daemon that is
// SIGKILLed (or crashes) while a gate check or a language server runs
// leaves that tree running, reparented to init, with nobody to enforce its
// timeout. On Windows the Job Object is created with KILL_ON_JOB_CLOSE, so
// the tree already dies with its owner and the registry is not used.
//
// One small JSON file per group (<pgid>.json) in a private directory under
// the data dir's run dir. A record names the group, the leader's start
// time, the boot, and the owner (pid, start time and session). Sweep runs
// while the new daemon holds the single-instance lock and kills a recorded
// group only when
//   - the record is from this boot (nothing of ours survives a reboot), and
//   - its owner is gone (not this process, not a live, non-zombie process
//     with the owner's start time), and
//   - the group still exists, and
//   - it is provably the recorded group: the leader is alive with the
//     recorded start time, or, the leader being gone, every member is in
//     the owner's session and started no earlier than the leader did. A
//     group id is free for reuse once all of a group's members are gone, and
//     a reused group (a double-forking daemon's setsid) is in a session of
//     its own.
// Anything that cannot be verified is left alone and its record deleted.
// The record is written right after the start and removed when the group
// is killed or closed; a record whose group is gone is just deleted.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Record describes one process group started by an owner process.
type Record struct {
	PGID       int    `json:"pgid"`
	Start      string `json:"start"` // the leader's start time
	Cmd        string `json:"cmd"`
	At         int64  `json:"at"`
	Owner      int    `json:"owner"`
	OwnerStart string `json:"owner_start"`
	OwnerSid   int    `json:"owner_sid,omitempty"` // the owner's session: the group's members stay in it
	Boot       string `json:"boot,omitempty"`
}

// member is one process of a group (groupMembers).
type member struct {
	pid, sid int
	start    string
}

var registry struct {
	mu         sync.Mutex
	dir        string
	ownerStart string
	ownerSid   int
	boot       string
}

// SetRegistry makes this process record the groups it starts in dir
// (created 0700). An empty dir turns recording off. No-op on Windows.
func SetRegistry(dir string) error {
	if !registrySupported {
		return nil
	}
	ownerStart, ownerSid, boot := "", 0, ""
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("proc: registry: %w", err)
		}
		ownerStart, _ = startTime(os.Getpid())
		ownerSid, boot = sessionID(), bootID()
	}
	registry.mu.Lock()
	registry.dir, registry.ownerStart, registry.ownerSid, registry.boot = dir, ownerStart, ownerSid, boot
	registry.mu.Unlock()
	return nil
}

// ClearRegistry turns recording off if dir is still the registry (a later
// SetRegistry from another in-process owner wins).
func ClearRegistry(dir string) {
	registry.mu.Lock()
	if registry.dir == dir {
		registry.dir, registry.ownerStart, registry.ownerSid, registry.boot = "", "", 0, ""
	}
	registry.mu.Unlock()
}

// record writes g's record; called right after the start.
func (g *Group) record() {
	registry.mu.Lock()
	dir, ownerStart, ownerSid, boot := registry.dir, registry.ownerStart, registry.ownerSid, registry.boot
	registry.mu.Unlock()
	if dir == "" || !registrySupported {
		return
	}
	pgid := g.Pid()
	start, _ := startTime(pgid)
	// Bounded, keeping both ends: a sandbox launcher's long profile sits
	// in the middle, the command that runs comes last.
	cmd := strings.Join(g.cmd.Args, " ")
	if len(cmd) > 512 {
		cmd = cmd[:120] + " … " + cmd[len(cmd)-380:]
	}
	b, err := json.Marshal(Record{PGID: pgid, Start: start, Cmd: cmd, At: time.Now().UnixMilli(),
		Owner: os.Getpid(), OwnerStart: ownerStart, OwnerSid: ownerSid, Boot: boot})
	if err != nil {
		return
	}
	path := filepath.Join(dir, strconv.Itoa(pgid)+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return
	}
	g.recordMu.Lock()
	g.recordPath = path
	g.recordMu.Unlock()
}

// forget removes g's record (the group was killed or closed).
func (g *Group) forget() {
	g.recordMu.Lock()
	path := g.recordPath
	g.recordPath = ""
	g.recordMu.Unlock()
	if path != "" {
		_ = os.Remove(path)
	}
}

// Sweep kills the groups recorded in dir whose owner is gone (see the
// package comment for the rules) and deletes their records. It returns the
// groups it killed. A missing dir is not an error. No-op on Windows.
func Sweep(dir string) ([]Record, error) {
	if !registrySupported {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("proc: sweep: %w", err)
	}
	var killed []Record
	var errs []error
	self := os.Getpid()
	selfStart, _ := startTime(self)
	boot := bootID()
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, ".tmp") {
			// An interrupted write; its group (if any) has no record to trust.
			_ = os.Remove(path)
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var r Record
		if err := json.Unmarshal(b, &r); err != nil || r.PGID <= 1 {
			_ = os.Remove(path)
			continue
		}
		if r.Owner == self && (r.OwnerStart == "" || selfStart == "" || r.OwnerStart == selfStart) {
			continue // ours
		}
		if r.Boot != "" && boot != "" && r.Boot != boot {
			_ = os.Remove(path) // from an earlier boot: nothing of it runs
			continue
		}
		if r.Owner > 0 && alive(r.Owner) {
			if s, err := startTime(r.Owner); err != nil || r.OwnerStart == "" || s == r.OwnerStart {
				// The owner (or a process we cannot tell from it) still runs.
				continue
			}
		}
		if !groupExists(r.PGID) {
			_ = os.Remove(path)
			continue
		}
		if !recordedGroup(r) {
			// A reused group id (or one we cannot verify): not ours.
			_ = os.Remove(path)
			continue
		}
		if err := killGroup(r.PGID); err != nil {
			errs = append(errs, fmt.Errorf("kill group %d: %w", r.PGID, err))
			continue
		}
		_ = os.Remove(path)
		killed = append(killed, r)
	}
	return killed, errors.Join(errs...)
}

// recordedGroup reports whether the live group r.PGID is the one r recorded.
func recordedGroup(r Record) bool {
	if r.Start == "" {
		return false
	}
	if alive(r.PGID) {
		s, err := startTime(r.PGID)
		return err == nil && s == r.Start
	}
	// The leader is gone. Every member must be in the owner's session and
	// have started no earlier than the leader.
	if r.OwnerSid <= 0 {
		return false
	}
	members, err := groupMembers(r.PGID)
	if err != nil || len(members) == 0 {
		return false
	}
	for _, m := range members {
		if m.sid != r.OwnerSid {
			return false
		}
		if c, ok := compareStart(m.start, r.Start); !ok || c < 0 {
			return false
		}
	}
	return true
}

// compareStart orders two start times as startTime formats them (Linux clock
// ticks, darwin seconds.microseconds).
func compareStart(a, b string) (int, bool) {
	as, af, ok1 := splitStart(a)
	bs, bf, ok2 := splitStart(b)
	if !ok1 || !ok2 {
		return 0, false
	}
	switch {
	case as != bs:
		if as < bs {
			return -1, true
		}
		return 1, true
	case af != bf:
		if af < bf {
			return -1, true
		}
		return 1, true
	}
	return 0, true
}

func splitStart(s string) (int64, int64, bool) {
	whole, frac, _ := strings.Cut(s, ".")
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	var f int64
	if frac != "" {
		if len(frac) > 9 {
			return 0, 0, false
		}
		f, err = strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64)
		if err != nil {
			return 0, 0, false
		}
	}
	return w, f, true
}
