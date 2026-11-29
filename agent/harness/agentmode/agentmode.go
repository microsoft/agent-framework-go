// Copyright (c) Microsoft. All rights reserved.

// Package agentmode provides a context provider that tracks the agent's
// operating mode (e.g. "plan" or "execute") in the session state and provides
// tools for querying and switching modes.
//
// It enables agents to operate in distinct modes during long-running HITL
// tasks — for example, an interactive planning mode vs an autonomous
// execution mode.
package agentmode

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"weak"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/internal/sessionstate"
	"github.com/microsoft/agent-framework-go/internal/telemetry"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
)

const stateKey = "agentModeState"

const modeGetInstructions = "Use the mode_get tool to check your current operating mode.\n"

const modeSetInstructions = "Use the mode_set tool to switch between modes as your work progresses. Only use mode_set if the user explicitly instructs/allows you to change modes.\n\n"

const planModeTransition = "7. When approval is granted, always switch to execute mode (using the `mode_set` tool), and follow the steps for *Execute mode*."

const defaultInstructions = `## Agent Mode

- You can operate in different modes. Depending on the mode you are in, you will be required to follow different processes.

{mode_get_instructions}{mode_set_instructions}You are currently operating in the {current_mode} mode.

### Mandatory Mode based Workflow

For every new substantive user request, including short factual questions, your behavior is determined by the mode you are in.

{available_modes}`

// Mode describes a named operating mode and its behavioral instructions.
type Mode struct {
	Name         string
	Instructions string
}

// state is persisted in the session across turns.
type state struct {
	CurrentMode  string `json:"currentMode"`
	PreviousMode string `json:"previousMode,omitempty"`
}

// Config configures the agent mode provider.
type Config struct {
	// Modes is the set of available modes. If nil, defaults to "plan" and "execute".
	// An empty, non-nil slice is invalid.
	Modes []Mode

	// DefaultMode is the initial mode. Must be one of the configured Modes.
	// If nil, the first mode is used.
	DefaultMode *string

	// Instructions overrides the default instruction template.
	// Use {available_modes} and {current_mode} as placeholders.
	Instructions *string

	// DisableModeSetTool omits the built-in mode_set tool while retaining mode
	// state and instructions.
	DisableModeSetTool bool

	// DisableModeGetTool omits the built-in mode_get tool while retaining mode
	// state and instructions.
	DisableModeGetTool bool
}

var defaultModes = []Mode{
	{
		Name: "plan",
		Instructions: `Use this mode when analyzing requirements, breaking down tasks, and creating plans. This is the interactive mode — ask clarifying questions, discuss options, and get user approval before proceeding.

Process to follow when in plan mode:
1. Analyze the request with the purpose of building a research plan.
2. Create a list of todo items.
3. If needed, use the provided tools to do some exploratory checks to help build a plan and determine what clarifying questions you may need from the user.
4. Ask for clarifications from the user where needed.
  1. Ask each clarification one by one.
  2. When asking for clarification and you have specific options in mind, present them to the user, so they can choose the option instead of having to retype the entire response.
  3. Do not proceed until you have received all the needed clarifications.
  4. Do short exploratory research if it helps with being able to ask sensible clarifications from the user.
5. Write the plan to a memory file, so that it is retained even if compaction happens. Make sure to update the plan file if the user requests changes.
6. Present the plan to the user and ask for approval to switch to execute mode and process the plan.
{plan_mode_transition}`,
	},
	{
		Name: "execute",
		Instructions: `Determine the type of ask:
1. Simple question that doesn't require any further work to answer.
2. Any other work, including complex user request that requires a multi-step process to satisfy.

If 1. just answer the question directly.
If 2. Work autonomously using your best judgment — do not ask the user questions or wait for feedback and follow the following process:
1. If you don't have a plan or tasks yet, analyze the user request and create tasks and a plan. (**Skip this step if you came from plan mode**)
2. Work autonomously — use your best judgment to make decisions and keep progressing without asking the user questions. The goal is to have a complete, useful result ready when the user returns.
3. If you encounter ambiguity or an unexpected situation during execution, choose the most reasonable option, note your choice, and keep going.
4. Mark tasks as completed as you finish them.
5. Continue working, thinking and calling tools until you have the research result for the user.`,
	},
}

