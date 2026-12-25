// Copyright (c) Microsoft. All rights reserved.

// Package foundryprovider provides Microsoft Foundry provider integrations for agents.
package foundryprovider

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/internal/azaiprojects"
	"github.com/microsoft/agent-framework-go/internal/telemetry"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/message/messagefilter"
)

const (
	defaultMemoryContextPrompt = "## Memories\nConsider the following memories when answering user questions:"
	defaultMaxMemories         = 5
	defaultSourceID            = "foundrymemory"

	// Session-state keys for the static (item-less) memory cache, fetched once
	// per session and reused on later turns.
	memoryStaticInitStateKey     = "foundrymemory.staticInitialized"
	memoryStaticMemoriesStateKey = "foundrymemory.staticMemories"

	// memorySearchIDStateKey stores the last search id on the session so that
	// successive turns issue incremental memory searches.
	memorySearchIDStateKey = "foundrymemory.previousSearchID"
)

// MemoryProviderConfig configures a Foundry memory provider.
type MemoryProviderConfig struct {
	// ClientOptions configures the underlying Microsoft Foundry Projects client.
	ClientOptions azcore.ClientOptions

	// Logger receives provider diagnostics.
	Logger *slog.Logger

	// ContextPrompt prefixes retrieved memories injected into the run. The default
	// prompt is "## Memories\nConsider the following memories when answering user questions:".
	ContextPrompt *string

	// MaxMemories limits the number of memories returned by search. Nil uses the
	// default of 5.
	MaxMemories *int32

	// SearchInputFilter filters messages used to search for relevant memories. The
	// default is [messagefilter.ExternalOnly].
	SearchInputFilter messagefilter.Filter

	// StorageInputRequestMessageFilter filters request messages before they are stored as
	// memories. The default is [messagefilter.ExternalOnly].
	StorageInputRequestMessageFilter messagefilter.Filter

	// StorageInputResponseMessageFilter filters response messages before they are stored as
	// memories. The default is [messagefilter.PassThrough].
	StorageInputResponseMessageFilter messagefilter.Filter

	// UpdateDelay controls Foundry memory extraction delay in seconds. The default is 0,
	// which submits memory updates immediately.
	UpdateDelay int32
}

// MemoryProvider backs an [agent.ContextProvider] with Foundry memory stores.
type MemoryProvider struct {
	client          *azaiprojects.MemoryStoresClient
	endpoint        string
	memoryStoreName string
	scopeFunc       func(*agent.Session) string
	config          MemoryProviderConfig
	providerConfig  agent.ContextProviderConfig
	provider        agent.ContextProvider
}

// NewMemoryProvider creates a Foundry memory provider backed by a Microsoft Foundry Projects memory store.
//
// The returned provider is attached to an agent with:
//
//	agent.Config{ContextProviders: []agent.ContextProvider{provider}}
//
// The endpoint must be a project-scoped Microsoft Foundry endpoint, and memoryStoreName must
// name an existing Foundry memory store. The scope callback is invoked for each run and must
// return the Foundry memory scope that partitions stored memories, such as a user or tenant
// identifier. A blank scope is treated as a configuration error and panics when used.
//
// Static memories: on the first run of a session for a given project endpoint, store and
// scope, the provider issues one extra item-less search to fetch the scope's static
// (user-profile) memories, in addition to any contextual search. The result is cached in
// the [agent.Session] state and prepended to the contextual memories on every later run,
// so it lives exactly as long as the session and is never refreshed within it. A failed
// lookup caches an empty list and is not retried for that session, whereas a canceled
// caller context leaves the session untouched so a later run fetches again. Without a
// session nothing is cached and no static lookup is made. [MemoryProvider.EnsureStoredMemoriesDeleted]
// discards the cached profile for the session it is given.
func NewMemoryProvider(endpoint string, credential azcore.TokenCredential, memoryStoreName string, scope func(*agent.Session) string, config MemoryProviderConfig) *MemoryProvider {
	if strings.TrimSpace(endpoint) == "" {
		panic("endpoint is required")
	}
	if credential == nil {
		panic("credential is required")
	}
	client, err := azaiprojects.NewClient(endpoint, credential, &azaiprojects.ClientOptions{ClientOptions: config.ClientOptions})
	if err != nil {
		panic("failed to create Microsoft Foundry Projects client: " + err.Error())
	}
	return newMemoryProvider(client.NewMemoryStoresClient(), endpoint, memoryStoreName, scope, config)
}

