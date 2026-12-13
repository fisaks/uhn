package runtime

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/fisaks/uhn/internal/config"
	"github.com/fisaks/uhn/internal/logging"
	"github.com/fisaks/uhn/internal/messaging"
	"github.com/fisaks/uhn/internal/uhn"
)

var systemActions = map[string]bool{
	"stopRuntime":    true,
	"startRuntime":   true,
	"restartRuntime": true,
	"setLogLevel":    true,
	"setRunMode":     true,
	"setDebugPort":   true,
}

type systemConfig struct {
	LogLevel  string `json:"logLevel"`
	RunMode   string `json:"runMode"`
	DebugPort int    `json:"debugPort"`
	DebugHost string `json:"debugHost,omitempty"`
}

// SystemCommandHandler intercepts system commands from the cmd topic and
// delegates everything else (resync, device commands) to the delegate subscriber.
type SystemCommandHandler struct {
	supervisor    *RuntimeSupervisor
	broker        messaging.Broker
	delegate      uhn.EdgeSubscriber
	runMode       string
	debugPort     int
	debugHost     string
	workspacePath string

	// debug auto-off: debug mode opens inspector ports, so it ends after a time limit
	debugMu        sync.Mutex
	debugOffTimer  *time.Timer
	debugWarnTimer *time.Timer
}

const (
	defaultDebugMaxMinutes = 120
	debugWarnBeforeMinutes = 10
)

func NewSystemCommandHandler(resolvedConfig *config.ResolvedEdgeConfig, supervisor *RuntimeSupervisor, broker messaging.Broker, delegate uhn.EdgeSubscriber) *SystemCommandHandler {
	return &SystemCommandHandler{
		supervisor:    supervisor,
		broker:        broker,
		delegate:      delegate,
		runMode:       resolvedConfig.RuntimeMode,
		debugPort:     resolvedConfig.DebugPort,
		debugHost:     resolvedConfig.DebugHost,
		workspacePath: resolvedConfig.WorkspacePath,
	}
}

// OnDeviceCommand delegates to the delegate subscriber.
func (h *SystemCommandHandler) OnDeviceCommand(ctx context.Context, command uhn.IncomingDeviceCommand) error {
	return h.delegate.OnDeviceCommand(ctx, command)
}

// OnCommand handles system commands or delegates to the delegate subscriber.
func (h *SystemCommandHandler) OnCommand(ctx context.Context, command uhn.IncomingCommand) error {
	if systemActions[command.Action] {
		return h.handleSystemCommand(ctx, command)
	}
	return h.delegate.OnCommand(ctx, command)
}

func (h *SystemCommandHandler) handleSystemCommand(ctx context.Context, cmd uhn.IncomingCommand) error {
	switch cmd.Action {
	case "stopRuntime":
		logging.Info("System command: stopping runtime")
		h.supervisor.Stop(ctx)
	case "startRuntime":
		logging.Info("System command: starting runtime")
		h.supervisor.Start(ctx)
	case "restartRuntime":
		logging.Info("System command: restarting runtime")
		h.supervisor.Restart(ctx)
	case "setLogLevel":
		return h.handleSetLogLevel(ctx, cmd.Payload)
	case "setRunMode":
		return h.handleSetRunMode(ctx, cmd.Payload)
	case "setDebugPort":
		return h.handleSetDebugPort(ctx, cmd.Payload)
	}
	return nil
}

func (h *SystemCommandHandler) handleSetLogLevel(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		LogLevel string `json:"logLevel"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		logging.Warn("Invalid setLogLevel payload", "error", err)
		return err
	}
	level, ok := logging.ParseLevel(p.LogLevel)
	if !ok {
		logging.Warn("Unknown log level", "level", p.LogLevel)
		return nil
	}
	logging.SetLevel(level)
	logging.Info("Log level changed", "level", p.LogLevel)
	h.persistConfig()
	h.PublishConfig(ctx)
	return nil
}

func (h *SystemCommandHandler) handleSetRunMode(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		RuntimeMode string `json:"runtimeMode"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		logging.Warn("Invalid setRunMode payload", "error", err)
		return err
	}
	if p.RuntimeMode != "normal" && p.RuntimeMode != "debug" {
		logging.Warn("Unknown run mode", "mode", p.RuntimeMode)
		return nil
	}
	h.applyRunMode(ctx, p.RuntimeMode)
	return nil
}

