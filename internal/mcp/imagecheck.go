package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/amir20/dozzle/internal/container"
	"github.com/amir20/dozzle/internal/imagecheck"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog/log"
)

// imageCheckTimeout matches the per-container bound the bulk check uses.
const imageCheckTimeout = 30 * time.Second

type checkImageUpdatesParams struct {
	ContainerID string `json:"container_id,omitempty" jsonschema:"Check this one container (ID, short ID or name). Leave out to check every visible container, narrowed by host, name and image."`
	Host        string `json:"host,omitempty" jsonschema:"Only check containers on this host (ID or name)."`
	Name        string `json:"name,omitempty" jsonschema:"Only check containers whose name contains this text, case-insensitive."`
	Image       string `json:"image,omitempty" jsonschema:"Only check containers whose image contains this text, case-insensitive."`
	Refresh     bool   `json:"refresh,omitempty" jsonschema:"Bypass the digest cache and ask the registry now. Defaults to false."`
	OnlyUpdates bool   `json:"only_updates,omitempty" jsonschema:"Return only containers with an update available. Defaults to false."`
}

type imageUpdateEntry struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Host           string            `json:"host"`
	Image          string            `json:"image"`
	Status         imagecheck.Status `json:"status"`
	LocalDigest    string            `json:"localDigest,omitempty"`
	RemoteDigest   string            `json:"remoteDigest,omitempty"`
	CurrentVersion string            `json:"currentVersion,omitempty"`
	LatestVersion  string            `json:"latestVersion,omitempty"`
	VersionReason  string            `json:"versionReason,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	CheckedAt      time.Time         `json:"checkedAt"`
	// ReleaseNotesURL is where to read what changed, read from the container's
	// labels the same way the web UI does: dev.dozzle.releases, or a GitHub
	// repository the image declares as its source.
	ReleaseNotesURL string `json:"releaseNotesUrl,omitempty"`
}

func newImageUpdateEntry(c container.Container, result imagecheck.Result) imageUpdateEntry {
	return imageUpdateEntry{
		ID:              c.ID,
		Name:            c.Name,
		Host:            c.Host,
		Image:           result.Image,
		Status:          result.Status,
		LocalDigest:     result.LocalDigest,
		RemoteDigest:    result.RemoteDigest,
		CurrentVersion:  result.CurrentVersion,
		LatestVersion:   result.LatestVersion,
		VersionReason:   result.VersionReason,
		Reason:          result.Reason,
		CheckedAt:       result.CheckedAt,
		ReleaseNotesURL: releaseNotesURL(c.Labels),
	}
}

// releaseNotesURL mirrors Container.releaseNotesUrl in
// assets/models/Container.ts. dev.dozzle.releases wins; otherwise a GitHub
// source (org.opencontainers.image.source, or the older
// org.label-schema.vcs-url) links to its releases page. It uses only the
// container's labels, so checking stays read-only with no extra requests.
func releaseNotesURL(labels map[string]string) string {
	if override := httpURL(labels["dev.dozzle.releases"]); override != "" {
		return override
	}
	sourceLabel := labels["org.opencontainers.image.source"]
	if sourceLabel == "" {
		sourceLabel = labels["org.label-schema.vcs-url"]
	}
	source := httpURL(sourceLabel)
	if source == "" {
		return ""
	}
	u, err := url.Parse(source)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return ""
	}
	parts := strings.Split(u.Path, "/")
	segments := parts[:0]
	for _, part := range parts {
		if part != "" {
			segments = append(segments, part)
		}
	}
	if len(segments) < 2 {
		return ""
	}
	owner := segments[0]
	repo := strings.TrimSuffix(segments[1], ".git")
	if owner == "" || repo == "" {
		return ""
	}
	return "https://github.com/" + owner + "/" + repo + "/releases"
}

// httpURL accepts only absolute http(s) URLs, so a label cannot smuggle in a
// javascript: link. It returns the trimmed value unchanged, as the UI does.
func httpURL(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	if u.Host == "" {
		return ""
	}
	return raw
}

func (s *Server) registerImageCheckTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "check_image_updates",
		Description: "Check whether a newer image exists for each visible container, using a registry digest lookup for the same tag. Read-only: downloads no layers and updates nothing. Results are cached for 6 hours unless refresh is true.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.handleCheckImageUpdates)
}

// handleCheckImageUpdates checks visible containers (or one named container)
// for a newer image. An MCP call is an explicit check, so it is allowed in
// manual mode too; refresh bypasses the digest cache.
func (s *Server) handleCheckImageUpdates(ctx context.Context, _ *mcp.CallToolRequest, params *checkImageUpdatesParams) (*mcp.CallToolResult, any, error) {
	if !s.imageUpdates || !s.imageCheck.Allows(true) {
		return errorResult("image checks are disabled for MCP"), nil, nil
	}

	hostNames := hostNameMap(s.hostService)
	var updates []container.ImageUpdate

	if params.ContainerID != "" {
		containerSvc, _, errResult := s.findContainer(ctx, params.Host, params.ContainerID)
		if errResult != nil {
			return errResult, nil, nil
		}
		c := containerSvc.Container
		if !matchesImageUpdateFilters(c, params, hostNames) {
			return textResult("[]"), nil, nil
		}

		checkCtx, cancel := context.WithTimeout(ctx, imageCheckTimeout)
		result, err := containerSvc.CheckImageUpdate(checkCtx, params.Refresh)
		cancel()
		if err != nil {
			log.Debug().Err(err).Str("container", c.Name).Msg("image update check failed")
			result = imagecheck.Result{Image: c.Image, Status: imagecheck.StatusUnknown, Reason: err.Error(), CheckedAt: time.Now()}
		}
		updates = []container.ImageUpdate{{Container: c, Service: containerSvc, Result: result}}
	} else {
		containers, errs := s.hostService.ListAllContainers(s.resolveLabels(ctx))
		for _, err := range errs {
			if err != nil {
				log.Debug().Err(err).Msg("image update check: host unavailable")
			}
		}
		targets := make([]container.Container, 0, len(containers))
		for _, c := range containers {
			if matchesImageUpdateFilters(c, params, hostNames) {
				targets = append(targets, c)
			}
		}
		updates = container.CheckImageUpdates(ctx, s.hostService, targets, params.Refresh)
	}

	entries := make([]imageUpdateEntry, 0, len(updates))
	for _, update := range updates {
		if params.OnlyUpdates && !update.Result.UpdateAvailable() {
			continue
		}
		entries = append(entries, newImageUpdateEntry(update.Container, update.Result))
	}

	data, err := json.Marshal(entries)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal image updates: %w", err)
	}
	return textResult(string(data)), nil, nil
}

// matchesImageUpdateFilters applies the optional host, name and image
// filters. Every filter that is set must match.
func matchesImageUpdateFilters(c container.Container, params *checkImageUpdatesParams, hostNames map[string]string) bool {
	if params.Host != "" {
		if !strings.EqualFold(c.Host, params.Host) && !strings.EqualFold(hostNames[c.Host], params.Host) {
			return false
		}
	}
	if params.Name != "" && !containsFold(c.Name, params.Name) {
		return false
	}
	if params.Image != "" && !containsFold(c.Image, params.Image) {
		return false
	}
	return true
}

func containsFold(value, substr string) bool {
	return strings.Contains(strings.ToLower(value), strings.ToLower(strings.TrimSpace(substr)))
}

func hostNameMap(hostService HostService) map[string]string {
	names := make(map[string]string)
	for _, host := range hostService.Hosts() {
		names[host.ID] = host.Name
	}
	return names
}
