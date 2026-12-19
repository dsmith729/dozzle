package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/amir20/dozzle/internal/auth"
	"github.com/amir20/dozzle/internal/container"
	"github.com/amir20/dozzle/internal/imagecheck"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (s *stubClientService) UpdateContainer(_ context.Context, _ container.Container, progressCh chan<- container.UpdateProgress) (bool, error) {
	defer close(progressCh)
	if s.parent == nil {
		return false, nil
	}
	s.parent.mu.Lock()
	s.parent.updateCalls++
	progress := append([]container.UpdateProgress(nil), s.parent.updateProgress...)
	err := s.parent.updateErr
	updated := s.parent.updateUpdated
	s.parent.mu.Unlock()
	for _, p := range progress {
		progressCh <- p
	}
	return updated, err
}

func updateContainerTools(t *testing.T, s *Server) map[string]*mcp.ToolAnnotations {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	_, err := s.mcpServer.Connect(ctx, st, nil)
	require.NoError(t, err)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	require.NoError(t, err)
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	out := map[string]*mcp.ToolAnnotations{}
	for _, tool := range tools.Tools {
		out[tool.Name] = tool.Annotations
	}
	return out
}

func updateResult(t *testing.T, s *Server, ctx context.Context, ref string) (string, bool) {
	t.Helper()
	result, _, err := s.handleUpdateContainer(ctx, nil, &containerUpdateParams{ContainerID: ref})
	require.NoError(t, err)
	return result.Content[0].(*mcp.TextContent).Text, result.IsError
}

func updatableContainer(labels map[string]string) container.Container {
	base := map[string]string{MCPUpdatesLabel: "true"}
	for k, v := range labels {
		base[k] = v
	}
	return container.Container{
		ID:     "abc123",
		Name:   "managed",
		Host:   "local",
		State:  "running",
		Health: "healthy",
		Image:  "alpine:latest",
		Labels: base,
	}
}

func TestUpdateContainerRegistration(t *testing.T) {
	assert.NotContains(t, updateContainerTools(t, NewServer(&mockHostService{}, nil, "test")), "update_container")
	assert.NotContains(t, updateContainerTools(t, NewServer(&mockHostService{}, nil, "test",
		WithContainerUpdates(true))), "update_container", "the image check mode must not be off")
	assert.NotContains(t, updateContainerTools(t, NewServer(&mockHostService{}, nil, "test",
		WithContainerUpdates(true), WithImageCheck(imagecheck.ModeOff))), "update_container")

	tools := updateContainerTools(t, NewServer(&mockHostService{}, nil, "test",
		WithContainerUpdates(true), WithImageCheck(imagecheck.ModeManual)))
	require.Contains(t, tools, "update_container")
	assert.False(t, tools["update_container"].ReadOnlyHint)
	require.NotNil(t, tools["update_container"].DestructiveHint)
	assert.True(t, *tools["update_container"].DestructiveHint)

	// DOZZLE_ENABLE_ACTIONS=false disables it even when every other flag is on.
	assert.NotContains(t, updateContainerTools(t, NewServer(&mockHostService{}, nil, "test",
		WithContainerUpdates(true), WithImageCheck(imagecheck.ModeAutomatic), WithEnableActions(false))), "update_container")
}

func TestUpdateContainerMasterKillSwitches(t *testing.T) {
	svc := &mockHostService{containers: []container.Container{updatableContainer(map[string]string{ManagedLabel: "true"})}}

	t.Run("flag off refuses inside the handler", func(t *testing.T) {
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(false))
		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "disabled")
		assert.Zero(t, svc.updateCalls)
	})

	t.Run("enable-actions false disables actions and update_container", func(t *testing.T) {
		tools := updateContainerTools(t, NewServer(svc, nil, "test",
			WithActions(true), WithContainerUpdates(true), WithImageCheck(imagecheck.ModeAutomatic), WithEnableActions(false)))
		assert.NotContains(t, tools, "start_container")
		assert.NotContains(t, tools, "stop_container")
		assert.NotContains(t, tools, "restart_container")
		assert.NotContains(t, tools, "update_container")

		s := NewServer(svc, nil, "test",
			WithActions(true), WithContainerUpdates(true), WithImageCheck(imagecheck.ModeAutomatic), WithEnableActions(false))
		text, isErr := actionResult(t, s, context.Background(), container.Stop, "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "disabled")
		text, isErr = updateResult(t, s, context.Background(), "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "disabled")
		assert.Empty(t, svc.actionCalls)
		assert.Zero(t, svc.updateCalls)
	})

	t.Run("image check mode off disables check_image_updates and update_container", func(t *testing.T) {
		tools := updateContainerTools(t, NewServer(svc, nil, "test",
			WithImageCheck(imagecheck.ModeOff), WithImageUpdates(true), WithContainerUpdates(true)))
		assert.NotContains(t, tools, "check_image_updates")
		assert.NotContains(t, tools, "update_container")

		s := NewServer(svc, nil, "test",
			WithImageCheck(imagecheck.ModeOff), WithImageUpdates(true), WithContainerUpdates(true))
		result, _, err := s.handleCheckImageUpdates(context.Background(), nil, &checkImageUpdatesParams{})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "disabled")

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "disabled")
		assert.Zero(t, svc.updateCalls)
	})
}