// applyRunMode switches mode, restarts the runtime and starts or clears the debug time limit.
func (h *SystemCommandHandler) applyRunMode(ctx context.Context, mode string) {
	h.debugMu.Lock()
	if mode == h.runMode {
		h.debugMu.Unlock()
		return
	}
	h.runMode = mode
	h.updateDebugTimerLocked(ctx)
	h.debugMu.Unlock()

	h.supervisor.SetRuntimeMode(mode)
	logging.Info("Run mode changed, restarting runtime", "mode", mode)
	h.persistConfig()
	h.PublishConfig(ctx)
	h.supervisor.Restart(ctx)
}

// StartDebugAutoOff arms the time limit when the edge starts while persisted in debug mode.
func (h *SystemCommandHandler) StartDebugAutoOff(ctx context.Context) {
	h.debugMu.Lock()
	defer h.debugMu.Unlock()
	h.updateDebugTimerLocked(ctx)
}

// updateDebugTimerLocked must be called with debugMu held.
func (h *SystemCommandHandler) updateDebugTimerLocked(ctx context.Context) {
	if h.runMode != "debug" {
		h.stopDebugTimersLocked()
		return
	}
	if h.debugOffTimer != nil {
		return
	}
	maxMinutes := debugMaxMinutes()
	if maxMinutes <= 0 {
		return
	}
	logging.Warn("Debug mode is on (inspector port open), switching off automatically", "minutes", maxMinutes)
	if maxMinutes > debugWarnBeforeMinutes {
		h.debugWarnTimer = time.AfterFunc(time.Duration(maxMinutes-debugWarnBeforeMinutes)*time.Minute, func() {
			logging.Warn("Debug mode switches off soon", "minutes", debugWarnBeforeMinutes)
		})
	}
	h.debugOffTimer = time.AfterFunc(time.Duration(maxMinutes)*time.Minute, func() {
		logging.Warn("Debug mode time limit reached, switching to normal mode")
		h.applyRunMode(ctx, "normal")
	})
}

func (h *SystemCommandHandler) stopDebugTimersLocked() {
	if h.debugOffTimer != nil {
		h.debugOffTimer.Stop()
		h.debugOffTimer = nil
	}
	if h.debugWarnTimer != nil {
		h.debugWarnTimer.Stop()
		h.debugWarnTimer = nil
	}
}

// debugMaxMinutes reads UHN_DEBUG_MAX_MINUTES (default 120, 0 = never switch off).
func debugMaxMinutes() int {
	raw := os.Getenv("UHN_DEBUG_MAX_MINUTES")
	if raw == "" {
		return defaultDebugMaxMinutes
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defaultDebugMaxMinutes
	}
	return v
}

func (h *SystemCommandHandler) handleSetDebugPort(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		DebugPort int `json:"debugPort"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		logging.Warn("Invalid setDebugPort payload", "error", err)
		return err
	}
	if p.DebugPort < 9251 || p.DebugPort > 9299 {
		logging.Warn("Invalid debug port", "port", p.DebugPort)
		return nil
	}
	if p.DebugPort == h.debugPort {
		return nil
	}
	h.debugPort = p.DebugPort
	h.supervisor.SetDebugPort(p.DebugPort)
	logging.Info("Debug port changed", "port", p.DebugPort)
	h.persistConfig()
	h.PublishConfig(ctx)
	return nil
}

func (h *SystemCommandHandler) persistConfig() {
	if h.workspacePath == "" {
		return
	}
	if err := config.SavePersistedRuntimeConfig(h.workspacePath, logging.GetLevelName(), h.runMode, h.debugPort); err != nil {
		logging.Warn("Failed to persist runtime config", "error", err)
	}
}

// PublishConfig publishes the current system config as a retained message.
func (h *SystemCommandHandler) PublishConfig(ctx context.Context) {
	cfg := systemConfig{
		LogLevel:  logging.GetLevelName(),
		RunMode:   h.runMode,
		DebugPort: h.debugPort,
		DebugHost: h.debugHost,
	}
	if err := h.broker.PublishJSON(ctx, "system/config", messaging.AtLeastOnce, true, cfg); err != nil {
		logging.Error("Failed to publish system config", "error", err)
	}
}

// OnConnectPublish implements messaging.OnConnectPublisher to republish config on reconnect.
func (h *SystemCommandHandler) OnConnectPublish(ctx context.Context) (*messaging.ConnectMessage, error) {
	cfg := systemConfig{
		LogLevel:  logging.GetLevelName(),
		RunMode:   h.runMode,
		DebugPort: h.debugPort,
		DebugHost: h.debugHost,
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return &messaging.ConnectMessage{
		Topic:        "system/config",
		Qos:          messaging.AtLeastOnce,
		Retain:       true,
		PayloadBytes: data,
	}, nil
}