func newMemoryProvider(client *azaiprojects.MemoryStoresClient, endpoint, memoryStoreName string, scope func(*agent.Session) string, config MemoryProviderConfig) *MemoryProvider {
	if client == nil {
		panic("memory stores client is required")
	}
	if strings.TrimSpace(memoryStoreName) == "" {
		panic("memory store name is required")
	}
	if scope == nil {
		panic("memory scope is required")
	}
	if config.ContextPrompt == nil {
		config.ContextPrompt = new(defaultMemoryContextPrompt)
	}
	if config.MaxMemories == nil {
		config.MaxMemories = new(int32(defaultMaxMemories))
	}
	// All three filters are intentionally left nil when unset: ContextProviderConfig
	// already defaults a nil provide/store-request filter to messagefilter.ExternalOnly
	// and a nil store-response filter to messagefilter.PassThrough, so re-setting them
	// here would be redundant.
	providerConfig := agent.ContextProviderConfig{
		ProvideInputMessageFilter:       config.SearchInputFilter,
		SourceID:                        defaultSourceID,
		StoreInputRequestMessageFilter:  config.StorageInputRequestMessageFilter,
		StoreInputResponseMessageFilter: config.StorageInputResponseMessageFilter,
	}
	p := &MemoryProvider{
		client:          client,
		endpoint:        strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		memoryStoreName: memoryStoreName,
		scopeFunc:       scope,
		config:          config,
		providerConfig:  providerConfig,
	}
	p.providerConfig.Provide = p.provide
	p.providerConfig.Store = p.store
	p.provider = agent.NewContextProvider(p.providerConfig)
	return p
}

// EnsureMemoryStoreCreated provisions the configured Foundry memory store when it does not
// already exist. It first retrieves the store; if the store is present the call is a no-op.
// When the store is missing (HTTP 404) it creates a default memory store backed by the given
// chat and embedding model deployments, applying description when non-nil. The helper is
// idempotent: if another process creates the store between the retrieval and the create, the
// resulting HTTP 409 conflict is treated as success. Any other retrieval or create error is
// returned unchanged.
func (p *MemoryProvider) EnsureMemoryStoreCreated(ctx context.Context, chatModel, embeddingModel string, description *string) error {
	telemetry.MarkUsed(telemetry.FeatureFoundryMemory)
	if _, err := p.client.GetMemoryStore(ctx, p.memoryStoreName, nil); err != nil {
		respErr, ok := errors.AsType[*azcore.ResponseError](err)
		if !ok || respErr.StatusCode != http.StatusNotFound {
			return err
		}
		def := &azaiprojects.MemoryStoreDefaultDefinition{
			ChatModel:      &chatModel,
			EmbeddingModel: &embeddingModel,
		}
		var options *azaiprojects.MemoryStoresClientCreateMemoryStoreOptions
		if description != nil {
			options = &azaiprojects.MemoryStoresClientCreateMemoryStoreOptions{Description: description}
		}
		if _, err = p.client.CreateMemoryStore(ctx, p.memoryStoreName, def, options); err != nil {
			// Tolerate a concurrent create: if another process created the store after the
			// GET returned 404, CreateMemoryStore reports a conflict. Treat it as a no-op.
			if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok && respErr.StatusCode == http.StatusConflict {
				return nil
			}
			return err
		}
		return nil
	}
	return nil
}

// Invoking is called before an agent run. It searches the Foundry memory store for memories
// relevant to the incoming messages and returns them as additional context to inject into the run.
func (p *MemoryProvider) Invoking(ctx context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
	return p.provider.Invoking(ctx, invoking)
}

// Invoked is called after an agent run to persist the request and response messages as memory
// updates in the Foundry memory store.
func (p *MemoryProvider) Invoked(ctx context.Context, invoked agent.InvokedContext) error {
	return p.provider.Invoked(ctx, invoked)
}