// New creates a new agent mode context provider.
// A zero-value Config uses defaults (plan/execute modes).
//
// Panics if the configuration contains duplicate names, an empty mode name or
// instructions, or a default mode that is not in the configured set.
func New(cfg Config) *Provider {
	modes := cfg.Modes
	if modes == nil {
		modes = defaultModes
	}
	if len(modes) == 0 {
		panic("agentmode: at least one mode must be configured")
	}

	defaultMode := modes[0].Name
	if cfg.DefaultMode != nil {
		defaultMode = *cfg.DefaultMode
	}
	instructions := defaultInstructions
	if cfg.Instructions != nil {
		instructions = *cfg.Instructions
	}

	// Validate modes: no empty names, no duplicates.
	validModes := make(map[string]struct{}, len(modes))
	modeNames := make([]string, 0, len(modes))
	for i, m := range modes {
		if strings.TrimSpace(m.Name) == "" {
			panic(fmt.Sprintf("agentmode: mode at index %d has an empty name", i))
		}
		if strings.TrimSpace(m.Instructions) == "" {
			panic(fmt.Sprintf("agentmode: mode at index %d has empty instructions", i))
		}
		if _, exists := validModes[m.Name]; exists {
			panic(fmt.Sprintf("agentmode: duplicate mode name %q", m.Name))
		}
		validModes[m.Name] = struct{}{}
		modeNames = append(modeNames, m.Name)
	}
	if _, ok := validModes[defaultMode]; !ok {
		panic(fmt.Sprintf("agentmode: default mode %q is not in the configured modes list", defaultMode))
	}

	p := &Provider{
		modes:            modes,
		defaultMode:      defaultMode,
		instructions:     instructions,
		usesDefaultModes: cfg.Modes == nil,
		usesDefaultInstr: cfg.Instructions == nil,
		disableModeSet:   cfg.DisableModeSetTool,
		disableModeGet:   cfg.DisableModeGetTool,
		validModes:       validModes,
		modeNamesDisplay: strings.Join(modeNames, "\", \""),
	}

	p.provider = agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "AgentModeProvider",
		Provide:  p.provide,
	})
	return p
}

// Provider is an agent mode context provider.
// Use [New] to create. Provider can be used directly in agent configuration.
type Provider struct {
	provider         agent.ContextProvider
	modes            []Mode
	defaultMode      string
	instructions     string
	usesDefaultModes bool
	usesDefaultInstr bool
	disableModeSet   bool
	disableModeGet   bool
	validModes       map[string]struct{}
	modeNamesDisplay string

	sessionLocks    sync.Map // map[weak.Pointer[agent.Session]]*sync.Mutex
	nullSessionLock sync.Mutex
}

// getSessionLock returns a per-session mutex that guards the session state
// against concurrent tool invocations, which toolautocall runs on separate
// goroutines when AllowConcurrentInvocations is enabled.
//
// The registry is keyed by session object identity via a weak pointer, not by
// Session.ServiceID(): a service ID may be empty (causing unrelated sessions to
// collide), shared across distinct sessions, or mutated during a session's
// lifetime — any of which would break the guarantee that a given session always
// maps to the same lock. When no session is available, a shared fallback lock is
// returned so state access is still serialized.
//
// Weak keys do not keep sessions alive and do not remove map entries on their
// own, so a runtime cleanup deletes the entry once the session is collected,
// keeping the registry from growing unbounded.
func (p *Provider) getSessionLock(opts []agent.Option) *sync.Mutex {
	session, _ := agent.GetOption(opts, agent.WithSession)
	return p.sessionLock(session)
}

