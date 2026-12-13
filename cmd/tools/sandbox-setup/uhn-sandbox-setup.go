package main

import (
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fisaks/uhn/internal/config"
	"github.com/fisaks/uhn/internal/util"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	sandboxBaseRootDir = "/tmp/uhn-sandbox"
)

// unshare(CLONE_NEWNS) and unshare(CLONE_NEWNET) only change the namespaces of the calling
// OS thread. Without pinning, the Go scheduler can move the main goroutine to another
// thread that is still in the host namespaces: mounts then leak into the host mount
// namespace, and the final exec can run on a thread that sees the host mounts instead of
// the sandbox ones (no /uhn-workspace/sandbox/current). init() runs on the main thread,
// so pinning here keeps the whole setup sequence plus the exec on one thread.
func init() {
	runtime.LockOSThread()
}

/**
* UHN sandbox guarantees:
* - No host filesystem writes
* - Configurable host network access
* - No privilege escalation
* - Bounded memory and processes
* - Runtime sees only explicitly mounted paths
* - Host paths never visible inside sandbox
 */
func main() {
	if os.Geteuid() != 0 {
		util.Fatal("uhn-sandbox-setup", "must run as root")
	}

	configPath := util.ParseSandboxConfigArgs(os.Args)

	cfg, err := config.LoadSandboxConfig(configPath)
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "Failed to load sandbox config: %v", err)
	}

	setupCgroup(config.CgroupDir(cfg.CgroupName), cfg.Limits)

	uid, gid := checkSandboxUser()

	pidCh := make(chan int, 1)
	if cfg.Network == config.NetworkDebugAttach {

		hostNS := getHostNetworkNamespace()
		go startDebugForwarderHostNS(hostNS, pidCh, cfg.DebugListen)
	}

	sandboxRoot := createSandboxRootDir()

	initSandboxRoot(sandboxRoot)

	paths := loadHostSandboxPaths()

	mountSandboxFilesystem(sandboxRoot, paths)

	enterSandboxRoot(sandboxRoot)

	hardenSandbox(cfg)

	startSandbox(configPath, paths.Workspace, cfg, pidCh, uid, gid)

}

func startSandbox(
	cfgPath string,
	workspacePath string,
	cfg *config.SandboxConfig,
	pidCh chan<- int,
	uid, gid int,
) {
	execPath := "/usr/lib/uhn/uhn-sandboxd"
	env := util.MergeEnv(config.BaseSandboxEnv(false), cfg.Env)

	if !strings.HasPrefix(cfgPath, workspacePath) {
		util.Fatal("uhn-sandbox-setup",
			"configPath must be inside UHN_WORKSPACE_PATH: %s (workspacePath=%s)",
			cfgPath,
			workspacePath,
		)
	}

	sandboxConfigPath := strings.TrimPrefix(cfgPath, workspacePath)
	if !strings.HasPrefix(sandboxConfigPath, "/") {
		sandboxConfigPath = "/" + sandboxConfigPath
	}

	args := []string{
		"uhn-sandboxd",
		"run",
		"--config", "/uhn-workspace" + sandboxConfigPath,
	}

	if cfg.Network != config.NetworkDebugAttach {
		// we don't need the privileged setup process anymore so drop privileges and
		// swap the setup process with sandboxd binary (same PID, new image).
		dropPrivileges(uid, gid)
		if err := syscall.Exec(
			execPath,
			args,
			env,
		); err != nil {
			util.Fatal("uhn-sandbox-setup", "exec sandbox failed %v", err)
		}
		return
	}
	// start sandboxd as child process under current privileged setup process
	// and keep the setup process alive to forward debug connections from host to sandbox
	cmd := exec.Command(execPath, args[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: uint32(uid),
			Gid: uint32(gid),
			// Explicitly drop supplementary groups
			Groups: []uint32{},
		},
		Setpgid: true,
	}
	if err := util.AttachAndStartProcessIO(cmd); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to start sandboxd: %v", err)
	}

	sandboxPid := cmd.Process.Pid

	// start debug forwarder (host netns!)
	select {
	case pidCh <- sandboxPid:
	case <-time.After(2 * time.Second):
		util.Fatal("uhn-sandbox-setup", "debug forwarder did not accept sandbox PID")
	}

	// wait until sandbox exits
	if err := cmd.Wait(); err != nil {
		util.Info("uhn-sandbox-setup", "sandboxd exited: %v", err)
	}
}

