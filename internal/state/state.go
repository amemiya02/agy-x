// Package state holds tiny, atomically written state files that must be
// readable without the daemon (the hook fallback path reads the active
// profile per workspace from here in well under a millisecond).
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const profilesFile = "profiles.json"

// ProfileEntry records a hot-switched profile for one workspace.
type ProfileEntry struct {
	Profile   string `json:"profile"`
	UpdatedAt int64  `json:"updatedAt"`
}

var mu sync.Mutex

// Profiles reads the workspace → profile overrides from dir. A missing or
// corrupt file yields an empty map (callers fall back to config).
func Profiles(dir string) map[string]ProfileEntry {
	b, err := os.ReadFile(filepath.Join(dir, profilesFile))
	if err != nil {
		return map[string]ProfileEntry{}
	}
	m := map[string]ProfileEntry{}
	if json.Unmarshal(b, &m) != nil {
		return map[string]ProfileEntry{}
	}
	return m
}

// Profile returns the override for workspace, if any.
func Profile(dir, workspace string) (string, bool) {
	e, ok := Profiles(dir)[workspace]
	if !ok || e.Profile == "" {
		return "", false
	}
	return e.Profile, true
}

// SetProfile records (profile != "") or clears (profile == "") an override.
func SetProfile(dir, workspace, profile string) error {
	mu.Lock()
	defer mu.Unlock()
	m := Profiles(dir)
	if profile == "" {
		delete(m, workspace)
	} else {
		m[workspace] = ProfileEntry{Profile: profile, UpdatedAt: time.Now().UnixMilli()}
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(filepath.Join(dir, profilesFile), b, 0o600)
}

// WriteAtomic writes data to path via a temp file + fsync + rename.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("state: rename: %w", err)
	}
	ok = true
	return nil
}

// Alert is a fail-closed or degraded-mode event surfaced by doctor and the UI.
type Alert struct {
	At      int64  `json:"at"`
	Source  string `json:"source"`
	Message string `json:"message"`
}

const alertsFile = "alerts.jsonl"
const maxAlertsBytes = 256 << 10

// AppendAlert appends one alert line (bounded file; oldest half dropped when full).
func AppendAlert(dir string, a Alert) error {
	mu.Lock()
	defer mu.Unlock()
	if a.At == 0 {
		a.At = time.Now().UnixMilli()
	}
	p := filepath.Join(dir, alertsFile)
	if fi, err := os.Stat(p); err == nil && fi.Size() > maxAlertsBytes {
		b, err := os.ReadFile(p)
		if err == nil {
			cut := len(b) / 2
			for cut < len(b) && b[cut] != '\n' {
				cut++
			}
			if cut < len(b) {
				_ = WriteAtomic(p, b[cut+1:], 0o600)
			}
		}
	}
	line, err := json.Marshal(a)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// Alerts returns up to limit most recent alerts (newest last).
func Alerts(dir string, limit int) ([]Alert, error) {
	b, err := os.ReadFile(filepath.Join(dir, alertsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Alert
	start := 0
	for i := 0; i <= len(b); i++ {
		if i == len(b) || b[i] == '\n' {
			if i > start {
				var a Alert
				if json.Unmarshal(b[start:i], &a) == nil {
					out = append(out, a)
				}
			}
			start = i + 1
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
