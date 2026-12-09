package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
)

// Workspace config files are repository content: whatever can write the
// workspace (a cloned repository, a pull, or a command running inside the
// sandbox) can create or edit agy-x.toml. Its settings therefore apply only
// once the user has trusted that exact content. Trust is recorded per file as
// a content hash in the agy-x state directory, which the sandbox never makes
// writable, so a sandboxed command cannot grant trust to a file it wrote.
// Global config files live outside every workspace and are always trusted.

// TrustFileName is the trust store inside the state directory.
const TrustFileName = "trusted-configs.json"

// TrustEntry records one trusted workspace config.
type TrustEntry struct {
	Path      string    `json:"path"`
	Hash      string    `json:"hash"`
	TrustedAt time.Time `json:"trustedAt"`
}

type trustFile struct {
	Version int                   `json:"version"`
	Entries map[string]TrustEntry `json:"entries"`
}

var trustMu sync.Mutex

// TrustStorePath returns the trust store location ("" when the data
// directory cannot be resolved).
func TrustStorePath() string {
	l, err := paths.Planned()
	if err != nil {
		return ""
	}
	return filepath.Join(l.State, TrustFileName)
}

// ContentHash is the trust fingerprint of a config document.
func ContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func trustKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(dir, filepath.Base(abs))
	}
	return filepath.Clean(abs)
}

func readTrust(store string) (trustFile, error) {
	tf := trustFile{Version: 1, Entries: map[string]TrustEntry{}}
	if store == "" {
		return tf, nil
	}
	b, err := os.ReadFile(store)
	if errors.Is(err, os.ErrNotExist) {
		return tf, nil
	}
	if err != nil {
		return tf, fmt.Errorf("config: read trust store: %w", err)
	}
	if err := json.Unmarshal(b, &tf); err != nil {
		return trustFile{Version: 1, Entries: map[string]TrustEntry{}}, fmt.Errorf("config: trust store %s is corrupt: %w", store, err)
	}
	if tf.Entries == nil {
		tf.Entries = map[string]TrustEntry{}
	}
	return tf, nil
}

func writeTrust(store string, tf trustFile) error {
	if store == "" {
		return errors.New("config: no state directory for the trust store")
	}
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		return fmt.Errorf("config: trust store dir: %w", err)
	}
	b, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(store), ".trust-*")
	if err != nil {
		return fmt.Errorf("config: trust store: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, store); err != nil {
		os.Remove(name)
		return fmt.Errorf("config: trust store: %w", err)
	}
	return nil
}

// IsTrusted reports whether data is the trusted content of the workspace
// config at path. A missing or unreadable store trusts nothing.
func IsTrusted(path string, data []byte) bool {
	tf, err := readTrust(TrustStorePath())
	if err != nil {
		return false
	}
	e, ok := tf.Entries[trustKey(path)]
	return ok && e.Hash == ContentHash(data)
}

// Trust records data as the trusted content of the workspace config at path.
func Trust(path string, data []byte) (TrustEntry, error) {
	trustMu.Lock()
	defer trustMu.Unlock()
	store := TrustStorePath()
	tf, err := readTrust(store)
	if err != nil {
		// A corrupt store is replaced rather than blocking the user.
		tf = trustFile{Version: 1, Entries: map[string]TrustEntry{}}
	}
	e := TrustEntry{Path: trustKey(path), Hash: ContentHash(data), TrustedAt: time.Now().UTC().Truncate(time.Second)}
	tf.Entries[e.Path] = e
	return e, writeTrust(store, tf)
}

// TrustFile trusts the current on-disk content of path.
func TrustFile(path string) (TrustEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return TrustEntry{}, fmt.Errorf("config: %w", err)
	}
	return Trust(path, b)
}

// Revoke forgets the trust entry for path (no error when absent).
func Revoke(path string) error {
	trustMu.Lock()
	defer trustMu.Unlock()
	store := TrustStorePath()
	tf, err := readTrust(store)
	if err != nil {
		return err
	}
	key := trustKey(path)
	if _, ok := tf.Entries[key]; !ok {
		return nil
	}
	delete(tf.Entries, key)
	return writeTrust(store, tf)
}

// TrustEntries lists trusted configs sorted by path.
func TrustEntries() ([]TrustEntry, error) {
	tf, err := readTrust(TrustStorePath())
	if err != nil {
		return nil, err
	}
	out := make([]TrustEntry, 0, len(tf.Entries))
	for _, e := range tf.Entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// trustStamp identifies the trust store's state for cache revalidation.
type trustStamp struct {
	exists  bool
	modTime time.Time
	size    int64
}

func currentTrustStamp() trustStamp {
	store := TrustStorePath()
	if store == "" {
		return trustStamp{}
	}
	fi, err := os.Stat(store)
	if err != nil {
		return trustStamp{}
	}
	return trustStamp{exists: true, modTime: fi.ModTime(), size: fi.Size()}
}
