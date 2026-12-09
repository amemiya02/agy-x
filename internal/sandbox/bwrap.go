package sandbox

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
)

// statFunc reports whether p exists and whether it is a directory.
type statFunc func(p string) (exists, dir bool)

func osStat(p string) (bool, bool) {
	fi, err := os.Stat(p)
	if err != nil {
		return false, false
	}
	return true, fi.IsDir()
}

// osResolve returns p with its symlinks resolved, or p when that fails.
func osResolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// bwrapOptions carries host facts that are not part of the Spec.
type bwrapOptions struct {
	// Hide are paths whose contents must be invisible and unreachable inside
	// the sandbox: command-execution sockets and their directories.
	Hide []string
	// Pins are existing ancestors of ReadOnly paths inside writable roots;
	// self bind mounts turn them into mount points, which cannot be renamed
	// or removed.
	Pins []string
	Stat statFunc
	// Resolve resolves symlinks in a mount target. bwrap creates targets in
	// the new root before it pivots into it, so an absolute symlink on the
	// way (/var/run -> /run) points outside the new root and the mount
	// fails, which leaves no sandbox at all. It defaults to the real file
	// system's with the real Stat and to none with a fake one.
	//
	// Read-only and hiding mounts go to the resolved target. A writable
	// mount is made only where the path resolves to itself: writable roots
	// are canonical or real directories when the Spec is made, and pins are
	// real directories, so one that resolves elsewhere now was swapped for
	// a link since (by a command in another sandbox, say), and its target
	// must not become writable.
	Resolve func(string) string
}

// bwrapArgs builds the bubblewrap argument list (without the bwrap path)
// for argv under spec. Later mounts shadow earlier ones, so the order is:
// read-only root, devices, writable roots, pins, ReadOnly subpaths, hidden
// paths.
func bwrapArgs(spec Spec, opts bwrapOptions, argv []string) []string {
	stat, resolve := opts.Stat, opts.Resolve
	if stat == nil {
		stat = osStat
		if resolve == nil {
			resolve = osResolve
		}
	}
	if resolve == nil {
		resolve = func(p string) string { return p }
	}
	args := []string{
		"--new-session",
		"--die-with-parent",
		"--unshare-pid",
		"--unshare-ipc",
	}
	if !spec.Network {
		args = append(args, "--unshare-net")
	}
	args = append(args,
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
	)
	writable := spec.WritableRoots
	if spec.Mode == config.SandboxReadOnly {
		writable = nil
	}
	for _, r := range writable {
		if ok, _ := stat(r); ok && resolve(r) == r {
			args = append(args, "--bind", r, r)
		}
	}
	if len(writable) > 0 {
		for _, p := range opts.Pins {
			if ok, dir := stat(p); ok && dir && resolve(p) == p {
				args = append(args, "--bind", p, p)
			}
		}
		for _, p := range spec.ReadOnly {
			if ok, _ := stat(p); ok {
				p = resolve(p)
				args = append(args, "--ro-bind", p, p)
			}
		}
	}
	// Two names of one file (/var/run/docker.sock and /run/docker.sock)
	// resolve to one target, mounted once. A path inside a directory already
	// hidden is skipped: the empty read-only tmpfs hides it, and bwrap could
	// not create its mount target there.
	hidden := map[string]bool{}
	var hiddenDirs []string
	hide := func(p string) {
		ok, dir := stat(p)
		if !ok {
			return
		}
		p = resolve(p)
		if hidden[p] {
			return
		}
		for _, d := range hiddenDirs {
			if strings.HasPrefix(p, strings.TrimSuffix(d, "/")+"/") {
				return
			}
		}
		hidden[p] = true
		if dir {
			hiddenDirs = append(hiddenDirs, p)
			args = append(args, "--tmpfs", p, "--remount-ro", p)
		} else {
			args = append(args, "--ro-bind", "/dev/null", p)
		}
	}
	for _, p := range spec.DenyRead {
		hide(p)
	}
	for _, p := range opts.Hide {
		hide(p)
	}
	if cwd := spec.cwdOrPrimary(); cwd != "" {
		args = append(args, "--chdir", cwd)
	}
	args = append(args, "--")
	return append(args, argv...)
}

// linuxHiddenPaths lists local command-execution endpoints that a sandboxed
// command must not reach through pathname unix sockets: the session bus and
// systemd user manager (systemd-run), container engines, terminal
// multiplexers, X11, editor servers and the agy-x daemon. Without network
// access the whole per-user runtime directory is hidden.
func linuxHiddenPaths(uid int, network bool, runtimeDir string, agyx []string) []string {
	u := strconv.Itoa(uid)
	run := "/run/user/" + u
	if runtimeDir != "" && path.IsAbs(runtimeDir) {
		run = path.Clean(runtimeDir)
	}
	out := []string{
		"/var/run/docker.sock", "/run/docker.sock",
		"/run/podman/podman.sock", "/run/containerd/containerd.sock",
		"/tmp/tmux-" + u, "/tmp/.X11-unix", "/tmp/emacs" + u,
		"/run/screen", "/var/run/screen",
		"/run/dbus/system_bus_socket",
	}
	if network {
		out = append(out,
			path.Join(run, "bus"),
			path.Join(run, "systemd"),
			path.Join(run, "docker.sock"),
			path.Join(run, "podman"),
			path.Join(run, "emacs"),
		)
	} else {
		out = append(out, run)
	}
	if tmux := os.Getenv("TMUX_TMPDIR"); tmux != "" && path.IsAbs(tmux) {
		out = append(out, path.Join(tmux, "tmux-"+u))
	}
	out = append(out, agyx...)
	sort.Strings(out)
	return out
}
