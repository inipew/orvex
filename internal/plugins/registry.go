// Package plugins provides compile-time plugin registration, startup hydration
// from appstore, and serialized persist-plus-publish runtime indexing.
package plugins

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/runtime"
)

var (
	// ErrDuplicatePlugin indicates a plugin with the same name is already registered.
	ErrDuplicatePlugin = errors.New("plugins: duplicate plugin name")
	// ErrDuplicateCommand indicates a primary command or alias collides with an existing binding.
	ErrDuplicateCommand = errors.New("plugins: duplicate command or alias")
	// ErrPluginNotFound indicates the target plugin is not registered.
	ErrPluginNotFound = errors.New("plugins: plugin not found")
	// ErrCommandNotFound indicates no registered command or alias matches.
	ErrCommandNotFound = errors.New("plugins: command not found")
	// ErrPluginDisabled indicates the owning plugin is currently disabled.
	ErrPluginDisabled = errors.New("plugins: plugin is disabled")
	// ErrPluginProtected indicates a protected core/admin plugin cannot be disabled.
	ErrPluginProtected = errors.New("plugins: plugin is protected")
	// ErrRegistryHydrated indicates Register was called after startup hydration.
	ErrRegistryHydrated = errors.New("plugins: cannot register plugins after hydration")
	// ErrRegistryNotHydrated indicates execution or mutation was attempted before Hydrate succeeded.
	ErrRegistryNotHydrated = errors.New("plugins: registry is not hydrated")
)

// Store is the durable persistence contract required by Registry (implemented by appstore.SQLiteStore).
type Store interface {
	EnsurePluginDefaults(ctx context.Context, defaults map[string]bool, nowUnix int64) error
	ListPluginStates(ctx context.Context) (map[string]bool, error)
	ListAllPluginConfigs(ctx context.Context) (map[string]map[string]string, error)
	SetPluginEnabled(ctx context.Context, name string, enabled bool, nowUnix int64) error
	SetPluginConfig(ctx context.Context, pluginName, key, value string, nowUnix int64) error
}

// RegistryConfig configures a compile-time Registry and its authoritative
// middleware invocation pipeline.
type RegistryConfig struct {
	Store       Store
	PolicyStore runtime.PolicyStore
	AdminCache  *runtime.AdminCache
	Logger      *zap.Logger
}

// CommandDef defines a compile-time command binding owned by a plugin.
type CommandDef struct {
	Name        string
	Aliases     []string
	Description string
	Usage       string
	Hidden      bool
	Flags       []runtime.FlagSpec
	Policy      runtime.CommandPolicy
	Handler     runtime.HandlerFunc
}

// CommandMeta is an immutable metadata-only lookup result (no raw Handler is
// exposed outside Registry, ensuring all invocations pass through Middleware).
type CommandMeta struct {
	Name        string
	Aliases     []string
	Description string
	Usage       string
	Hidden      bool
	Flags       []runtime.FlagSpec
	Policy      runtime.CommandPolicy
}

// ResolvedCommand is an immutable metadata lookup result returned by LookupCommand.
type ResolvedCommand struct {
	PluginName string
	Enabled    bool
	Command    CommandMeta
	Config     map[string]string
}

// PluginDef defines a compile-time plugin and its commands.
type PluginDef struct {
	Name           string
	Description    string
	DefaultEnabled bool
	Protected      bool
	Commands       []CommandDef
}

// PluginSnapshot is an immutable snapshot of a registered plugin's runtime state.
type PluginSnapshot struct {
	Name        string
	Description string
	Enabled     bool
	Protected   bool
	Commands    []string
	Config      map[string]string
}

type pluginEntry struct {
	def     PluginDef
	enabled bool
	config  map[string]string
}

type commandBinding struct {
	pluginName string
	meta       CommandMeta
	wrapped    runtime.HandlerFunc
}

// Registry is the compile-time plugin index hydrated from appstore at startup.
// All command invocations execute through the single pre-composed middleware
// pipeline, and all persist-plus-publish mutations are serialized by mutationMu.
type Registry struct {
	store       Store
	policyStore runtime.PolicyStore
	adminCache  *runtime.AdminCache
	logger      *zap.Logger

	mutationMu sync.Mutex

	mu       sync.RWMutex
	hydrated bool
	revision uint64
	plugins  map[string]*pluginEntry
	commands map[string]commandBinding
}