// EnsureStoredMemoriesDeleted deletes every memory stored for the session's scope in the
// backing Foundry memory store. The scope is resolved with the provider's scope callback,
// so a blank scope is treated as a configuration error and panics, matching the contract
// documented on [NewMemoryProvider]. A store that holds no memories for the scope responds
// with HTTP 404, which is treated as success. Any other error is returned to the caller.
// On success the session's cached static memories for the scope are discarded, so the
// next run fetches them again instead of injecting deleted memories.
func (p *MemoryProvider) EnsureStoredMemoriesDeleted(ctx context.Context, session *agent.Session) error {
	scope := p.scope(session)
	telemetry.MarkUsed(telemetry.FeatureFoundryMemory)
	if _, err := p.client.DeleteScope(ctx, p.memoryStoreName, scope, nil); err != nil {
		if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok && respErr.StatusCode == http.StatusNotFound {
			p.clearStaticMemories(session, scope)
			p.log(ctx, slog.LevelInfo, "foundrymemory: no stored memories to delete", "memory_store", p.memoryStoreName)
			return nil
		}
		p.log(ctx, slog.LevelError, "foundrymemory: failed to delete stored memories", "memory_store", p.memoryStoreName, "error", err)
		return err
	}
	p.clearStaticMemories(session, scope)
	p.log(ctx, slog.LevelInfo, "foundrymemory: deleted stored memories", "memory_store", p.memoryStoreName)
	return nil
}

func (p *MemoryProvider) provide(ctx context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
	telemetry.MarkUsed(telemetry.FeatureFoundryMemory)
	session, _ := agent.GetOption(invoking.Options, agent.WithSession)
	scope := p.scope(session)

	// Static (e.g. user-profile) memories are fetched once per session with an
	// item-less search and prepended to the contextual memories on every turn,
	// matching the Python provider.
	staticMemories, err := p.staticMemories(ctx, session, scope)
	if err != nil {
		return nil, nil, err
	}

	var contextual []string
	if items := searchMemoryItems(invoking.Messages); len(items) > 0 {
		searchOptions := &azaiprojects.MemoryStoresClientSearchMemoriesOptions{
			Items:   items,
			Options: &azaiprojects.MemorySearchResultOptions{MaxMemories: p.config.MaxMemories},
		}
		// Thread the previous search id so successive turns perform incremental
		// searches, matching the Python provider.
		var previousSearchID string
		if ok, _ := session.Get(memorySearchIDStateKey, &previousSearchID); ok && previousSearchID != "" {
			searchOptions.PreviousSearchID = &previousSearchID
		}
		result, err := p.client.SearchMemories(ctx, p.memoryStoreName, scope, searchOptions)
		if err != nil {
			if isCallerCancellation(ctx, err) {
				return nil, nil, ctx.Err()
			}
			p.log(ctx, slog.LevelError, "foundrymemory: failed to search memories", "memory_store", p.memoryStoreName, "error", err)
		} else {
			if result.SearchID != nil && *result.SearchID != "" {
				session.Set(memorySearchIDStateKey, *result.SearchID)
			}
			contextual = memoryContents(result.Memories)
		}
	}

	// Copy into a fresh slice so appending never mutates the cached static list.
	memories := make([]string, 0, len(staticMemories)+len(contextual))
	memories = append(memories, staticMemories...)
	memories = append(memories, contextual...)
	p.log(ctx, slog.LevelInfo, "foundrymemory: retrieved memories", "memory_store", p.memoryStoreName, "count", len(memories))
	if len(memories) == 0 {
		return nil, nil, nil
	}
	contextMessage := message.NewText(*p.config.ContextPrompt + "\n" + strings.Join(memories, "\n"))
	return []*message.Message{contextMessage}, nil, nil
}

// staticMemories returns the scope's static (item-less) memories, fetching them
// once per session and caching them on the session for reuse on later turns.
// Without a session there is nowhere to cache, so it returns nothing rather
// than issuing an item-less search on every turn. A caller cancellation is
// returned without touching session state; any other failure is cached.
func (p *MemoryProvider) staticMemories(ctx context.Context, session *agent.Session, scope string) ([]string, error) {
	if session == nil {
		return nil, nil
	}
	// Key the cache by store and scope so a session shared across providers, or
	// a scope callback whose result changes between turns, does not reuse the
	// wrong scope's static memories.
	initKey := p.staticStateKey(memoryStaticInitStateKey, scope)
	memKey := p.staticStateKey(memoryStaticMemoriesStateKey, scope)
	var initialized bool
	if ok, _ := session.Get(initKey, &initialized); ok && initialized {
		var cached []string
		_, _ = session.Get(memKey, &cached)
		return cached, nil
	}
	result, err := p.client.SearchMemories(ctx, p.memoryStoreName, scope, &azaiprojects.MemoryStoresClientSearchMemoriesOptions{
		Options: &azaiprojects.MemorySearchResultOptions{MaxMemories: p.config.MaxMemories},
	})
	if err != nil {
		if isCallerCancellation(ctx, err) {
			return nil, ctx.Err()
		}
		// Match the Python provider's one-shot semantics: cache an empty list
		// and mark the session initialized even on failure, so a failing store
		// is not re-queried on every subsequent turn.
		p.log(ctx, slog.LevelError, "foundrymemory: failed to search static memories", "memory_store", p.memoryStoreName, "error", err)
		session.Set(memKey, []string{})
		session.Set(initKey, true)
		return nil, nil
	}
	static := memoryContents(result.Memories)
	session.Set(memKey, static)
	session.Set(initKey, true)
	return static, nil
}

