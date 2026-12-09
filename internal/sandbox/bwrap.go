package sandbox

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"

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
}

// bwrapArgs builds the bubblewrap argument list (without the bwrap path)
// for argv under spec. Later mounts shadow earlier ones, so the order is:
// read-only root, devices, writable roots, pins, ReadOnly subpaths, hidden
// paths.
func bwrapArgs(spec Spec, opts bwrapOptions, argv []string) []string {
	stat := opts.Stat
	if stat == nil {
		stat = osStat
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
		if ok, _ := stat(r); ok {
			args = append(args, "--bind", r, r)
		}
	}
	if len(writable) > 0 {
		for _, p := range opts.Pins {
			if ok, dir := stat(p); ok && dir {
				args = append(args, "--bind", p, p)
			}
		}
		for _, p := range spec.ReadOnly {
			if ok, _ := stat(p); ok {
				args = append(args, "--ro-bind", p, p)
			}
		}
	}
	hidden := map[string]bool{}
	hide := func(p string) {
		if hidden[p] {
			return
		}
		ok, dir := stat(p)
		if !ok {
			return
		}
		hidden[p] = true
		if dir {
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
	if runtimeDir != "" && filepath.IsAbs(runtimeDir) {
		run = filepath.Clean(runtimeDir)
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
			filepath.Join(run, "bus"),
			filepath.Join(run, "systemd"),
			filepath.Join(run, "docker.sock"),
			filepath.Join(run, "podman"),
			filepath.Join(run, "emacs"),
		)
	} else {
		out = append(out, run)
	}
	if tmux := os.Getenv("TMUX_TMPDIR"); tmux != "" && filepath.IsAbs(tmux) {
		out = append(out, filepath.Join(tmux, "tmux-"+u))
	}
	out = append(out, agyx...)
	sort.Strings(out)
	return out
}