func getHostNetworkNamespace() netns.NsHandle {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hostNS, err := netns.Get()
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to get host netns: %v", err)
	}
	return hostNS // we do not close; process lifetime owns it and will be cleaned up on exit by os
}

func startDebugForwarderHostNS(
	hostNS netns.NsHandle,
	pidCh <-chan int,
	debugListen string,
) {

	// Switch to host netns once
	func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := netns.Set(hostNS); err != nil {
			util.Fatal("uhn-sandbox-setup", "failed to switch to host netns: %v", err)
		}
	}()

	listenAddr, _, port, err := util.SplitHostAndPort(debugListen, "0.0.0.0:9250")
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "invalid debug listen address %q: %v", debugListen, err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "debug forwarder listen failed: %v", err)
	}
	defer ln.Close()

	sandboxPid := <-pidCh

	for {
		util.Info("uhn-sandbox-setup", "Waiting on debug connection %s", debugListen)
		conn, err := ln.Accept()
		if err != nil {
			util.Error("uhn-sandbox-setup", "Error in debug Accept %v", err)
			return
		}
		util.Info("uhn-sandbox-setup", "Accepted debug connection from %s", conn.RemoteAddr().String())
		go handleDebugConn(conn, hostNS, sandboxPid, port)
	}
}
func handleDebugConn(
	hostConn net.Conn,
	hostNS netns.NsHandle,
	sandboxPid int,
	port int,
) {
	defer hostConn.Close()

	sandboxNS, err := netns.GetFromPid(sandboxPid)
	if err != nil {
		util.Error("uhn-sandbox-setup", "Get sandbox netns failed: %v", err)
		return
	}
	defer sandboxNS.Close()

	sandboxConn, err := func() (net.Conn, error) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := netns.Set(sandboxNS); err != nil {
			util.Error("uhn-sandbox-setup", "Switch to sandbox netns failed: %v", err)
			return nil, err
		}

		util.Info("uhn-sandbox-setup", "Dialing sandbox debug port %d", port)
		dialer := net.Dialer{Timeout: 5 * time.Second}
		conn, err := dialer.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))

		// Always attempt to restore host netns
		if restoreErr := netns.Set(hostNS); restoreErr != nil {
			util.Error("uhn-sandbox-setup", "Failed to restore host netns: %v", restoreErr)
		}
		return conn, err
	}()

	if err != nil {
		util.Error("uhn-sandbox-setup", "Dial sandbox debug port failed: %v", err)
		return
	}
	defer sandboxConn.Close()

	// Normal bidirectional copy (no locked thread) full-duplex streaming
	go func() {
		// Forward from host to sandbox until EOF
		_, _ = io.Copy(sandboxConn, hostConn)
		// if sandboxConn is of type *net.TCPConn we need to close the write side
		// to signal EOF to the sandbox process
		if c, ok := sandboxConn.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
	}()
	// Forward from sandbox to host until EOF
	_, _ = io.Copy(hostConn, sandboxConn)
}

func writeCgroupFile(dir, name, value string) {
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value), 0644); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to write "+path+" %v", err)
	}
}

func hardenSandbox(cfg *config.SandboxConfig) {
	switch cfg.Network {
	case config.NetworkNone:
		unshareNet()
	case config.NetworkLoopback:
		unshareNet()
		bringUpLoopback()
	case config.NetworkDebugAttach:
		unshareNet()
		bringUpLoopback()
		//setup stays alive to forward debug connections from host port to sandbox
	case config.NetworkFull:
		// do NOT unshare net we can access the whole world
	default:
		util.Fatal("uhn-sandbox-setup", "invalid network mode: %q", cfg.Network)
	}

	// prevent privilege escalation
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		util.Fatal("uhn-sandbox-setup", "prctl no_new_privs failed %v", err)
	}

}