// NewRegistry validates cfg and constructs a Registry backed by durable store.
// If cfg.PolicyStore is nil and cfg.Store implements runtime.PolicyStore, it
// is auto-wired; otherwise NewRegistry fails closed.
func NewRegistry(cfg RegistryConfig) (*Registry, error) {
	if cfg.Store == nil {
		return nil, errors.New("plugins: store must not be nil")
	}
	policyStore := cfg.PolicyStore
	if policyStore == nil {
		if ps, ok := cfg.Store.(runtime.PolicyStore); ok {
			policyStore = ps
		}
	}
	if policyStore == nil {
		return nil, errors.New("plugins: PolicyStore must not be nil (or Store must implement runtime.PolicyStore)")
	}
	return &Registry{
		store:       cfg.Store,
		policyStore: policyStore,
		adminCache:  cfg.AdminCache,
		logger:      cfg.Logger,
		plugins:     make(map[string]*pluginEntry),
		commands:    make(map[string]commandBinding),
	}, nil
}

// Register adds a compile-time plugin definition, validates all command
// policies, flags, primary names, and aliases, and composes the authoritative
// middleware chain for each command.
func (r *Registry) Register(def PluginDef) error {
	if r == nil {
		return errors.New("plugins: registry is nil")
	}
	name := strings.TrimSpace(def.Name)
	if name == "" {
		return errors.New("plugins: plugin name must not be empty")
	}

	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.hydrated {
		return ErrRegistryHydrated
	}
	if _, exists := r.plugins[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicatePlugin, name)
	}

	stagedNames := make(map[string]struct{})
	stagedCmds := make(map[string]commandBinding)
	copiedCmds := make([]CommandDef, 0, len(def.Commands))

	for _, rawCmd := range def.Commands {
		primary := strings.ToLower(strings.TrimSpace(rawCmd.Name))
		if primary == "" {
			return errors.New("plugins: command name must not be empty")
		}
		if rawCmd.Handler == nil {
			return fmt.Errorf("plugins: command %q handler must not be nil", primary)
		}
		if err := runtime.ValidateFlagSpecs(rawCmd.Flags); err != nil {
			return fmt.Errorf("plugins: command %q: %w", primary, err)
		}
		if err := runtime.ValidateCommandPolicy(rawCmd.Policy); err != nil {
			return fmt.Errorf("plugins: command %q: %w", primary, err)
		}
		if rawCmd.Policy.Name != "" && strings.ToLower(strings.TrimSpace(rawCmd.Policy.Name)) != primary {
			return fmt.Errorf("%w: policy name %q does not match canonical command %q",
				runtime.ErrInvalidCommandPolicy, rawCmd.Policy.Name, primary)
		}

		if _, dup := r.commands[primary]; dup {
			return fmt.Errorf("%w: %s", ErrDuplicateCommand, primary)
		}
		if _, dup := stagedNames[primary]; dup {
			return fmt.Errorf("%w: %s", ErrDuplicateCommand, primary)
		}
		stagedNames[primary] = struct{}{}

		copiedAliases := make([]string, 0, len(rawCmd.Aliases))
		for _, rawAlias := range rawCmd.Aliases {
			alias := strings.ToLower(strings.TrimSpace(rawAlias))
			if alias == "" {
				return fmt.Errorf("plugins: empty alias on command %q", primary)
			}
			if _, dup := r.commands[alias]; dup {
				return fmt.Errorf("%w: %s", ErrDuplicateCommand, alias)
			}
			if _, dup := stagedNames[alias]; dup {
				return fmt.Errorf("%w: %s", ErrDuplicateCommand, alias)
			}
			stagedNames[alias] = struct{}{}
			copiedAliases = append(copiedAliases, alias)
		}

		policy := rawCmd.Policy
		policy.Name = primary // Canonical primary identity for sudo/auth checks.

		cmdCopy := CommandDef{
			Name:        primary,
			Aliases:     copiedAliases,
			Description: rawCmd.Description,
			Usage:       rawCmd.Usage,
			Hidden:      rawCmd.Hidden,
			Flags:       slices.Clone(rawCmd.Flags),
			Policy:      policy,
			Handler:     rawCmd.Handler,
		}
		copiedCmds = append(copiedCmds, cmdCopy)

		meta := CommandMeta{
			Name:        primary,
			Aliases:     copiedAliases,
			Description: rawCmd.Description,
			Usage:       rawCmd.Usage,
			Hidden:      rawCmd.Hidden,
			Flags:       cmdCopy.Flags,
			Policy:      policy,
		}
		wrapped := runtime.BuildCommandChain(policy, r.policyStore, r.adminCache, r.logger, rawCmd.Handler)
		binding := commandBinding{
			pluginName: name,
			meta:       meta,
			wrapped:    wrapped,
		}
		stagedCmds[primary] = binding
		for _, alias := range copiedAliases {
			stagedCmds[alias] = binding
		}
	}

	defCopy := PluginDef{
		Name:           name,
		Description:    def.Description,
		DefaultEnabled: def.DefaultEnabled,
		Protected:      def.Protected,
		Commands:       copiedCmds,
	}
	r.plugins[name] = &pluginEntry{
		def:     defCopy,
		enabled: def.DefaultEnabled,
		config:  make(map[string]string),
	}
	for k, v := range stagedCmds {
		r.commands[k] = v
	}
	return nil
}

