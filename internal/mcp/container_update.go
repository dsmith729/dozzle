package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/amir20/dozzle/internal/analytics"
	"github.com/amir20/dozzle/internal/auth"
	"github.com/amir20/dozzle/internal/container"
	"github.com/amir20/dozzle/internal/container/docker/swap"
	"github.com/amir20/dozzle/internal/imagecheck"
	"github.com/amir20/dozzle/internal/updatepolicy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog/log"
)

// MCPUpdatesLabel is the strict opt-in label a container must carry before an
// MCP client may update it. Unlike ManagedLabel, absence refuses.
const MCPUpdatesLabel = "dev.dozzle.mcp.updates"

// containerUpdateTimeout accommodates the image pull and the healthcheck
// watch-and-rollback of a replacement, matching the bulk update bound.
const containerUpdateTimeout = 20 * time.Minute

type containerUpdateParams struct {
	Host        string `json:"host,omitempty" jsonschema:"The host ID or name where the container is running. Optional: leave it out to search every host."`
	ContainerID string `json:"container_id" jsonschema:"The container ID, short ID or name to update. Use list_containers to find this."`
}

type containerUpdateResult struct {
	Action      string `json:"action"`
	ContainerID string `json:"container_id"`
	Container   string `json:"container"`
	Host        string `json:"host"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
}

func (s *Server) registerContainerUpdateTool() {
	destructive := true
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "update_container",
		Description: "Pull the latest image for a running container and recreate it on the new image, " +
			"rolling back if the replacement does not stay up. Only containers labelled " + MCPUpdatesLabel +
			" can be updated. Refuses containers labelled dev.dozzle.update=off, stopped, unhealthy, " +
			"digest-pinned or locally built containers, and Swarm tasks.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &destructive},
	}, s.handleUpdateContainer)
}

// mcpUpdatesAllowed reports whether labels strictly opt a container in to MCP
// updates. The label must be present; false, 0, no and off refuse, and an empty
// value counts as opted in, matching mcpManaged.
func mcpUpdatesAllowed(labels map[string]string) bool {
	value, ok := labels[MCPUpdatesLabel]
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

func updateOff(labels map[string]string) bool {
	policy, ok := updatepolicy.FromLabels(labels)
	return ok && policy == updatepolicy.Off
}

func logUpdateRefusal(user *auth.User, containerName, host, msg string) {
	event := log.Warn().Str("action", "update")
	if containerName != "" {
		event = event.Str("container", containerName)
	}
	if host != "" {
		event = event.Str("host", host)
	}
	if user != nil {
		event = event.Str("user", user.Username)
	}
	event.Msg(msg)
}

// handleUpdateContainer runs Dozzle's existing image update flow (pull, swap,
// verify, rollback) for one container. Every check runs before the update
// starts, and the tool's own flag plus the master switches are checked here
// again so a registered tool cannot outlive its configuration.
func (s *Server) handleUpdateContainer(ctx context.Context, _ *mcp.CallToolRequest, params *containerUpdateParams) (*mcp.CallToolResult, any, error) {
	user := auth.UserFromContext(ctx)
	if !s.containerUpdates || !s.actionsAllowed || !s.imageCheck.Allows(true) {
		logUpdateRefusal(user, "", "", "mcp action refused: container updates are disabled for MCP")
		return errorResult("container updates are disabled for MCP"), nil, nil
	}
	if params.ContainerID == "" {
		logUpdateRefusal(user, "", "", "mcp action refused: container_id is required")
		return errorResult("container_id is required"), nil, nil
	}

	containerSvc, note, errResult := s.findContainer(ctx, params.Host, params.ContainerID)
	if errResult != nil {
		logUpdateRefusal(user, params.ContainerID, params.Host, "mcp action refused: container not found")
		return errResult, nil, nil
	}
	c := containerSvc.Container

	// Destructive, so never guess between matches: exact name or id prefix only.
	if note != "" || !namesContainer(params.ContainerID, c) {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: ambiguous container reference")
		return errorResult(fmt.Sprintf("container %q is ambiguous; pass an exact container_id%s", params.ContainerID, ambiguityDetail(note))), nil, nil
	}
	if user != nil {
		if !user.Roles.Has(auth.Actions) {
			logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: user lacks actions role")
			return errorResult("your account is not permitted to update containers"), nil, nil
		}
		if user.ActionLabels.Exists() && !container.MatchesLabelFilter(c.Labels, user.ActionLabels) {
			logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container is outside the user's action_filters")
			return errorResult("your account can't run actions on this container"), nil, nil
		}
	}

	// Hard opt-out: always refuse a container that opted out of updates.
	if updateOff(c.Labels) {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container is labelled dev.dozzle.update=off")
		return errorResult(fmt.Sprintf("container %q is opted out of updates (label %s=off)", c.Name, updatepolicy.Label)), nil, nil
	}
	if updatepolicy.CheckOnly(c.Labels) {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container updates are check-only")
		return errorResult(container.ErrCheckOnly.Error()), nil, nil
	}

	// Strict opt-in: without dev.dozzle.mcp.updates nothing is updated.
	if !mcpUpdatesAllowed(c.Labels) {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container is not labelled "+MCPUpdatesLabel)
		return errorResult(fmt.Sprintf("container %q is not opted in to MCP updates; label it %s=true", c.Name, MCPUpdatesLabel)), nil, nil
	}

	if c.Labels[container.SwarmServiceIDLabel] != "" || c.Labels[container.SwarmServiceNameLabel] != "" {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: swarm task")
		return errorResult(container.ErrSwarmTask.Error()), nil, nil
	}

	if c.State != "running" {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container is not running")
		return errorResult(container.ErrNotRunning.Error()), nil, nil
	}
	if c.Health == "unhealthy" {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: container is unhealthy")
		return errorResult(fmt.Sprintf("container %q is unhealthy; fix its healthcheck before updating", c.Name)), nil, nil
	}
	if swap.IsImageID(c.Image) {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: locally built image")
		return errorResult(fmt.Sprintf("container %q runs a locally built image (%s); it has no registry tag to update", c.Name, c.Image)), nil, nil
	}
	if strings.Contains(c.Image, "@") {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: digest-pinned image")
		return errorResult(fmt.Sprintf("container %q runs a digest-pinned image (%s); it cannot be updated by tag", c.Name, c.Image)), nil, nil
	}
	if ref, err := imagecheck.ParseReference(c.Image); err != nil {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: image reference is invalid")
		return errorResult(fmt.Sprintf("container %q has an image reference that cannot be updated: %v", c.Name, err)), nil, nil
	} else if ref.Pinned() {
		logUpdateRefusal(user, c.Name, c.Host, "mcp action refused: digest-pinned image")
		return errorResult(fmt.Sprintf("container %q runs a digest-pinned image (%s); it cannot be updated by tag", c.Name, c.Image)), nil, nil
	}

	analytics.Count("action.update")

	updateCtx, cancel := context.WithTimeout(ctx, containerUpdateTimeout)
	defer cancel()

	progressCh := make(chan container.UpdateProgress, 50)
	errCh := make(chan error, 1)
	var updated bool
	go func() {
		var err error
		updated, err = containerSvc.Update(updateCtx, container.UpdateSourceDozzle, progressCh)
		errCh <- err
	}()

	lastStatus := ""
	lastError := ""
	for progress := range progressCh {
		if progress.Status != "" {
			lastStatus = progress.Status
		}
		if progress.Error != "" {
			lastError = progress.Error
		}
	}
	updateErr := <-errCh

	result := containerUpdateResult{
		Action:      "update",
		ContainerID: c.ID,
		Container:   c.Name,
		Host:        c.Host,
	}
	switch {
	case updateErr != nil && lastStatus == container.UpdateRolledBack:
		result.Status = "rolled-back"
		result.Reason = lastError
		if result.Reason == "" {
			result.Reason = updateErr.Error()
		}
	case updateErr != nil && updated && lastStatus != container.UpdateRolledBack:
		// The replacement committed and then a follow-up step failed (for
		// example rejoining containers on the old network namespace). The
		// container was updated; keep that outcome and report the error.
		result.Status = "updated"
		result.Reason = updateErr.Error()
	case updateErr != nil:
		result.Status = "error"
		result.Reason = updateErr.Error()
	case lastStatus == container.UpdateDone || updated:
		result.Status = "updated"
	case lastStatus == container.UpdateRolledBack:
		result.Status = "rolled-back"
		result.Reason = lastError
	default:
		result.Status = "up-to-date"
	}

	event := log.With().Str("action", "update").Str("container", c.Name).Str("host", c.Host).Logger()
	if user != nil {
		event = event.With().Str("user", user.Username).Logger()
	}
	switch result.Status {
	case "updated", "up-to-date":
		if result.Reason != "" {
			event.Warn().Str("status", result.Status).Str("reason", result.Reason).Msg("container update completed with errors")
		} else {
			event.Info().Str("status", result.Status).Msg("container update performed")
		}
	case "rolled-back":
		event.Warn().Str("status", result.Status).Str("reason", result.Reason).Msg("container update rolled back")
	default:
		event.Error().Str("status", result.Status).Str("reason", result.Reason).Msg("container update failed")
	}

	data, err := json.Marshal(result)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal update result: %w", err)
	}
	if result.Status == "updated" || result.Status == "up-to-date" {
		return textResult(string(data)), nil, nil
	}
	return errorResult(string(data)), nil, nil
}
