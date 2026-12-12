// Copyright (c) Microsoft. All rights reserved.

package foundryprovider

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/toolautocall"
	"github.com/microsoft/agent-framework-go/provider/openaiprovider"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const (
	azureAIResourceScope       = "https://ai.azure.com/.default"
	foundryDataPlaneAPIVersion = "v1"
)

// AgentConfig contains configuration for Foundry-backed agents.
type AgentConfig struct {
	agent.Config

	// ToolAutoCall configures automatic function-tool invocation. When nil, defaults
	// are used.
	ToolAutoCall *toolautocall.Config

	// Instructions are provided to Foundry as system instructions for project Responses API agents.
	// They are ignored for server-side Foundry prompt agents, whose instructions are owned by the service.
	Instructions string

	// DisableStoreOutput disables service-side Responses output storage.
	// Use this when local session history providers own conversation state.
	// By default, store-disabled runs also request `reasoning.encrypted_content`
	// so reasoning items can be replayed statelessly; use
	// [openaiprovider.ResponsesIncludeReasoningEncryptedContent] in RunOptions to
	// opt out.
	DisableStoreOutput bool

	// OpenAIOptions configure the OpenAI-compatible per-agent client, including
	// API-key authentication when no token credential is supplied; see [NewAgent].
	// Foundry-owned endpoint and protocol options take precedence.
	OpenAIOptions []option.RequestOption
}

// AgentTarget identifies which Foundry agent mode [NewAgent] should use.
type AgentTarget interface {
	foundryAgentTarget()
}

// ModelDeployment identifies project Responses API mode for [NewAgent].
type ModelDeployment string

func (ModelDeployment) foundryAgentTarget() {}

// ServerAgent identifies an existing server-side Foundry agent by name for [NewAgent].
type ServerAgent string

func (ServerAgent) foundryAgentTarget() {}

// NewAgent creates an [agent.Agent] backed by Microsoft Foundry.
//
// The endpoint must be the Foundry project endpoint. When target is [ServerAgent],
// NewAgent builds the server-side agent endpoint from the project endpoint and agent name.
//
// A non-nil credential uses Microsoft Entra authentication with the Foundry audience.
// For API-key authentication, pass a nil credential and include azure.WithAPIKey
// in AgentConfig.OpenAIOptions:
//
//	a := NewAgent(endpoint, nil, ModelDeployment("model"), AgentConfig{
//		OpenAIOptions: []option.RequestOption{azure.WithAPIKey(apiKey)},
//	})
//
// The Azure API-key option sends the api-key header instead of a bearer token.
// Do not use option.WithAPIKey, which configures OpenAI bearer-key authentication
// and is rejected by this client.
//
// API-key availability depends on the target endpoint. Published Agent Applications
// require Microsoft Entra authentication and use application endpoints that this
// constructor does not target.
//
// Configure only one authentication mode. Missing or conflicting authentication
// is reported when a request is made. Both modes retain the SDK's HTTPS and
// credential-origin guards.
func NewAgent(endpoint string, credential azcore.TokenCredential, target AgentTarget, config AgentConfig) *agent.Agent {
	var baseURL, model string
	var serverAgent bool
	var targetOptions []option.RequestOption
	instructions := config.Instructions
	switch target := target.(type) {
	case ModelDeployment:
		projectEndpoint := normalizeAbsoluteEndpoint(endpoint)
		model = strings.TrimSpace(string(target))
		if model == "" {
			panic("model is required")
		}
		baseURL = projectOpenAIBaseURL(projectEndpoint)
		// Foundry project endpoints encode the API version in /openai/v1 and
		// reject the api-version query added by azure.WithEndpoint.
		targetOptions = append(targetOptions, option.WithQueryDel("api-version"))
	case ServerAgent:
		serverAgent = true
		projectEndpoint := normalizeAbsoluteEndpoint(endpoint)
		agentName := strings.TrimSpace(string(target))
		if agentName == "" {
			panic("agent name is required")
		}
		agentEndpoint := serverAgentEndpoint(projectEndpoint, agentName)
		baseURL = serverAgentOpenAIBaseURL(agentEndpoint)
		config.ID = cmp.Or(config.ID, agentName)
		config.Name = cmp.Or(config.Name, agentName)
		targetOptions = append(targetOptions, option.WithQueryDel("api-version"))
		targetOptions = append(targetOptions, option.WithQuery("api-version", foundryDataPlaneAPIVersion))
		instructions = ""
	default:
		panic(fmt.Sprintf("unsupported Foundry agent target %T", target))
	}

	openAIOptions := foundryOpenAIOptions(baseURL, credential, config.OpenAIOptions)
	openAIOptions = append(openAIOptions, targetOptions...)
	openAIOptions = append(openAIOptions, clientHeadersRequestOption())
	openAIOptions = append(openAIOptions, hostedAgentUserIdentityRequestOption())
	openAIOptions = append(openAIOptions, hostedAgentSessionRequestOption())
	openAIOptions = append(openAIOptions, servedModelRequestOption())
	config.Middlewares = append([]agent.Middleware{
		agent.Hooks{Agent: clientHeadersMiddleware{serverAgent: serverAgent}.Run},
		agent.Hooks{Agent: hostedAgentUserIdentityMiddleware{}.Run},
		agent.Hooks{Agent: hostedAgentSessionMiddleware{}.Run},
		agent.Hooks{Agent: servedModelMiddleware{}.Run},
	}, config.Middlewares...)

	return openaiprovider.NewResponsesAgent(openai.NewClient(openAIOptions...), openaiprovider.AgentConfig{
		Config:             config.Config,
		ProviderName:       "microsoft.foundry",
		Instructions:       instructions,
		Model:              model,
		DisableStoreOutput: config.DisableStoreOutput,
		ToolAutoCall:       config.ToolAutoCall,
	})
}

func serverAgentOpenAIBaseURL(agentEndpoint string) string {
	return strings.TrimRight(agentEndpoint, "/") + "/"
}

func projectOpenAIBaseURL(projectEndpoint string) string {
	return strings.TrimRight(projectEndpoint, "/") + "/openai/v1/"
}

func serverAgentEndpoint(projectEndpoint string, agentName string) string {
	endpoint, err := url.JoinPath(projectEndpoint, "agents", url.PathEscape(agentName), "endpoint", "protocols", "openai")
	if err != nil {
		panic(fmt.Sprintf("invalid project endpoint %q: %v", projectEndpoint, err))
	}
	return endpoint
}

func normalizeAbsoluteEndpoint(rawEndpoint string) string {
	rawEndpoint = strings.TrimSpace(rawEndpoint)
	if rawEndpoint == "" {
		panic("endpoint is required")
	}
	endpoint, err := url.Parse(rawEndpoint)
	if err != nil {
		panic(fmt.Sprintf("invalid endpoint %q: %v", rawEndpoint, err))
	}
	if endpoint.Scheme == "" || endpoint.Host == "" {
		panic("endpoint must be an absolute URL")
	}
	escapedPath := strings.TrimRight(endpoint.EscapedPath(), "/")
	endpoint.Path = strings.TrimRight(endpoint.Path, "/")
	endpoint.RawPath = escapedPath
	endpoint.RawQuery = ""
	endpoint.Fragment = ""
	return endpoint.String()
}
