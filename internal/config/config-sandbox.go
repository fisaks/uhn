package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

type NetworkMode string

const (
	NetworkNone        NetworkMode = "none"
	NetworkLoopback    NetworkMode = "lo"
	NetworkDebugAttach NetworkMode = "debug-attach"
	NetworkFull        NetworkMode = "full"
)

type Limits struct {
	MemoryBytes int64 `json:"memoryBytes"`
	MaxPids     int64 `json:"maxPids"`
}

type SandboxConfig struct {
	Command   string   `json:"command"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd,omitempty"`
	Env       []string `json:"env,omitempty"`
	Limits    *Limits  `json:"limits,omitempty"`
	// CgroupName selects the cgroup /sys/fs/cgroup/uhn-runtime-<name>, one per runtime
	// (e.g. "master", "edge1") so runtimes do not share limits and each can be killed on its own.
	CgroupName  string      `json:"cgroupName"`
	Network     NetworkMode `json:"network,omitempty"`
	DebugListen string      `json:"debugListen,omitempty"`
}

func LoadSandboxConfig(path string) (*SandboxConfig, error) {
	var raw []byte
	var err error

	switch path {
	case "-":
		raw, err = readConfigFromStdin()
	default:
		raw, err = os.ReadFile(path)
	}

	if err != nil {
		return nil, err
	}

	var cfg SandboxConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}

	if cfg.Command == "" {
		return nil, errors.New("command is required")
	}
	if !cgroupNameRe.MatchString(cfg.CgroupName) {
		return nil, errors.New("cgroupName is required and must match " + cgroupNameRe.String())
	}

	return &cfg, nil
}

// SandboxUser is the fixed unprivileged account the sandbox runs as. It is deliberately not
// configurable: it must differ from the supervisor's own uid so a hostile rule cannot read the
// supervisor's /proc entries, signal it or walk out through /proc/<pid>/root.
const SandboxUser = "uhn-sandbox"

var cgroupNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// CgroupDir returns the cgroup directory of a runtime. name must already be validated.
func CgroupDir(name string) string {
	return "/sys/fs/cgroup/uhn-runtime-" + name
}

// KillCgroup SIGKILLs every process in the runtime's cgroup. The sandbox runs as another
// uid than its supervisor, so kill(2) by pid is denied; setup chowns cgroup.kill to the
// supervisor's uid instead. A missing cgroup is not an error.
func KillCgroup(name string) error {
	if !cgroupNameRe.MatchString(name) {
		return errors.New("invalid cgroup name")
	}
	err := os.WriteFile(filepath.Join(CgroupDir(name), "cgroup.kill"), []byte("1"), 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func readConfigFromStdin() ([]byte, error) {
	var buf bytes.Buffer
	tee := io.TeeReader(os.Stdin, &buf)

	dec := json.NewDecoder(tee)
	var tmp any
	if err := dec.Decode(&tmp); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func PersistSandboxConfig(cfg *SandboxConfig) (string, error) {

	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}

	workspace := os.Getenv("UHN_WORKSPACE_PATH")
	if workspace == "" {
		return "", errors.New("Environment variable UHN_WORKSPACE_PATH is not set")
	}

	dir := filepath.Join(workspace, "sandbox", "current")
	// The sandbox runs as a different uid (SandboxUser) and reads this file after dropping
	// privileges, so dir and file must be world-readable. The config holds no secrets.
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return "", err
	}

	configPath := filepath.Join(dir, "uhn-sandbox.json")
	if err := os.WriteFile(configPath, raw, 0644); err != nil {
		return "", err
	}
	// WriteFile keeps the mode of an already existing file.
	if err := os.Chmod(configPath, 0644); err != nil {
		return "", err
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return "", err
	}

	return configPath, nil
}

var baseEnv = []string{
	"PATH=/usr/bin:/bin",
	"HOME=/tmp",
	"LANG=C.UTF-8",
}

func BaseSandboxEnv(passthrough bool) []string {
	env := append([]string(nil), baseEnv...)

	if passthrough {
		// Allowlisted passthrough vars from host
		allow := []string{
			"UHN_SANDBOX_PATH",
			"UHN_WORKSPACE_PATH",
			"UHN_RUNTIME_PATH",
			"UHN_NODE_PATH",
		}

		for _, key := range allow {
			if val, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+val)
			}
		}
	}

	return env
}
