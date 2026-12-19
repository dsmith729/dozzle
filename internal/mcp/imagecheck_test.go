package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/amir20/dozzle/internal/auth"
	"github.com/amir20/dozzle/internal/container"
	"github.com/amir20/dozzle/internal/imagecheck"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageCheckToolRegistration(t *testing.T) {
	list := func(s *Server) map[string]*mcp.ToolAnnotations {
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

	assert.NotContains(t, list(NewServer(&mockHostService{}, nil, "test")), "check_image_updates")
	assert.NotContains(t, list(NewServer(&mockHostService{}, nil, "test", WithImageCheck(imagecheck.ModeOff))), "check_image_updates")
	// The mode alone does not register the tool: --mcp-image-updates must opt in.
	assert.NotContains(t, list(NewServer(&mockHostService{}, nil, "test", WithImageCheck(imagecheck.ModeAutomatic))), "check_image_updates")
	assert.NotContains(t, list(NewServer(&mockHostService{}, nil, "test", WithImageCheck(imagecheck.ModeAutomatic), WithImageUpdates(false))), "check_image_updates")
	assert.NotContains(t, list(NewServer(&mockHostService{}, nil, "test", WithImageCheck(imagecheck.ModeOff), WithImageUpdates(true))), "check_image_updates")

	for _, mode := range []imagecheck.Mode{imagecheck.ModeAutomatic, imagecheck.ModeManual} {
		tools := list(NewServer(&mockHostService{}, nil, "test", WithImageCheck(mode), WithImageUpdates(true)))
		require.Contains(t, tools, "check_image_updates")
		assert.True(t, tools["check_image_updates"].ReadOnlyHint)
	}
}

func TestImageCheckToolDisabledWithoutFlag(t *testing.T) {
	s := NewServer(&mockHostService{}, nil, "test", WithImageCheck(imagecheck.ModeAutomatic))
	result, _, err := s.handleCheckImageUpdates(context.Background(), nil, &checkImageUpdatesParams{})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "disabled")
}

type imageCheckResponse struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Image          string `json:"image"`
	Status         string `json:"status"`
	Reason         string `json:"reason"`
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
}

func checkImageUpdates(t *testing.T, s *Server, ctx context.Context, params *checkImageUpdatesParams) ([]imageCheckResponse, string, bool) {
	t.Helper()
	result, _, err := s.handleCheckImageUpdates(ctx, nil, params)
	require.NoError(t, err)
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		return nil, text, true
	}
	var out []imageCheckResponse
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	return out, text, false
}

func newImageCheckServer(mode imagecheck.Mode) (*mockHostService, *Server) {
	svc := &mockHostService{
		containers: []container.Container{
			{ID: "aaa111", Name: "web", Host: "local", Image: "nginx:latest", State: "running", Labels: map[string]string{"dev.dozzle.update": "auto"}},
			{ID: "bbb222", Name: "db", Host: "remote", Image: "postgres:16", State: "running"},
			{ID: "ccc333", Name: "pinned", Host: "local", Image: "nginx:latest", State: "running", Labels: map[string]string{"dev.dozzle.update": "off"}},
			{ID: "ddd444", Name: "gone", Host: "local", Image: "nginx:latest", State: "deleted"},
		},
		hosts: []container.Host{
			{ID: "local", Name: "Titan"},
			{ID: "remote", Name: "Atlas"},
		},
		checkResults: map[string]imagecheck.Result{
			"aaa111": {Image: "nginx:latest", Status: imagecheck.StatusUpdateAvailable, CurrentVersion: "1.0", LatestVersion: "1.1"},
			"bbb222": {Image: "postgres:16", Status: imagecheck.StatusUpToDate},
		},
	}
	return svc, NewServer(svc, nil, "test", WithImageCheck(mode), WithImageUpdates(true))
}

func TestCheckImageUpdatesReturnsStatuses(t *testing.T) {
	for _, mode := range []imagecheck.Mode{imagecheck.ModeAutomatic, imagecheck.ModeManual} {
		t.Run(string(mode), func(t *testing.T) {
			_, s := newImageCheckServer(mode)
			out, text, isErr := checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{})
			require.False(t, isErr, text)
			require.Len(t, out, 3, "deleted containers are not checked")

			byName := map[string]imageCheckResponse{}
			for _, entry := range out {
				byName[entry.Name] = entry
			}
			assert.Equal(t, "update-available", byName["web"].Status)
			assert.Equal(t, "1.0", byName["web"].CurrentVersion)
			assert.Equal(t, "1.1", byName["web"].LatestVersion)
			assert.Equal(t, "up-to-date", byName["db"].Status)
			assert.Equal(t, "skipped", byName["pinned"].Status, "dev.dozzle.update=off is respected")
		})
	}
}

