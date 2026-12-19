package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/amir20/dozzle/internal/analytics"
	"github.com/amir20/dozzle/internal/auth"
	"github.com/amir20/dozzle/internal/container"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog/log"
)

// ManagedLabel is the opt-in label a container must carry before an MCP
// client may start, stop or restart it. Its value may be anything except one
// of the opt-out values below.
const ManagedLabel = "dev.dozzle.mcp-managed"

type containerActionParams struct {
	Host        string `json:"host,omitempty" jsonschema:"The host ID or name where the container is running. Optional: leave it out to search every host."`
	ContainerID string `json:"container_id" jsonschema:"The container ID, short ID or name to act on. Use list_containers to find this."`
}

func (s *Server) registerActionTools() {
	destructive := true
	additive := false
	annotations := func(destructiveHint *bool) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: destructiveHint}
	}

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "start_container",
		Description: "Start a stopped Docker container. Only containers labelled " + ManagedLabel + " can be acted on. Swarm service tasks cannot be started, restart the service instead.",
		Annotations: annotations(&additive),
	}, s.actionHandler(container.Start))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "stop_container",
		Description: "Stop a running Docker container. Only containers labelled " + ManagedLabel + " can be acted on.",
		Annotations: annotations(&destructive),
	}, s.actionHandler(container.Stop))

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "restart_container",
		Description: "Restart a Docker container. Only containers labelled " + ManagedLabel + " can be acted on. Swarm service tasks cannot be restarted, restart the service instead.",
		Annotations: annotations(&destructive),
	}, s.actionHandler(container.Restart))
}

func (s *Server) actionHandler(action container.ContainerAction) mcp.ToolHandlerFor[*containerActionParams, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, params *containerActionParams) (*mcp.CallToolResult, any, error) {
		return s.performContainerAction(ctx, action, params)
	}
}

// mcpManaged reports whether labels opt a container in to MCP actions. The
// label must be present, and its value may not be one of the opt-out values.
// An empty value counts as opted in.
func mcpManaged(labels map[string]string) bool {
	value, ok := labels[ManagedLabel]
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0", "no", "off":
		return false
	default:
		return true
	}
}

// namesContainer reports whether ref identifies c by exact name or by id
// prefix. Destructive tools refuse a fuzzy match.
func namesContainer(ref string, c container.Container) bool {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if ref == "" {
		return false
	}
	return ref == strings.ToLower(c.Name) || strings.HasPrefix(strings.ToLower(c.ID), ref)
}

func ambiguityDetail(note string) string {
	if note == "" {
		return ""
	}
	return " (" + note + ")"
}

// performContainerAction runs one start/stop/restart for an MCP caller. Every
// check runs before the Docker call: visibility, role, action_filters and the
// label allow-list.
func (s *Server) performContainerAction(ctx context.Context, action container.ContainerAction, params *containerActionParams) (*mcp.CallToolResult, any, error) {
	user := auth.UserFromContext(ctx)
	// The flag is checked again here: a tool registered before the server was
	// built must still refuse, and DOZZLE_ENABLE_ACTIONS=false is the master
	// kill switch for this tool.
	if !s.actions || !s.actionsAllowed {
		event := log.Warn().Str("action", string(action))
		if user != nil {
			event = event.Str("user", user.Username)
		}
		event.Msg("mcp action refused: actions are disabled for MCP")
		return errorResult("container actions are disabled for MCP"), nil, nil
	}
	if params.ContainerID == "" {
		return errorResult("container_id is required"), nil, nil
	}

	containerSvc, note, errResult := s.findContainer(ctx, params.Host, params.ContainerID)
	if errResult != nil {
		return errResult, nil, nil
	}
	c := containerSvc.Container

	// Acting is irreversible, so never guess between several matches. The
	// read resolver picks one and explains why in note; refuse instead. A
	// unique substring match also comes back without a note, so require the
	// reference to name the container by exact name or id prefix.
	if note != "" || !namesContainer(params.ContainerID, c) {
		return errorResult(fmt.Sprintf("container %q is ambiguous; pass an exact container_id%s", params.ContainerID, ambiguityDetail(note))), nil, nil
	}

	if user != nil {
		if !user.Roles.Has(auth.Actions) {
			log.Warn().Str("action", string(action)).Str("user", user.Username).Str("container", c.Name).Str("host", c.Host).Msg("mcp action refused: user lacks actions role")
			return errorResult("your account is not permitted to perform container actions"), nil, nil
		}
		if user.ActionLabels.Exists() && !container.MatchesLabelFilter(c.Labels, user.ActionLabels) {
			log.Warn().Str("action", string(action)).Str("user", user.Username).Str("container", c.Name).Str("host", c.Host).Msg("mcp action refused: container is outside the user's action_filters")
			return errorResult("your account can't run actions on this container"), nil, nil
		}
	}

	if !mcpManaged(c.Labels) {
		event := log.Warn().Str("action", string(action)).Str("container", c.Name).Str("host", c.Host)
		if user != nil {
			event = event.Str("user", user.Username)
		}
		event.Msg("mcp action refused: container is not labelled " + ManagedLabel)
		return errorResult(fmt.Sprintf("container %q is not labelled %s; MCP actions only act on opt-in containers", c.Name, ManagedLabel)), nil, nil
	}

	if err := containerSvc.Action(ctx, action); err != nil {
		if errors.Is(err, container.ErrSwarmTask) {
			log.Warn().Str("action", string(action)).Str("container", c.Name).Str("host", c.Host).Msg("mcp action refused: swarm task")
			return errorResult(err.Error()), nil, nil
		}
		log.Error().Err(err).Str("action", string(action)).Str("host", c.Host).Str("container", c.Name).Msg("error while trying to perform container action")
		return errorResult(fmt.Sprintf("failed to %s container %q: %v", action, c.Name, err)), nil, nil
	}

	analytics.Count("action." + string(action))
	event := log.Info().Str("action", string(action)).Str("container", c.Name).Str("host", c.Host)
	if user != nil {
		event = event.Str("user", user.Username)
	}
	event.Msg("container action performed")

	data, err := json.Marshal(struct {
		Action      string `json:"action"`
		ContainerID string `json:"container_id"`
		Container   string `json:"container"`
		Host        string `json:"host"`
		Status      string `json:"status"`
	}{string(action), c.ID, c.Name, c.Host, "ok"})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal action result: %w", err)
	}
	return textResult(string(data)), nil, nil
}