func unshareNet() {
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		util.Fatal("uhn-sandbox-setup", "unshare net namespace failed %v", err)
	}
}

func bringUpLoopback() {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to find loopback interface: %v", err)
	}

	// Idempotent: safe to call even if already up
	if err := netlink.LinkSetUp(lo); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to bring loopback up: %v", err)
	}
}

// Logs what the sandbox root contains right before chroot, so a later "config not found"
// in sandboxd can be compared with what setup actually built.
//
// TEMPORARY: debugging aid for the intermittent "no sandbox/current after container
// restart" failure (see todo-sandbox-mount-root-cause-plan). Remove this function and
// its call in enterSandboxRoot once the root cause is found and fixed.
func logSandboxRootState(root string) {
	if fi, err := os.Lstat(root + "/usr/lib/uhn"); err != nil {
		util.Info("uhn-sandbox-setup", "root state: lstat %s/usr/lib/uhn: %v", root, err)
	} else if fi.Mode()&os.ModeSymlink != 0 {
		target, _ := os.Readlink(root + "/usr/lib/uhn")
		util.Info("uhn-sandbox-setup", "root state: %s/usr/lib/uhn is a SYMLINK -> %s", root, target)
	}
	for _, d := range []string{root, root + "/usr/lib/uhn", root + "/uhn-workspace", root + "/uhn-workspace/sandbox/current"} {
		entries, err := os.ReadDir(d)
		if err != nil {
			util.Info("uhn-sandbox-setup", "root state: cannot list %s: %v", d, err)
			continue
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		util.Info("uhn-sandbox-setup", "root state: %s contains %v", d, names)
	}
}

func enterSandboxRoot(root string) {
	logSandboxRootState(root)
	if err := syscall.Chroot(root); err != nil {
		util.Fatal("uhn-sandbox-setup", "chroot failed %v", err)
	}

	if err := os.Chdir("/"); err != nil {
		util.Fatal("uhn-sandbox-setup", "chdir failed %v", err)
	}
}

func mountSandboxFilesystem(root string, paths SandboxHostPaths) {

	// system mounts (before host-provided, so overlays work)
	bind("/bin", root+"/bin", true)
	bind("/lib", root+"/lib", true)
	bindIfExists("/lib64", root+"/lib64", true)
	bind("/usr/bin", root+"/usr/bin", true)
	bind("/usr/lib", root+"/usr/lib", true)

	// The tools mount below needs a real directory as target. A symlink here (e.g. to a
	// build dir) makes the mount land outside the root, and the exec of sandboxd then fails
	// with a misleading "no such file or directory".
	if fi, err := os.Lstat(root + "/usr/lib/uhn"); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		util.Fatal("uhn-sandbox-setup",
			"/usr/lib/uhn is a symlink; it must be a real directory holding the sandbox tools (copy them instead of linking)")
	}

	// host-provided mounts (overlay on top of system mounts)
	bind(paths.Runtime, root+"/uhn-runtime", true)
	bind(paths.Node, root+"/uhn-node", true)
	bind(paths.Workspace+"/sandbox/current", root+"/uhn-workspace/sandbox/current", true)
	bind(paths.Workspace+"/blueprint/active", root+"/uhn-workspace/blueprint/active", true)
	bind(paths.Sandbox, root+"/usr/lib/uhn", true)

	// Pre-built blueprint dependencies (Docker only — dev resolves via monorepo)
	blueprintDeps := "/uhn-blueprint-deps/node_modules"
	if _, err := os.Stat(blueprintDeps); err == nil {
		os.MkdirAll(root+"/uhn-workspace/blueprint/node_modules", 0755)
		bind(blueprintDeps, root+"/uhn-workspace/blueprint/node_modules", true)
	}

	// tmpfs
	if err := syscall.Mount("tmpfs", root+"/tmp", "tmpfs", 0, "size=128M"); err != nil {
		util.Fatal("uhn-sandbox-setup", "mount tmpfs failed %v", err)
	}

	// proc
	if err := syscall.Mount(
		"proc",
		root+"/proc",
		"proc",
		syscall.MS_NOSUID|syscall.MS_NOEXEC|syscall.MS_NODEV,
		"",
	); err != nil {
		util.Fatal("uhn-sandbox-setup", "mount proc failed %v", err)
	}

	setupDev(root)
}