func TestUpdateContainerAuthorization(t *testing.T) {
	managed := updatableContainer(map[string]string{"team": "ops"})
	t.Run("headless caller is allowed and uses the server filter", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}, updateUpdated: true}
		global := container.ContainerLabels{"label": {"team=ops"}}
		s := NewServer(svc, global, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.False(t, isErr, text)
		assert.Equal(t, global, svc.gotLabels)
		assert.Equal(t, 1, svc.updateCalls)
	})

	t.Run("user without actions role is refused", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "viewer", Roles: auth.Download})

		text, isErr := updateResult(t, s, ctx, "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "not permitted")
		assert.Zero(t, svc.updateCalls)
	})

	t.Run("user with actions role is allowed", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}, updateUpdated: true}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "ops", Roles: auth.Actions})

		text, isErr := updateResult(t, s, ctx, "abc123")
		assert.False(t, isErr, text)
		assert.Equal(t, 1, svc.updateCalls)
	})

	t.Run("action_filters mismatch is refused and match is allowed", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}, updateUpdated: true}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		ctx := auth.WithUser(context.Background(), auth.User{
			Username:     "ops",
			Roles:        auth.Actions,
			ActionLabels: container.ContainerLabels{"label": {"team=dev"}},
		})
		text, isErr := updateResult(t, s, ctx, "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "can't run actions")
		assert.Zero(t, svc.updateCalls)

		ctx = auth.WithUser(context.Background(), auth.User{
			Username:     "ops",
			Roles:        auth.Actions,
			ActionLabels: container.ContainerLabels{"label": {"team=ops"}},
		})
		text, isErr = updateResult(t, s, ctx, "abc123")
		assert.False(t, isErr, text)
		assert.Equal(t, 1, svc.updateCalls)
	})
}

func TestUpdateContainerLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "missing opt-in label", labels: map[string]string{}, want: MCPUpdatesLabel},
		{name: "opt-in false", labels: map[string]string{MCPUpdatesLabel: "false"}, want: MCPUpdatesLabel},
		{name: "opt-in 0", labels: map[string]string{MCPUpdatesLabel: "0"}, want: MCPUpdatesLabel},
		{name: "opt-in no", labels: map[string]string{MCPUpdatesLabel: "no"}, want: MCPUpdatesLabel},
		{name: "opt-in off", labels: map[string]string{MCPUpdatesLabel: "off"}, want: MCPUpdatesLabel},
		{name: "update off wins", labels: map[string]string{MCPUpdatesLabel: "true", "dev.dozzle.update": "off"}, want: "dev.dozzle.update=off"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := updatableContainer(nil)
			c.Labels = map[string]string{}
			for k, v := range tt.labels {
				c.Labels[k] = v
			}
			svc := &mockHostService{containers: []container.Container{c}}
			s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

			text, isErr := updateResult(t, s, context.Background(), "abc123")
			assert.True(t, isErr)
			assert.Contains(t, text, tt.want)
			assert.Zero(t, svc.updateCalls)
		})
	}

	// Empty value counts as opted in.
	c := updatableContainer(nil)
	c.Labels = map[string]string{MCPUpdatesLabel: ""}
	svc := &mockHostService{containers: []container.Container{c}}
	s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))
	text, isErr := updateResult(t, s, context.Background(), "abc123")
	assert.False(t, isErr, text)
	assert.Equal(t, 1, svc.updateCalls)
}