// Hydrate loads persisted plugin enabled flags and configurations from appstore.
// Startup must not mark Dispatcher ready unless Hydrate succeeds.
func (r *Registry) Hydrate(ctx context.Context) error {
	if r == nil {
		return errors.New("plugins: registry is nil")
	}
	if ctx == nil {
		return errors.New("plugins: ctx must not be nil")
	}

	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()

	r.mu.RLock()
	defaults := make(map[string]bool, len(r.plugins))
	for name, ent := range r.plugins {
		defaults[name] = ent.def.DefaultEnabled
	}
	r.mu.RUnlock()

	if err := r.store.EnsurePluginDefaults(ctx, defaults, time.Now().Unix()); err != nil {
		return fmt.Errorf("plugins: seed defaults: %w", err)
	}
	states, err := r.store.ListPluginStates(ctx)
	if err != nil {
		return fmt.Errorf("plugins: hydrate states: %w", err)
	}
	configs, err := r.store.ListAllPluginConfigs(ctx)
	if err != nil {
		return fmt.Errorf("plugins: hydrate configs: %w", err)
	}

	r.mu.Lock()
	for name, ent := range r.plugins {
		if enabled, ok := states[name]; ok {
			ent.enabled = enabled
		} else {
			ent.enabled = ent.def.DefaultEnabled
		}
		if ent.def.Protected {
			ent.enabled = true
		}
		if cfg, ok := configs[name]; ok {
			ent.config = maps.Clone(cfg)
		} else {
			ent.config = make(map[string]string)
		}
	}
	r.hydrated = true
	r.revision++
	r.mu.Unlock()
	return nil
}

// IsHydrated reports whether startup hydration has succeeded.
func (r *Registry) IsHydrated() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hydrated
}

// Revision returns the monotonically increasing Registry publication revision.
func (r *Registry) Revision() uint64 {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.revision
}

// LookupCommand resolves a primary command or alias and returns a defensive
// metadata copy (never exposing raw Handler).
func (r *Registry) LookupCommand(nameOrAlias string) (ResolvedCommand, bool) {
	if r == nil {
		return ResolvedCommand{}, false
	}
	key := strings.ToLower(strings.TrimSpace(nameOrAlias))
	if key == "" {
		return ResolvedCommand{}, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	binding, ok := r.commands[key]
	if !ok {
		return ResolvedCommand{}, false
	}
	ent := r.plugins[binding.pluginName]
	metaCopy := binding.meta
	metaCopy.Aliases = slices.Clone(binding.meta.Aliases)
	metaCopy.Flags = slices.Clone(binding.meta.Flags)

	return ResolvedCommand{
		PluginName: binding.pluginName,
		Enabled:    ent.enabled,
		Command:    metaCopy,
		Config:     maps.Clone(ent.config),
	}, true
}

// ListCommands returns a sorted defensive copy of all registered canonical
// primary commands (excluding duplicate alias entries). Config is intentionally
// left nil so help/metadata consumers never receive plugin configuration.
func (r *Registry) ListCommands() []ResolvedCommand {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]ResolvedCommand, 0, len(r.plugins))
	for key, binding := range r.commands {
		if key != binding.meta.Name {
			continue
		}
		ent := r.plugins[binding.pluginName]
		metaCopy := binding.meta
		metaCopy.Aliases = slices.Clone(binding.meta.Aliases)
		metaCopy.Flags = slices.Clone(binding.meta.Flags)
		out = append(out, ResolvedCommand{
			PluginName: binding.pluginName,
			Enabled:    ent.enabled,
			Command:    metaCopy,
			Config:     nil,
		})
	}
	r.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].Command.Name < out[j].Command.Name
	})
	return out
}