type SandboxHostPaths struct {
	Runtime   string // host path mounted as /uhn-runtime
	Workspace string // host path mounted as /uhn-workspace
	Node      string // host node binary / libs
	Sandbox   string // host sandbox root
}

func loadHostSandboxPaths() SandboxHostPaths {
	paths := SandboxHostPaths{
		Runtime:   os.Getenv("UHN_RUNTIME_PATH"),
		Workspace: os.Getenv("UHN_WORKSPACE_PATH"),
		Node:      os.Getenv("UHN_NODE_PATH"),
		Sandbox:   os.Getenv("UHN_SANDBOX_PATH"),
	}

	for k, v := range map[string]string{
		"UHN_RUNTIME_PATH":   paths.Runtime,
		"UHN_WORKSPACE_PATH": paths.Workspace,
		"UHN_NODE_PATH":      paths.Node,
		"UHN_SANDBOX_PATH":   paths.Sandbox,
	} {
		if v == "" {
			util.Fatal("uhn-sandbox-setup", "%s is required", k)
		}
	}

	return paths
}

// checkSandboxUser resolves the fixed sandbox account. The binary is setuid root, so
// os.Getuid() is the calling supervisor: the sandbox must never run as root or as the caller.
func checkSandboxUser() (int, int) {
	name := config.SandboxUser
	u, err := user.Lookup(name)
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "sandbox user %q not found (create it: sudo adduser --system --no-create-home --group %s): %v", name, name, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "invalid uid %q for user %s: %v", u.Uid, name, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		util.Fatal("uhn-sandbox-setup", "invalid gid %q for user %s: %v", u.Gid, name, err)
	}
	if uid == 0 || gid == 0 {
		util.Fatal("uhn-sandbox-setup", "sandbox user %s must not be root", name)
	}
	if uid == os.Getuid() {
		util.Fatal("uhn-sandbox-setup", "sandbox user %s has the same uid as the caller (%d)", name, uid)
	}
	return uid, gid
}

func setupCgroup(dir string, limits *config.Limits) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to create cgroup directory %v", err)
	}

	if limits != nil && limits.MemoryBytes > 0 {
		writeCgroupFile(dir, "memory.max", strconv.FormatInt(limits.MemoryBytes, 10))
	}

	if limits != nil && limits.MaxPids > 0 {
		writeCgroupFile(dir, "pids.max", strconv.FormatInt(limits.MaxPids, 10))
	}

	// Setup is a setuid-root binary, so the real uid is the supervisor's. Once the sandbox
	// runs as another uid the supervisor cannot kill(2) it; let it write cgroup.kill instead.
	if err := os.Chown(filepath.Join(dir, "cgroup.kill"), os.Getuid(), -1); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to chown cgroup.kill %v", err)
	}

	writeCgroupFile(dir, "cgroup.procs", strconv.Itoa(os.Getpid()))
}

func dropPrivileges(uid, gid int) {

	if err := syscall.Setgroups([]int{}); err != nil {
		util.Fatal("uhn-sandbox-setup", "setgroups failed %v", err)
	}

	if err := syscall.Setgid(gid); err != nil {
		util.Fatal("uhn-sandbox-setup", "setgid failed %v", err)
	}

	if err := syscall.Setuid(uid); err != nil {
		util.Fatal("uhn-sandbox-setup", "setuid failed %v", err)
	}

}