func (p *Provider) sessionLock(session *agent.Session) *sync.Mutex {
	if session == nil {
		return &p.nullSessionLock
	}
	key := weak.Make(session)
	if existing, ok := p.sessionLocks.Load(key); ok {
		return existing.(*sync.Mutex)
	}
	actual, loaded := p.sessionLocks.LoadOrStore(key, &sync.Mutex{})
	if !loaded {
		// First registration for this session: arrange to drop the entry when
		// the session is garbage collected. The cleanup must not capture the
		// session itself (only the weak key), or it would keep it alive.
		runtime.AddCleanup(session, func(k weak.Pointer[agent.Session]) {
			p.sessionLocks.Delete(k)
		}, key)
	}
	return actual.(*sync.Mutex)
}

func (p *Provider) loadSessionState(session *agent.Session) (*state, error) {
	var s state
	found, err := session.Get(stateKey, sessionstate.StrictDestination{Value: &s})
	if err != nil {
		return nil, fmt.Errorf("agentmode: read %s: %w", stateKey, err)
	}
	if !found {
		return &state{CurrentMode: p.defaultMode}, nil
	}
	p.ensureConfiguredMode(session, &s)
	return &s, nil
}

// ensureConfiguredMode resets a restored mode that is no longer configured to
// the default mode and persists the correction.
func (p *Provider) ensureConfiguredMode(session *agent.Session, s *state) {
	if _, ok := p.validModes[s.CurrentMode]; ok {
		return
	}
	s.CurrentMode = p.defaultMode
	// A pending notification must not announce a default-to-default change.
	if s.PreviousMode == p.defaultMode {
		s.PreviousMode = ""
	}
	p.saveSessionState(session, s)
}

func (p *Provider) saveSessionState(session *agent.Session, s *state) {
	if session == nil || s == nil {
		return
	}
	session.Set(stateKey, *s)
}

// StateKeys returns the session-state keys owned by the provider.
// The returned slice belongs to the caller.
func (p *Provider) StateKeys() []string {
	return []string{stateKey}
}

func (p *Provider) Invoking(ctx context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
	return p.provider.Invoking(ctx, invoking)
}

func (p *Provider) Invoked(ctx context.Context, invoked agent.InvokedContext) error {
	return p.provider.Invoked(ctx, invoked)
}

func (p *Provider) loadState(opts []agent.Option) (*state, error) {
	session, _ := agent.GetOption(opts, agent.WithSession)
	return p.loadSessionState(session)
}

func (p *Provider) saveState(opts []agent.Option, s *state) {
	session, _ := agent.GetOption(opts, agent.WithSession)
	p.saveSessionState(session, s)
}

func (p *Provider) provide(ctx context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
	telemetry.MarkUsed(telemetry.FeatureAgentModeProvider)
	opts := invoking.Options

	var outMessages []*message.Message

	mu := p.getSessionLock(opts)
	mu.Lock()
	st, err := p.loadState(opts)
	if err != nil {
		mu.Unlock()
		return nil, nil, err
	}
	// Persist the initial state so SetMode can read it.
	p.saveState(opts, st)

	// If the mode was changed externally (e.g. via SetMode), inject a notification
	// so the agent clearly sees the change in conversation context.
	if st.PreviousMode != "" {
		outMessages = append(outMessages, message.NewText(fmt.Sprintf(
			"[Mode changed: The operating mode has been switched from %q to %q. You must now adjust your behavior to match the %q mode.]",
			st.PreviousMode, st.CurrentMode, st.CurrentMode,
		)))
		st.PreviousMode = ""
		p.saveState(opts, st)
	}
	currentMode := st.CurrentMode
	mu.Unlock()

	tools := p.createTools(opts)
	var outOpts []agent.Option
	for _, t := range tools {
		outOpts = append(outOpts, agent.WithTool(t))
	}

	// Add instructions with mode info.
	instructionText := p.buildInstructions(currentMode)
	outOpts = append(outOpts, agent.WithInstructions(instructionText))

	return outMessages, outOpts, nil
}

