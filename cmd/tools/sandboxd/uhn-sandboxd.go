package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fisaks/uhn/internal/config"
	"github.com/fisaks/uhn/internal/util"
	"golang.org/x/sys/unix"
)

func main() {
	if os.Geteuid() == 0 {
		util.Fatal("uhn-sandboxd", "Must not run as root")
	}

	configPath := util.ParseSandboxConfigArgs(os.Args)
	cfg, err := config.LoadSandboxConfig(configPath)
	if err != nil {
		logConfigLoadDiagnostics(configPath)
		util.Fatal("uhn-sandboxd", "Failed to load sandbox config: %v", err)
	}

	if err := supervise(cfg); err != nil {
		util.Fatal("uhn-sandboxd", "sandbox supervise failed: %v", err)
	}
}

// The config file is bind-mounted into the sandbox root by uhn-sandbox-setup. When it
// is missing we log what the sandbox actually sees, since the host side cannot show it.
//
// TEMPORARY: debugging aid for the intermittent "no sandbox/current after container
// restart" failure (see todo-sandbox-mount-root-cause-plan). Remove, or trim back to a
// short listing, once the root cause is found and fixed.
func logConfigLoadDiagnostics(configPath string) {
	dir := filepath.Dir(configPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		util.Error("uhn-sandboxd", "diagnostics: cannot list %s: %v", dir, err)
	} else {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		util.Error("uhn-sandboxd", "diagnostics: %s contains %v", dir, names)
	}

	if root, err := os.Readlink("/proc/self/root"); err != nil {
		util.Error("uhn-sandboxd", "diagnostics: cannot readlink /proc/self/root: %v", err)
	} else {
		util.Error("uhn-sandboxd", "diagnostics: root=%s pid=%d", root, os.Getpid())
	}
	for _, d := range []string{"/", "/uhn-workspace"} {
		if entries, err := os.ReadDir(d); err != nil {
			util.Error("uhn-sandboxd", "diagnostics: cannot list %s: %v", d, err)
		} else {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			util.Error("uhn-sandboxd", "diagnostics: %s contains %v", d, names)
		}
	}
	if st, err := os.Stat(configPath); err != nil {
		util.Error("uhn-sandboxd", "diagnostics: stat %s: %v", configPath, err)
	} else {
		util.Error("uhn-sandboxd", "diagnostics: stat %s: size=%d mode=%v", configPath, st.Size(), st.Mode())
	}

	mountInfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		util.Error("uhn-sandboxd", "diagnostics: cannot read mountinfo: %v", err)
		return
	}
	for _, line := range strings.Split(string(mountInfo), "\n") {
		if line != "" {
			util.Error("uhn-sandboxd", "diagnostics: mount %s", line)
		}
	}
}

func supervise(cfg *config.SandboxConfig) error {

	if err := setupSupervisor(); err != nil {
		return err
	}

	cmd := exec.Command(cfg.Command, cfg.Args...)

	// New process group so we can kill the entire tree
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	cmd.Env = util.MergeEnv(config.BaseSandboxEnv(false), cfg.Env)
	cmd.Dir = cfg.Cwd
	if err := util.AttachAndStartProcessIO(cmd); err != nil {
		return err
	}

	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		return err
	}

	// Signal handling
	var signaled atomic.Bool
	sigCh := forwardSignals(pgid, &signaled)
	defer signal.Stop(sigCh)

	// Wait for child
	err = cmd.Wait()

	// Ensure cleanup
	killProcessGroup(pgid)

	// If we received SIGTERM (intentional stop), exit cleanly
	if signaled.Load() {
		util.Info("uhn-sandboxd", "sandbox stopped by SIGTERM, shutting down")
		return nil
	}

	return err
}

func forwardSignals(pgid int, signaled *atomic.Bool) chan os.Signal {

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)

	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGTERM {
				signaled.Store(true)
			}
			killProcessGroup(pgid)
		}
	}()

	return sigCh
}

func setupSupervisor() error {
	// Kill child if sandboxd dies
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0); err != nil {
		return fmt.Errorf("prctl PDEATHSIG failed: %w", err)
	}

	// Become subreaper (collect grandchildren)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl SUBREAPER failed: %w", err)
	}

	return nil
}

func killProcessGroup(pgid int) {
	// Negative PGID kills the whole group and is safe if already killed
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	// Give it a moment
	time.Sleep(1 * time.Second)

	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}
