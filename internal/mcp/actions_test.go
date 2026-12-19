package mcp

import (
	"context"
	"testing"

	"github.com/amir20/dozzle/internal/auth"
	"github.com/amir20/dozzle/internal/container"
	"github.com/amir20/dozzle/internal/imagecheck"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (s *stubClientService) ContainerAction(_ context.Context, _ container.Container, action container.ContainerAction) error {
	if s.parent == nil {
		return nil
	}
	s.parent.mu.Lock()
	s.parent.actionCalls = append(s.parent.actionCalls, action)
	s.parent.mu.Unlock()
	return s.parent.actionErr
}

func (s *stubClientService) CheckImageUpdate(_ context.Context, c container.Container, force bool) (imagecheck.Result, error) {
	if s.parent == nil {
		return imagecheck.Result{Image: c.Image, Status: imagecheck.StatusUpToDate}, nil
	}
	s.parent.mu.Lock()
	s.parent.checkForces = append(s.parent.checkForces, force)
	s.parent.mu.Unlock()
	if s.parent.checkErr != nil {
		return imagecheck.Result{}, s.parent.checkErr
	}
	if imagecheck.Skipped(c.Labels) {
		return imagecheck.Result{Image: c.Image, Status: imagecheck.StatusSkipped}, nil
	}
	if result, ok := s.parent.checkResults[c.ID]; ok {
		return result, nil
	}
	return s.parent.checkResult, nil
}

func TestActionToolsRegisteredOnlyWithFlag(t *testing.T) {
	toolNames := func(t *testing.T, s *Server) map[string]*mcp.ToolAnnotations {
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

	off := toolNames(t, NewServer(&mockHostService{}, nil, "test"))
	assert.NotContains(t, off, "start_container")
	assert.NotContains(t, off, "stop_container")
	assert.NotContains(t, off, "restart_container")
	assert.NotContains(t, off, "check_image_updates")
	assert.Len(t, off, 5)

	on := toolNames(t, NewServer(&mockHostService{}, nil, "test", WithActions(true)))
	assert.Contains(t, on, "start_container")
	assert.Contains(t, on, "stop_container")
	assert.Contains(t, on, "restart_container")
	require.NotNil(t, on["start_container"].DestructiveHint)
	assert.False(t, *on["start_container"].DestructiveHint)
	require.NotNil(t, on["stop_container"].DestructiveHint)
	assert.True(t, *on["stop_container"].DestructiveHint)
	require.NotNil(t, on["restart_container"].DestructiveHint)
	assert.True(t, *on["restart_container"].DestructiveHint)
	assert.False(t, on["start_container"].ReadOnlyHint)
}

func TestMcpManagedLabel(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{name: "missing", labels: nil, want: false},
		{name: "empty value", labels: map[string]string{ManagedLabel: ""}, want: true},
		{name: "true", labels: map[string]string{ManagedLabel: "true"}, want: true},
		{name: "yes", labels: map[string]string{ManagedLabel: "yes"}, want: true},
		{name: "false", labels: map[string]string{ManagedLabel: "false"}, want: false},
		{name: "upper FALSE", labels: map[string]string{ManagedLabel: " FALSE "}, want: false},
		{name: "0", labels: map[string]string{ManagedLabel: "0"}, want: false},
		{name: "no", labels: map[string]string{ManagedLabel: "no"}, want: false},
		{name: "off", labels: map[string]string{ManagedLabel: "Off"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, mcpManaged(tt.labels))
		})
	}
}

func actionResult(t *testing.T, s *Server, ctx context.Context, action container.ContainerAction, ref string) (string, bool) {
	t.Helper()
	result, _, err := s.performContainerAction(ctx, action, &containerActionParams{ContainerID: ref})
	require.NoError(t, err)
	return result.Content[0].(*mcp.TextContent).Text, result.IsError
}

func TestActionToolsLabelAllowList(t *testing.T) {
	svc := &mockHostService{
		containers: []container.Container{
			{ID: "abc123", Name: "managed", Host: "local", Labels: map[string]string{ManagedLabel: "true"}},
			{ID: "def456", Name: "unlabelled", Host: "local"},
			{ID: "ghi789", Name: "opted-out", Host: "local", Labels: map[string]string{ManagedLabel: "off"}},
		},
	}
	s := NewServer(svc, nil, "test", WithActions(true))
	ctx := context.Background()

	text, isErr := actionResult(t, s, ctx, container.Stop, "managed")
	assert.False(t, isErr, text)
	require.Len(t, svc.actionCalls, 1)
	assert.Equal(t, container.Stop, svc.actionCalls[0])

	text, isErr = actionResult(t, s, ctx, container.Stop, "unlabelled")
	assert.True(t, isErr)
	assert.Contains(t, text, ManagedLabel)

	text, isErr = actionResult(t, s, ctx, container.Stop, "opted-out")
	assert.True(t, isErr)
	assert.Contains(t, text, ManagedLabel)

	assert.Len(t, svc.actionCalls, 1, "refused actions must never reach Docker")
}