func TestUpdateContainerRefusesUnsupported(t *testing.T) {
	tests := []struct {
		name      string
		container container.Container
		want      string
	}{
		{
			name:      "stopped",
			container: func() container.Container { c := updatableContainer(nil); c.State = "exited"; return c }(),
			want:      "start the container first",
		},
		{
			name:      "unhealthy",
			container: func() container.Container { c := updatableContainer(nil); c.Health = "unhealthy"; return c }(),
			want:      "unhealthy",
		},
		{
			name:      "digest pinned",
			container: func() container.Container { c := updatableContainer(nil); c.Image = "nginx@sha256:abc"; return c }(),
			want:      "digest-pinned",
		},
		{
			name: "locally built",
			container: func() container.Container {
				c := updatableContainer(nil)
				c.Image = "sha256:abcdef1234567890"
				return c
			}(),
			want: "locally built",
		},
		{
			name: "swarm task",
			container: func() container.Container {
				c := updatableContainer(map[string]string{container.SwarmServiceIDLabel: "svc1"})
				return c
			}(),
			want: "swarm",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &mockHostService{containers: []container.Container{tt.container}}
			s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

			text, isErr := updateResult(t, s, context.Background(), tt.container.ID)
			assert.True(t, isErr)
			assert.Contains(t, text, tt.want)
			assert.Zero(t, svc.updateCalls, "refused updates must never reach Docker")
		})
	}

	t.Run("ambiguous and fuzzy references are refused", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{
			{ID: "aaa111", Name: "web-1", Host: "local", State: "running", Image: "alpine:latest", Labels: map[string]string{MCPUpdatesLabel: "true"}},
			{ID: "bbb222", Name: "web-2", Host: "local", State: "running", Image: "alpine:latest", Labels: map[string]string{MCPUpdatesLabel: "true"}},
		}}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "web")
		assert.True(t, isErr)
		assert.Contains(t, text, "ambiguous")
		assert.Zero(t, svc.updateCalls)

		svc.containers = svc.containers[:1]
		text, isErr = updateResult(t, s, context.Background(), "web")
		assert.True(t, isErr)
		assert.Contains(t, text, "ambiguous")
		assert.Zero(t, svc.updateCalls)
	})
}

func TestUpdateContainerOutcomes(t *testing.T) {
	t.Run("updated", func(t *testing.T) {
		svc := &mockHostService{
			containers:    []container.Container{updatableContainer(nil)},
			updateUpdated: true,
			updateProgress: []container.UpdateProgress{
				{Status: container.UpdatePulling},
				{Status: container.UpdateDone, Result: &container.UpdateResult{OldID: "abc123", NewID: "def456"}},
			},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.False(t, isErr, text)
		var got containerUpdateResult
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "update", got.Action)
		assert.Equal(t, "abc123", got.ContainerID)
		assert.Equal(t, "managed", got.Container)
		assert.Equal(t, "local", got.Host)
		assert.Equal(t, "updated", got.Status)
		assert.Equal(t, 1, svc.updateCalls)
	})

	t.Run("up to date", func(t *testing.T) {
		svc := &mockHostService{
			containers:     []container.Container{updatableContainer(nil)},
			updateProgress: []container.UpdateProgress{{Status: container.UpdateUpToDate}},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.False(t, isErr, text)
		var got containerUpdateResult
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "up-to-date", got.Status)
	})

	t.Run("rolled back", func(t *testing.T) {
		svc := &mockHostService{
			containers: []container.Container{updatableContainer(nil)},
			updateErr:  errors.New("update rolled back: replacement is unhealthy"),
			updateProgress: []container.UpdateProgress{
				{Status: container.UpdateRecreating},
				{Status: container.UpdateRolledBack, Error: "replacement is unhealthy"},
			},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.True(t, isErr)
		var got containerUpdateResult
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "rolled-back", got.Status)
		assert.Contains(t, got.Reason, "unhealthy")
	})

	t.Run("updated but follow-up step failed", func(t *testing.T) {
		svc := &mockHostService{
			containers:    []container.Container{updatableContainer(nil)},
			updateUpdated: true,
			updateErr:     errors.New("rejoin dependents failed"),
			updateProgress: []container.UpdateProgress{
				{Status: container.UpdateDone},
				{Status: container.UpdateError, Error: "rejoin dependents failed"},
			},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.False(t, isErr, text)
		var got containerUpdateResult
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "updated", got.Status)
		assert.Contains(t, got.Reason, "rejoin dependents failed")
	})

	t.Run("failed", func(t *testing.T) {
		svc := &mockHostService{
			containers: []container.Container{updatableContainer(nil)},
			updateErr:  errors.New("pull failed"),
			updateProgress: []container.UpdateProgress{
				{Status: container.UpdateError, Error: "pull failed"},
			},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))

		text, isErr := updateResult(t, s, context.Background(), "abc123")
		assert.True(t, isErr)
		var got containerUpdateResult
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "error", got.Status)
		assert.Contains(t, got.Reason, "pull failed")
	})
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&buf)
	t.Cleanup(func() { log.Logger = previous })
	return &buf
}

