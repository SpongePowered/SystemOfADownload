package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/domain"
)

// Not parallel: t.Setenv does not allow it.
func TestNewConfig_IssueRepos(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want []string
	}{
		{
			name: "unset uses the default allowlist",
			env:  "",
			want: domain.DefaultIssueRepoAllowlist().Entries(),
		},
		{
			name: "explicit list",
			env:  "SpongePowered/Sponge, SpongePowered/Mixin",
			want: []string{"SpongePowered/Sponge", "SpongePowered/Mixin"},
		},
		{
			name: "none allows nothing",
			env:  "none",
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// NewConfig exits the process without a build ID.
			t.Setenv("BUILD_ID", "test")
			t.Setenv("ISSUE_REFERENCE_REPOS", tt.env)

			got := NewConfig().IssueRepos.Entries()
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("IssueRepos mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