func TestActionToolsAuthorization(t *testing.T) {
	managed := container.Container{
		ID: "abc123", Name: "managed", Host: "local",
		Labels: map[string]string{ManagedLabel: "true", "team": "ops"},
	}

	t.Run("user without actions role is refused", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		s := NewServer(svc, nil, "test", WithActions(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "viewer", Roles: auth.Download})

		text, isErr := actionResult(t, s, ctx, container.Stop, "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "not permitted")
		assert.Empty(t, svc.actionCalls)
	})

	t.Run("user with actions role is allowed", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		s := NewServer(svc, nil, "test", WithActions(true))
		ctx := auth.WithUser(context.Background(), auth.User{Username: "ops", Roles: auth.Actions})

		text, isErr := actionResult(t, s, ctx, container.Stop, "abc123")
		assert.False(t, isErr, text)
		assert.Len(t, svc.actionCalls, 1)
	})

	t.Run("action_filters mismatch is refused", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		s := NewServer(svc, nil, "test", WithActions(true))
		ctx := auth.WithUser(context.Background(), auth.User{
			Username:     "ops",
			Roles:        auth.Actions,
			ActionLabels: container.ContainerLabels{"label": {"team=dev"}},
		})

		text, isErr := actionResult(t, s, ctx, container.Stop, "abc123")
		assert.True(t, isErr)
		assert.Contains(t, text, "can't run actions")
		assert.Empty(t, svc.actionCalls)
	})

	t.Run("action_filters match is allowed", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		s := NewServer(svc, nil, "test", WithActions(true))
		ctx := auth.WithUser(context.Background(), auth.User{
			Username:     "ops",
			Roles:        auth.Actions,
			ActionLabels: container.ContainerLabels{"label": {"team=ops"}},
		})

		text, isErr := actionResult(t, s, ctx, container.Stop, "abc123")
		assert.False(t, isErr, text)
		assert.Len(t, svc.actionCalls, 1)
	})

	t.Run("headless caller uses the server filter and still needs the label", func(t *testing.T) {
		svc := &mockHostService{containers: []container.Container{managed}}
		global := container.ContainerLabels{"label": {"team=ops"}}
		s := NewServer(svc, global, "test", WithActions(true))

		text, isErr := actionResult(t, s, context.Background(), container.Stop, "abc123")
		assert.False(t, isErr, text)
		assert.Equal(t, global, svc.gotLabels)
		assert.Len(t, svc.actionCalls, 1)
	})
}

func TestActionToolsSwarmTasks(t *testing.T) {
	svc := &mockHostService{containers: []container.Container{{
		ID: "abc123", Name: "task", Host: "local",
		Labels: map[string]string{
			ManagedLabel:                  "true",
			container.SwarmServiceIDLabel: "svc1",
		},
	}}}
	s := NewServer(svc, nil, "test", WithActions(true))

	for _, action := range []container.ContainerAction{container.Start, container.Restart} {
		text, isErr := actionResult(t, s, context.Background(), action, "task")
		assert.True(t, isErr, "expected %s to be refused", action)
		assert.Contains(t, text, "swarm")
	}
	assert.Empty(t, svc.actionCalls)

	text, isErr := actionResult(t, s, context.Background(), container.Stop, "task")
	assert.False(t, isErr, text)
	assert.Equal(t, []container.ContainerAction{container.Stop}, svc.actionCalls)
}

func TestActionToolsRefuseAmbiguousName(t *testing.T) {
	svc := &mockHostService{containers: []container.Container{
		{ID: "aaa111", Name: "web-1", Host: "local", State: "exited", Labels: map[string]string{ManagedLabel: "true"}},
		{ID: "bbb222", Name: "web-2", Host: "local", State: "exited", Labels: map[string]string{ManagedLabel: "true"}},
	}}
	s := NewServer(svc, nil, "test", WithActions(true))

	text, isErr := actionResult(t, s, context.Background(), container.Stop, "web")
	assert.True(t, isErr)
	assert.Contains(t, text, "ambiguous")
	assert.Empty(t, svc.actionCalls)

	// A unique substring match is still a guess, so it is refused too.
	svc.containers = svc.containers[:1]
	svc.containers[0].Name = "web-1"
	svc.containers[0].Labels = map[string]string{ManagedLabel: "true"}
	text, isErr = actionResult(t, s, context.Background(), container.Stop, "web")
	assert.True(t, isErr)
	assert.Contains(t, text, "ambiguous")
	assert.Empty(t, svc.actionCalls)
}