func (p *Provider) buildInstructions(currentMode string) string {
	var sb strings.Builder
	for _, m := range p.modes {
		instructions := m.Instructions
		if p.usesDefaultModes && m.Name == "plan" {
			transition := planModeTransition
			if p.disableModeSet {
				transition = ""
			}
			instructions = strings.ReplaceAll(instructions, "{plan_mode_transition}", transition)
		}
		fmt.Fprintf(&sb, "#### %s\n\n%s\n\n", m.Name, strings.TrimRight(instructions, "\n"))
	}
	modesText := strings.TrimRight(sb.String(), "\n")

	result := p.instructions
	if p.usesDefaultInstr {
		modeGetText := modeGetInstructions
		if p.disableModeGet {
			modeGetText = ""
		}
		modeSetText := modeSetInstructions
		if p.disableModeSet {
			modeSetText = ""
		}
		result = strings.ReplaceAll(result, "{mode_get_instructions}", modeGetText)
		result = strings.ReplaceAll(result, "{mode_set_instructions}", modeSetText)
	}
	result = strings.ReplaceAll(result, "{available_modes}", modesText)
	result = strings.ReplaceAll(result, "{current_mode}", currentMode)
	return result
}

func (p *Provider) createTools(opts []agent.Option) []tool.FuncTool {
	tools := make([]tool.FuncTool, 0, 2)

	if !p.disableModeSet {
		type setModeInput struct {
			Mode string `json:"mode" jsonschema:"The operating mode to switch to"`
		}
		setTool := functool.MustNew(
			functool.Config{
				Name:        "mode_set",
				Description: fmt.Sprintf("Switch the agent's operating mode. Supported modes: \"%s\".", p.modeNamesDisplay),
			},
			func(ctx context.Context, input setModeInput) (string, error) {
				if _, ok := p.validModes[input.Mode]; !ok {
					return "", fmt.Errorf("invalid mode: %q. Supported modes: \"%s\"", input.Mode, p.modeNamesDisplay)
				}
				mu := p.getSessionLock(opts)
				mu.Lock()
				defer mu.Unlock()
				st, err := p.loadState(opts)
				if err != nil {
					return "", err
				}
				st.PreviousMode = ""
				st.CurrentMode = input.Mode
				p.saveState(opts, st)
				return fmt.Sprintf("Mode changed to %q.", input.Mode), nil
			},
		)
		tools = append(tools, setTool)
	}

	if !p.disableModeGet {
		getTool := functool.MustNew(
			functool.Config{
				Name:        "mode_get",
				Description: "Get the agent's current operating mode.",
			},
			func(ctx context.Context, _ struct{}) (string, error) {
				mu := p.getSessionLock(opts)
				mu.Lock()
				defer mu.Unlock()
				st, err := p.loadState(opts)
				if err != nil {
					return "", err
				}
				return st.CurrentMode, nil
			},
		)
		tools = append(tools, getTool)
	}

	return tools
}

// Mode returns the current operating mode from session state.
// If no state has been persisted yet, it returns the configured default mode.
// If the stored state cannot be read, it returns an empty string.
func (p *Provider) Mode(session *agent.Session) string {
	mu := p.sessionLock(session)
	mu.Lock()
	defer mu.Unlock()
	s, err := p.loadSessionState(session)
	if err != nil {
		return ""
	}
	return s.CurrentMode
}

// SetMode sets the operating mode in session state. It returns an error if the
// mode is invalid, no session is available, or its mode state cannot be read.
// Set disableNotification to true to suppress the next mode-change notification
// and clear any pending one.
func (p *Provider) SetMode(session *agent.Session, mode string, disableNotification bool) error {
	if _, ok := p.validModes[mode]; !ok {
		return fmt.Errorf("agentmode: invalid mode %q", mode)
	}
	mu := p.sessionLock(session)
	mu.Lock()
	defer mu.Unlock()
	if session == nil {
		return fmt.Errorf("agentmode: no session available")
	}
	s, err := p.loadSessionState(session)
	if err != nil {
		return err
	}
	if disableNotification {
		s.PreviousMode = ""
	}
	if s.CurrentMode != mode {
		s.PreviousMode = s.CurrentMode
		if disableNotification {
			s.PreviousMode = ""
		}
		s.CurrentMode = mode
	}
	p.saveSessionState(session, s)
	return nil
}
