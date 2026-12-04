package updater

import (
	"testing"

	"github.com/fanuelsen/repull/internal/engine"
)

func TestFilterOptedInContainers(t *testing.T) {
	tests := []struct {
		name       string
		containers []engine.Container
		want       int
	}{
		{
			name:       "empty list",
			containers: []engine.Container{},
			want:       0,
		},
		{
			name: "all opted in",
			containers: []engine.Container{
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{EnableLabel: "true"},
					},
				},
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{EnableLabel: "true"},
					},
				},
			},
			want: 2,
		},
		{
			name: "none opted in",
			containers: []engine.Container{
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{"other": "label"},
					},
				},
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{},
					},
				},
			},
			want: 0,
		},
		{
			name: "mixed",
			containers: []engine.Container{
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{EnableLabel: "true"},
					},
				},
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{EnableLabel: "false"},
					},
				},
				{
					Config: engine.ContainerConfig{
						Labels: map[string]string{"other": "label"},
					},
				},
			},
			want: 1,
		},
		{
			name: "empty config",
			containers: []engine.Container{
				{
					Config: engine.ContainerConfig{},
				},
			},
			want: 0,
		},
		{
			name: "nil labels",
			containers: []engine.Container{
				{
					Config: engine.ContainerConfig{
						Labels: nil,
					},
				},
			},
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FilterOptedInContainers(tt.containers)
			if len(got) != tt.want {
				t.Errorf("FilterOptedInContainers() returned %d containers, want %d", len(got), tt.want)
			}
		})
	}
}

func TestFilterOutdatedContainers(t *testing.T) {
	latestID := "sha256:new123"

	tests := []struct {
		name       string
		containers []engine.Container
		want       int
	}{
		{
			name:       "empty list",
			containers: []engine.Container{},
			want:       0,
		},
		{
			name: "all outdated",
			containers: []engine.Container{
				{ID: "c1", Image: "sha256:old111"},
				{ID: "c2", Image: "sha256:old222"},
			},
			want: 2,
		},
		{
			name: "all up to date",
			containers: []engine.Container{
				{ID: "c1", Image: latestID},
				{ID: "c2", Image: latestID},
			},
			want: 0,
		},
		{
			name: "mixed",
			containers: []engine.Container{
				{ID: "c1", Image: latestID},
				{ID: "c2", Image: "sha256:old111"},
			},
			want: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterOutdatedContainers(tt.containers, latestID)
			if len(got) != tt.want {
				t.Errorf("filterOutdatedContainers() returned %d containers, want %d", len(got), tt.want)
			}
		})
	}
}