// clearStaticMemories discards the session's cached static memories for scope.
func (p *MemoryProvider) clearStaticMemories(session *agent.Session, scope string) {
	if session == nil {
		return
	}
	session.Delete(p.staticStateKey(memoryStaticInitStateKey, scope))
	session.Delete(p.staticStateKey(memoryStaticMemoriesStateKey, scope))
}

// staticStateKey qualifies a static-memory session-state key with the project
// endpoint, store and scope. Store names are only unique within a Foundry
// project, so cached state is not shared across projects, providers or scopes
// on one session.
func (p *MemoryProvider) staticStateKey(prefix, scope string) string {
	return prefix + ":" + p.endpoint + ":" + p.memoryStoreName + ":" + scope
}

func (p *MemoryProvider) store(ctx context.Context, invoked agent.InvokedContext) error {
	telemetry.MarkUsed(telemetry.FeatureFoundryMemory)
	items := updateMemoryItems(invoked.RequestMessages)
	items = append(items, updateMemoryItems(invoked.ResponseMessages)...)
	if len(items) == 0 {
		return nil
	}
	session, _ := agent.GetOption(invoked.Options, agent.WithSession)
	scope := p.scope(session)
	updateOptions := &azaiprojects.MemoryStoresClientBeginUpdateMemoriesOptions{
		Items:       items,
		UpdateDelay: &p.config.UpdateDelay,
	}
	if _, err := p.client.BeginUpdateMemories(ctx, p.memoryStoreName, scope, updateOptions); err != nil {
		if isCallerCancellation(ctx, err) {
			return ctx.Err()
		}
		p.log(ctx, slog.LevelError, "foundrymemory: failed to update memories", "memory_store", p.memoryStoreName, "count", len(items), "error", err)
		return nil
	}
	p.log(ctx, slog.LevelInfo, "foundrymemory: submitted memory update", "memory_store", p.memoryStoreName, "count", len(items))
	return nil
}

func isCallerCancellation(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func (p *MemoryProvider) log(ctx context.Context, level slog.Level, msg string, args ...any) {
	if p.config.Logger == nil || !p.config.Logger.Enabled(ctx, level) {
		return
	}
	p.config.Logger.Log(ctx, level, msg, args...)
}

func (p *MemoryProvider) scope(session *agent.Session) string {
	if scope := strings.TrimSpace(p.scopeFunc(session)); scope != "" {
		return scope
	}
	panic("memory scope must not be empty")
}

func searchMemoryItems(messages []*message.Message) []map[string]any {
	items := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		text := strings.TrimSpace(msg.String())
		if text == "" {
			continue
		}
		items = append(items, toResponseItem(msg.Role, text))
	}
	return items
}

func updateMemoryItems(messages []*message.Message) []map[string]any {
	items := make([]map[string]any, 0, len(messages))
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		text := strings.TrimSpace(msg.String())
		if text == "" {
			continue
		}
		if isAllowedRole(msg.Role) {
			items = append(items, toResponseItem(msg.Role, text))
		}
	}
	return items
}

func toResponseItem(role message.Role, text string) map[string]any {
	switch role {
	case message.RoleAssistant, message.RoleSystem:
	default:
		role = message.RoleUser
	}
	contentType := "input_text"
	if role == message.RoleAssistant {
		contentType = "output_text"
	}
	return map[string]any{
		"type": "message",
		"role": string(role),
		"content": []map[string]any{{
			"type": contentType,
			"text": text,
		}},
	}
}

func isAllowedRole(role message.Role) bool {
	return role == message.RoleUser || role == message.RoleAssistant || role == message.RoleSystem
}

func memoryContents(memories []azaiprojects.MemorySearchItem) []string {
	contents := make([]string, 0, len(memories))
	for _, memory := range memories {
		if memory.MemoryItem == nil {
			continue
		}
		item := memory.MemoryItem.GetMemoryItem()
		if item == nil || item.Content == nil {
			continue
		}
		content := strings.TrimSpace(*item.Content)
		if content != "" {
			contents = append(contents, content)
		}
	}
	return contents
}