// ExecuteCommand is the single authoritative command invocation path: it
// enforces hydration, plugin enabled state, and the full middleware pipeline.
func (r *Registry) ExecuteCommand(cmdCtx *runtime.CommandContext) error {
	if r == nil {
		return errors.New("plugins: registry is nil")
	}
	if cmdCtx == nil {
		return errors.New("plugins: CommandContext must not be nil")
	}
	key := strings.ToLower(strings.TrimSpace(cmdCtx.Command))

	r.mu.RLock()
	if !r.hydrated {
		r.mu.RUnlock()
		return ErrRegistryNotHydrated
	}
	binding, ok := r.commands[key]
	if !ok {
		r.mu.RUnlock()
		return ErrCommandNotFound
	}
	ent := r.plugins[binding.pluginName]
	if !ent.enabled {
		r.mu.RUnlock()
		return fmt.Errorf("%w: %s", ErrPluginDisabled, binding.pluginName)
	}
	wrapped := binding.wrapped
	r.mu.RUnlock()

	return wrapped(cmdCtx)
}

// EnablePlugin persists enabled=true to appstore first, then atomically
// publishes the in-memory Registry state and increments revision.
func (r *Registry) EnablePlugin(ctx context.Context, name string) error {
	return r.setPluginEnabled(ctx, name, true)
}

// DisablePlugin persists enabled=false to appstore first, then atomically
// publishes the in-memory Registry state and increments revision.
func (r *Registry) DisablePlugin(ctx context.Context, name string) error {
	return r.setPluginEnabled(ctx, name, false)
}

func (r *Registry) setPluginEnabled(ctx context.Context, name string, enabled bool) error {
	if r == nil {
		return errors.New("plugins: registry is nil")
	}
	if ctx == nil {
		return errors.New("plugins: ctx must not be nil")
	}
	if name == "" {
		return errors.New("plugins: plugin name must not be empty")
	}

	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()

	r.mu.RLock()
	hydrated := r.hydrated
	ent, exists := r.plugins[name]
	r.mu.RUnlock()

	if !hydrated {
		return ErrRegistryNotHydrated
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrPluginNotFound, name)
	}
	if !enabled && ent.def.Protected {
		return fmt.Errorf("%w: %s", ErrPluginProtected, name)
	}

	if err := r.store.SetPluginEnabled(ctx, name, enabled, time.Now().Unix()); err != nil {
		return err
	}

	r.mu.Lock()
	ent.enabled = enabled
	r.revision++
	r.mu.Unlock()
	return nil
}

// SetPluginConfig persists key/value to appstore first, then atomically
// publishes the updated config into the in-memory Registry and increments revision.
func (r *Registry) SetPluginConfig(ctx context.Context, pluginName, key, value string) error {
	if r == nil {
		return errors.New("plugins: registry is nil")
	}
	if ctx == nil {
		return errors.New("plugins: ctx must not be nil")
	}
	if pluginName == "" || key == "" {
		return errors.New("plugins: pluginName and key must not be empty")
	}

	r.mutationMu.Lock()
	defer r.mutationMu.Unlock()

	r.mu.RLock()
	hydrated := r.hydrated
	ent, exists := r.plugins[pluginName]
	r.mu.RUnlock()

	if !hydrated {
		return ErrRegistryNotHydrated
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrPluginNotFound, pluginName)
	}

	if err := r.store.SetPluginConfig(ctx, pluginName, key, value, time.Now().Unix()); err != nil {
		return err
	}

	r.mu.Lock()
	if ent.config == nil {
		ent.config = make(map[string]string)
	}
	ent.config[key] = value
	r.revision++
	r.mu.Unlock()
	return nil
}

// Snapshot returns a sorted defensive deep copy of all registered plugins.
func (r *Registry) Snapshot() []PluginSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]PluginSnapshot, 0, len(r.plugins))
	for _, ent := range r.plugins {
		cmds := make([]string, 0, len(ent.def.Commands))
		for _, c := range ent.def.Commands {
			cmds = append(cmds, c.Name)
		}
		out = append(out, PluginSnapshot{
			Name:        ent.def.Name,
			Description: ent.def.Description,
			Enabled:     ent.enabled,
			Protected:   ent.def.Protected,
			Commands:    cmds,
			Config:      maps.Clone(ent.config),
		})
	}
	r.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}
