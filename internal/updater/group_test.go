package updater

import (
	"testing"

	"github.com/fanuelsen/repull/internal/engine"
)

func TestGroupByComposeService(t *testing.T) {
	tests := []struct {
		name       string
		containers []engine.Container
		wantGroups int
		wantKeys   []string
	}{
		{
			name:       "empty list",
			containers: []engine.Container{},
			wantGroups: 0,
			wantKeys:   []string{},
		},
		{
			name: "compose containers same service",
			containers: []engine.Container{
				{
					ID: "abc123",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
							ComposeServiceLabel: "web",
						},
					},
				},
				{
					ID: "def456",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
							ComposeServiceLabel: "web",
						},
					},
				},
			},
			wantGroups: 1,
			wantKeys:   []string{"myapp:web"},
		},
		{
			name: "compose containers different services",
			containers: []engine.Container{
				{
					ID: "abc123",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
							ComposeServiceLabel: "web",
						},
					},
				},
				{
					ID: "def456",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
							ComposeServiceLabel: "db",
						},
					},
				},
			},
			wantGroups: 2,
			wantKeys:   []string{"myapp:web", "myapp:db"},
		},
		{
			name: "standalone containers",
			containers: []engine.Container{
				{
					ID: "abc123",
					Config: engine.ContainerConfig{
						Labels: map[string]string{},
					},
				},
				{
					ID: "def456",
					Config: engine.ContainerConfig{
						Labels: map[string]string{},
					},
				},
			},
			wantGroups: 2,
			wantKeys:   []string{"standalone:abc123", "standalone:def456"},
		},
		{
			name: "mixed compose and standalone",
			containers: []engine.Container{
				{
					ID: "abc123",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
							ComposeServiceLabel: "web",
						},
					},
				},
				{
					ID: "def456",
					Config: engine.ContainerConfig{
						Labels: map[string]string{},
					},
				},
			},
			wantGroups: 2,
			wantKeys:   []string{"myapp:web", "standalone:def456"},
		},
		{
			name: "empty config",
			containers: []engine.Container{
				{
					ID:     "abc123",
					Config: engine.ContainerConfig{},
				},
			},
			wantGroups: 1,
			wantKeys:   []string{"standalone:abc123"},
		},
		{
			name: "partial compose labels",
			containers: []engine.Container{
				{
					ID: "abc123",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeProjectLabel: "myapp",
						},
					},
				},
				{
					ID: "def456",
					Config: engine.ContainerConfig{
						Labels: map[string]string{
							ComposeServiceLabel: "web",
						},
					},
				},
			},
			wantGroups: 2,
			wantKeys:   []string{"standalone:abc123", "standalone:def456"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups := GroupByComposeService(tt.containers)

			if len(groups) != tt.wantGroups {
				t.Errorf("GroupByComposeService() returned %d groups, want %d", len(groups), tt.wantGroups)
			}

			for _, key := range tt.wantKeys {
				if _, exists := groups[key]; !exists {
					t.Errorf("GroupByComposeService() missing expected key: %s", key)
				}
			}
		})
	}
}

func TestGetGroupKey(t *testing.T) {
	tests := []struct {
		name      string
		container engine.Container
		want      string
	}{
		{
			name: "compose container",
			container: engine.Container{
				ID: "abc123",
				Config: engine.ContainerConfig{
					Labels: map[string]string{
						ComposeProjectLabel: "myapp",
						ComposeServiceLabel: "web",
					},
				},
			},
			want: "myapp:web",
		},
		{
			name: "standalone container",
			container: engine.Container{
				ID: "abc123",
				Config: engine.ContainerConfig{
					Labels: map[string]string{},
				},
			},
			want: "standalone:abc123",
		},
		{
			name: "empty config",
			container: engine.Container{
				ID:     "abc123",
				Config: engine.ContainerConfig{},
			},
			want: "standalone:abc123",
		},
		{
			name: "empty project",
			container: engine.Container{
				ID: "abc123",
				Config: engine.ContainerConfig{
					Labels: map[string]string{
						ComposeProjectLabel: "",
						ComposeServiceLabel: "web",
					},
				},
			},
			want: "standalone:abc123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getGroupKey(tt.container)
			if got != tt.want {
				t.Errorf("getGroupKey() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGroupLabel(t *testing.T) {
	const id = "37cce809a891bf124e7f09bc1f5a6ad2dbd1a367cc6d8df96edf2c914591e7cb"
	tests := []struct {
		name       string
		key        string
		containers []engine.Container
		want       string
	}{
		{"standalone shows the container name", "standalone:" + id, []engine.Container{{ID: id, Name: "/rt-app"}}, "standalone:rt-app"},
		{"standalone without a name keeps the key", "standalone:" + id, []engine.Container{{ID: id}}, "standalone:" + id},
		{"compose key is unchanged", "myapp:web", []engine.Container{{ID: id, Name: "/myapp-web-1"}}, "myapp:web"},
		{"compose project called standalone is unchanged", "standalone:web", []engine.Container{{ID: id, Name: "/x"}}, "standalone:web"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := groupLabel(tt.key, tt.containers); got != tt.want {
				t.Errorf("groupLabel() = %q, want %q", got, tt.want)
			}
		})
	}
}