func TestUpdateContainerAuditLogs(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		buf := captureLogs(t)
		svc := &mockHostService{
			containers:     []container.Container{updatableContainer(nil)},
			updateUpdated:  true,
			updateProgress: []container.UpdateProgress{{Status: container.UpdateDone}},
		}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "ops", Roles: auth.Actions})

		_, isErr := updateResult(t, s, ctx, "abc123")
		require.False(t, isErr)
		out := buf.String()
		for _, field := range []string{`"action":"update"`, `"container":"managed"`, `"host":"local"`, `"user":"ops"`} {
			assert.Contains(t, out, field)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		buf := captureLogs(t)
		svc := &mockHostService{containers: []container.Container{updatableContainer(map[string]string{MCPUpdatesLabel: "false"})}}
		s := NewServer(svc, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithContainerUpdates(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "ops", Roles: auth.Actions})

		_, isErr := updateResult(t, s, ctx, "abc123")
		require.True(t, isErr)
		out := buf.String()
		for _, field := range []string{`"action":"update"`, `"container":"managed"`, `"host":"local"`, `"user":"ops"`} {
			assert.Contains(t, out, field)
		}
		assert.True(t, strings.Contains(out, "mcp action refused"))
	})
}

func TestReleaseNotesURL(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "no labels", labels: nil, want: ""},
		{
			name:   "override wins",
			labels: map[string]string{"dev.dozzle.releases": "https://www.postgresql.org/docs/release/", "org.opencontainers.image.source": "https://github.com/docker-library/postgres"},
			want:   "https://www.postgresql.org/docs/release/",
		},
		{
			name:   "github source",
			labels: map[string]string{"org.opencontainers.image.source": "https://github.com/grafana/grafana"},
			want:   "https://github.com/grafana/grafana/releases",
		},
		{
			name:   "github source with .git",
			labels: map[string]string{"org.opencontainers.image.source": "https://github.com/owner/repo.git"},
			want:   "https://github.com/owner/repo/releases",
		},
		{
			name:   "github source trailing slash",
			labels: map[string]string{"org.opencontainers.image.source": "https://github.com/owner/repo/"},
			want:   "https://github.com/owner/repo/releases",
		},
		{
			name:   "github source deeper path",
			labels: map[string]string{"org.opencontainers.image.source": "https://github.com/owner/repo/tree/main/docker"},
			want:   "https://github.com/owner/repo/releases",
		},
		{
			name:   "legacy vcs url",
			labels: map[string]string{"org.label-schema.vcs-url": "https://github.com/jc21/nginx-proxy-manager.git"},
			want:   "https://github.com/jc21/nginx-proxy-manager/releases",
		},
		{
			name:   "non github source",
			labels: map[string]string{"org.opencontainers.image.source": "https://gitlab.com/owner/repo"},
			want:   "",
		},
		{
			name:   "github source without repo",
			labels: map[string]string{"org.opencontainers.image.source": "https://github.com/owner"},
			want:   "",
		},
		{
			name:   "javascript override rejected",
			labels: map[string]string{"dev.dozzle.releases": "javascript:alert(1)"},
			want:   "",
		},
		{
			name:   "scp style source rejected",
			labels: map[string]string{"org.opencontainers.image.source": "git@github.com:owner/repo.git"},
			want:   "",
		},
		{
			name:   "override with bad scheme falls back to source",
			labels: map[string]string{"dev.dozzle.releases": "ftp://example.com/notes", "org.opencontainers.image.source": "https://github.com/owner/repo"},
			want:   "https://github.com/owner/repo/releases",
		},
		{
			name:   "empty source label falls back to legacy",
			labels: map[string]string{"org.opencontainers.image.source": "", "org.label-schema.vcs-url": "https://github.com/owner/repo.git"},
			want:   "https://github.com/owner/repo/releases",
		},
		{
			name:   "invalid source label does not fall back to legacy",
			labels: map[string]string{"org.opencontainers.image.source": "not a url", "org.label-schema.vcs-url": "https://github.com/owner/repo"},
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, releaseNotesURL(tt.labels))
		})
	}
}

func TestImageUpdateEntryIncludesReleaseNotesURL(t *testing.T) {
	c := container.Container{
		ID:   "abc123",
		Name: "homebridge",
		Host: "local",
		Labels: map[string]string{
			"org.opencontainers.image.source": "https://github.com/homebridge/homebridge",
		},
	}
	entry := newImageUpdateEntry(c, imagecheck.Result{Image: "homebridge/homebridge:latest", Status: imagecheck.StatusUpdateAvailable})
	assert.Equal(t, "https://github.com/homebridge/homebridge/releases", entry.ReleaseNotesURL)

	data, err := json.Marshal(entry)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"releaseNotesUrl":"https://github.com/homebridge/homebridge/releases"`)

	noLabels := newImageUpdateEntry(container.Container{ID: "x", Name: "x", Host: "local"}, imagecheck.Result{})
	assert.Empty(t, noLabels.ReleaseNotesURL)
	data, err = json.Marshal(noLabels)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "releaseNotesUrl")
}