func TestCheckImageUpdatesFilters(t *testing.T) {
	tests := []struct {
		name   string
		params checkImageUpdatesParams
		want   []string
	}{
		{name: "host by id", params: checkImageUpdatesParams{Host: "remote"}, want: []string{"db"}},
		{name: "host by name", params: checkImageUpdatesParams{Host: "Titan"}, want: []string{"web", "pinned"}},
		{name: "name", params: checkImageUpdatesParams{Name: "WE"}, want: []string{"web"}},
		{name: "image", params: checkImageUpdatesParams{Image: "postgres"}, want: []string{"db"}},
		{name: "container id", params: checkImageUpdatesParams{ContainerID: "bbb222"}, want: []string{"db"}},
		{name: "only updates", params: checkImageUpdatesParams{OnlyUpdates: true}, want: []string{"web"}},
		{name: "container id with non-matching name", params: checkImageUpdatesParams{ContainerID: "bbb222", Name: "web"}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s := newImageCheckServer(imagecheck.ModeAutomatic)
			out, text, isErr := checkImageUpdates(t, s, context.Background(), &tt.params)
			require.False(t, isErr, text)
			got := make([]string, 0, len(out))
			for _, entry := range out {
				got = append(got, entry.Name)
			}
			if tt.want == nil {
				assert.Empty(t, got)
			} else {
				assert.ElementsMatch(t, tt.want, got)
			}
		})
	}
}

func TestCheckImageUpdatesRefreshPassesForce(t *testing.T) {
	svc, s := newImageCheckServer(imagecheck.ModeManual)

	_, text, isErr := checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{ContainerID: "aaa111"})
	require.False(t, isErr, text)
	require.Len(t, svc.checkForces, 1)
	assert.False(t, svc.checkForces[0])

	svc.checkForces = nil
	_, text, isErr = checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{ContainerID: "aaa111", Refresh: true})
	require.False(t, isErr, text)
	require.Len(t, svc.checkForces, 1)
	assert.True(t, svc.checkForces[0])
}

func TestCheckImageUpdatesNotFoundAndError(t *testing.T) {
	svc, s := newImageCheckServer(imagecheck.ModeAutomatic)

	_, text, isErr := checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{ContainerID: "nope"})
	assert.True(t, isErr)
	assert.Contains(t, text, "not found")

	svc.checkErr = assert.AnError
	out, text, isErr := checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{ContainerID: "aaa111"})
	require.False(t, isErr, text)
	require.Len(t, out, 1)
	assert.Equal(t, "unknown", out[0].Status)
	assert.Contains(t, out[0].Reason, assert.AnError.Error())
}

func TestCheckImageUpdatesUsesCallerFilterAndIsIndependentOfActions(t *testing.T) {
	svc := &mockHostService{
		containers: []container.Container{{ID: "aaa111", Name: "web", Host: "local", Image: "nginx:latest", State: "running"}},
		checkResults: map[string]imagecheck.Result{
			"aaa111": {Image: "nginx:latest", Status: imagecheck.StatusUpToDate},
		},
	}
	global := container.ContainerLabels{"label": {"team=ops"}}
	userLabels := container.ContainerLabels{"label": {"team=dev"}}
	s := NewServer(svc, global, "test", WithImageCheck(imagecheck.ModeAutomatic), WithImageUpdates(true))

	_, text, isErr := checkImageUpdates(t, s, context.Background(), &checkImageUpdatesParams{})
	require.False(t, isErr, text)
	assert.Equal(t, global, svc.listLabels)

	ctx := auth.WithUser(context.Background(), auth.User{Username: "dev", ContainerLabels: userLabels})
	_, text, isErr = checkImageUpdates(t, s, ctx, &checkImageUpdatesParams{})
	require.False(t, isErr, text)
	assert.Equal(t, userLabels, svc.listLabels)
}
