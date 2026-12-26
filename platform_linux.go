package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	defaultConfigDir = "/etc/vitastor-backup-agent"
	defaultStateDir  = "/var/lib/vitastor-backup-agent"
	agentCommand     = "sudo vita-agent"
	separatorName    = "dấu cách"
	platformUsage    = ""
	unit             = "vitastor-backup-agent.service"
	logCommand       = "journalctl -u " + unit
	systemName       = "linux"
	readAccess       = "/etc/systemd/system/" + unit + ".d/read-folders.conf"
)

var (
	platformCommands map[string]func(*setup) error
	platformActions  map[string]func(*backend) error
	appCommands      = map[string]func([]string) error{"ui": showUI}
)

// The service keeps its own account. The capability lets it read, never write, files of other users;
// open_by_handle_at is the one call that could use it to leave the folders the agent walks.
const readAccessUnit = `[Service]
AmbientCapabilities=CAP_DAC_READ_SEARCH
CapabilityBoundingSet=CAP_DAC_READ_SEARCH
SystemCallFilter=~open_by_handle_at
SystemCallErrorNumber=EPERM
`

func usualRoots() []string { return []string{"/etc", "/home", "/opt", "/root", "/srv", "/var/www"} }

func splitNames(line string) []string { return strings.Fields(line) }

// wire and native convert between a path of this system and the one the protocol uses.
func wire(name string) string { return name }

func native(name string) string { return name }

func checkLocal(name string) error {
	if !filepath.IsAbs(name) {
		return fmt.Errorf("%s phải bắt đầu bằng dấu /", name)
	}
	return nil
}

func serve(s *service) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGUSR1)
	go func() {
		for range asked {
			s.poke()
		}
	}()
	return s.serve(ctx)
}

func startedFromDesktop() bool { return false }

func topFolders() []folder { return nil }

func holdWindow() {}

// protect gives a new file to whoever owns its directory, so root can enroll on behalf of the service
// account.
func protect(file *os.File, folder string, mode os.FileMode) error {
	info, err := os.Stat(folder)
	if err != nil {
		return err
	}
	owner := info.Sys().(*syscall.Stat_t)
	uid := owner.Uid
	if mode&0o040 != 0 {
		uid = 0
	}
	if os.Geteuid() == 0 {
		if err := file.Chown(int(uid), int(owner.Gid)); err != nil {
			return err
		}
	}
	return file.Chmod(mode)
}

func closeToOthers(folder string) error { return os.Chmod(folder, 0o700) }

func freeSpace(folder string) (uint64, error) {
	var disk unix.Statfs_t
	err := unix.Statfs(folder, &disk)
	return disk.Bavail * uint64(disk.Bsize), err
}

func setOwner(root *os.Root, name string, m metadata) error {
	return root.Lchown(name, int(m.UID), int(m.GID))
}

// setLinkTime dates the link itself, which os.Root would follow.
func setLinkTime(root *os.Root, name string, modified time.Time) error {
	folder, err := root.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer folder.Close()
	moment, err := unix.TimeToTimespec(modified)
	if err != nil {
		return err
	}
	return unix.UtimesNanoAt(int(folder.Fd()), filepath.Base(name), []unix.Timespec{moment, moment}, unix.AT_SYMLINK_NOFOLLOW)
}

func syncDirectory(folder string) error {
	dir, err := os.Open(folder)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func systemctl(args ...string) error {
	if output, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return nil
}

func nudge() error { return systemctl("kill", "--kill-who=main", "--signal=SIGUSR1", unit) }

func serviceState() string {
	output, _ := exec.Command("systemctl", "show", "--value", "--property=LoadState,ActiveState", unit).Output()
	state := strings.Fields(string(output))
	switch {
	case len(state) != 2 || state[0] != "loaded":
		return serviceMissing
	case state[1] == "active" || state[1] == "reloading":
		return serviceRunning
	}
	return serviceStopped
}

func activate() error {
	if err := os.MkdirAll(filepath.Dir(readAccess), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(readAccess, []byte(readAccessUnit), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--quiet", unit}, {"restart", unit}} {
		if err := systemctl(args...); err != nil {
			return err
		}
	}
	return nil
}

// asRoot runs the same command again through sudo when the user forgot it.
func asRoot() error {
	if os.Geteuid() == 0 {
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return errors.New("cần chạy lệnh này bằng root")
	}
	return syscall.Exec(sudo, append([]string{"sudo", program}, os.Args[1:]...), os.Environ())
}

func osName() string {
	data, _ := os.ReadFile("/etc/os-release")
	for _, line := range strings.Split(string(data), "\n") {
		if value, found := strings.CutPrefix(line, "PRETTY_NAME="); found {
			return strings.Trim(value, `"`)
		}
	}
	return "Linux"
}