func bindIfExists(src, dst string, readonly bool) {
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return
	}
	bind(src, dst, readonly)
}

func bind(src, dst string, readonly bool) {
	flags := uintptr(syscall.MS_BIND | syscall.MS_REC)
	if err := syscall.Mount(src, dst, "", flags, ""); err != nil {
		util.Fatal("uhn-sandbox-setup", "bind mount %s -> %s failed %v", src, dst, err)
	}

	if readonly {
		if err := syscall.Mount("", dst, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			util.Fatal("uhn-sandbox-setup", "remount ro %s failed %v", dst, err)
		}
	}
}

func setupDev(root string) {
	if err := syscall.Mount("tmpfs", root+"/dev", "tmpfs",
		syscall.MS_NOSUID|syscall.MS_NOEXEC,
		"mode=755,size=4M"); err != nil {
		util.Fatal("uhn-sandbox-setup", "mount /dev tmpfs failed %v", err)
	}

	nodes := []struct {
		name         string
		major, minor uint32
	}{
		{"null", 1, 3},
		{"zero", 1, 5},
		{"random", 1, 8},
		{"urandom", 1, 9},
	}

	for _, n := range nodes {
		path := filepath.Join(root, "dev", n.name)
		if err := unix.Mknod(
			path,
			unix.S_IFCHR|0666,
			int(unix.Mkdev(n.major, n.minor)),
		); err != nil && err != unix.EEXIST {
			util.Fatal("uhn-sandbox-setup", "mknod %s failed %v", path, err)
		}
	}

	if err := syscall.Mount("", root+"/dev", "",
		syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NOEXEC,
		""); err != nil {
		util.Fatal("uhn-sandbox-setup", "remount /dev readonly failed %v", err)
	}

}

func initSandboxRoot(root string) {

	// --- mount namespace ---
	if err := syscall.Unshare(syscall.CLONE_NEWNS); err != nil {
		util.Fatal("uhn-sandbox-setup", "unshare mount namespace failed %v", err)
	}

	// make mounts private
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to make mounts private %v", err)
	}

	dirs := []string{
		root + "/uhn-runtime",
		root + "/uhn-workspace/sandbox/current",
		root + "/uhn-workspace/blueprint/active",
		root + "/uhn-node",
		root + "/tmp",
		root + "/bin",
		root + "/lib",
		root + "/usr/bin",
		root + "/usr/lib",
		root + "/usr/lib/uhn",
		root + "/proc",
		root + "/dev",
	}

	// /lib64 only exists on glibc-based systems (Debian/Ubuntu), not Alpine
	if _, err := os.Stat("/lib64"); err == nil {
		dirs = append(dirs, root+"/lib64")
	}

	for _, d := range dirs {
		if err := os.MkdirAll(d, 0755); err != nil {
			util.Fatal("uhn-sandbox-setup", "mkdir %s failed %v", d, err)
		}
	}
}

// Removes the directory skeletons left by earlier setup processes (one per start, never
// cleaned up otherwise). Only empty directories are removed (os.Remove, never RemoveAll),
// so anything still mounted or non-empty is left alone.
func removeStaleSandboxRoots() {
	entries, err := os.ReadDir(sandboxBaseRootDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		if err := syscall.Kill(pid, 0); err == nil || err == syscall.EPERM {
			continue // process still alive, root in use
		}
		root := filepath.Join(sandboxBaseRootDir, e.Name())
		var dirs []string
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				dirs = append(dirs, path)
			}
			return nil
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			os.Remove(dirs[i])
		}
	}
}

func createSandboxRootDir() string {
	removeStaleSandboxRoots()
	id := strconv.Itoa(os.Getpid())
	root := filepath.Join(sandboxBaseRootDir, id)

	if err := os.MkdirAll(root, 0755); err != nil {
		util.Fatal("uhn-sandbox-setup", "failed to create sandbox root %s: %v", root, err)
	}

	return root
}
