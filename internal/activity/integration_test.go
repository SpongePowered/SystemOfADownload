package activity_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/repository"
	"github.com/spongepowered/systemofadownload/internal/testutil"
)

func setupTestRepo(t *testing.T) repository.Repository {
	t.Helper()
	return repository.NewRepository(testutil.NewPool(t))
}

func seedGroupAndArtifact(t *testing.T, repo repository.Repository, groupID, artifactID string) {
	t.Helper()
	ctx := t.Context()

	err := repo.WithTx(ctx, func(tx repository.Tx) error {
		_, err := tx.CreateGroup(ctx, db.CreateGroupParams{
			MavenID: groupID,
			Name:    groupID,
		})
		if err != nil {
			return err
		}
		_, err = tx.CreateArtifact(ctx, db.CreateArtifactParams{
			GroupID:         groupID,
			ArtifactID:      artifactID,
			Name:            artifactID,
			GitRepositories: []byte("[]"),
		})
		return err
	})
	if err != nil {
		t.Fatalf("failed to seed group and artifact: %v", err)
	}
}

func TestIntegration_StoreNewVersions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	const (
		groupID    = "org.spongepowered"
		artifactID = "spongeapi"
	)

	repo := setupTestRepo(t)
	seedGroupAndArtifact(t, repo, groupID, artifactID)

	act := &activity.VersionSyncActivities{Repo: repo}

	t.Run("stores new versions and returns them", func(t *testing.T) {
		input := activity.StoreNewVersionsInput{
			GroupID:    groupID,
			ArtifactID: artifactID,
			Versions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: artifactID, Version: "8.0.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "7.4.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "7.3.0"},
			},
		}

		got, err := act.StoreNewVersions(t.Context(), input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := &activity.StoreNewVersionsOutput{
			NewVersions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: artifactID, Version: "8.0.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "7.4.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "7.3.0"},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("output diff (-want +got):\n%s", diff)
		}

		// Verify versions are actually in the DB.
		versions, err := repo.ListArtifactVersions(t.Context(), db.ListArtifactVersionsParams{
			GroupID:    groupID,
			ArtifactID: artifactID,
		})
		if err != nil {
			t.Fatalf("failed to list versions: %v", err)
		}
		if len(versions) != 3 {
			t.Fatalf("expected 3 versions in DB, got %d", len(versions))
		}
	})

	t.Run("second call with overlap only returns new versions", func(t *testing.T) {
		input := activity.StoreNewVersionsInput{
			GroupID:    groupID,
			ArtifactID: artifactID,
			Versions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: artifactID, Version: "8.0.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "9.0.0"},
			},
		}

		got, err := act.StoreNewVersions(t.Context(), input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := &activity.StoreNewVersionsOutput{
			NewVersions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: artifactID, Version: "9.0.0"},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("output diff (-want +got):\n%s", diff)
		}
	})

	t.Run("call with all existing versions returns empty", func(t *testing.T) {
		input := activity.StoreNewVersionsInput{
			GroupID:    groupID,
			ArtifactID: artifactID,
			Versions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: artifactID, Version: "8.0.0"},
				{GroupID: groupID, ArtifactID: artifactID, Version: "7.4.0"},
			},
		}

		got, err := act.StoreNewVersions(t.Context(), input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := &activity.StoreNewVersionsOutput{}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("output diff (-want +got):\n%s", diff)
		}
	})

	t.Run("empty input returns immediately", func(t *testing.T) {
		input := activity.StoreNewVersionsInput{
			GroupID:    groupID,
			ArtifactID: artifactID,
			Versions:   nil,
		}

		got, err := act.StoreNewVersions(t.Context(), input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := &activity.StoreNewVersionsOutput{}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("output diff (-want +got):\n%s", diff)
		}
	})

	t.Run("nonexistent artifact returns error", func(t *testing.T) {
		input := activity.StoreNewVersionsInput{
			GroupID:    groupID,
			ArtifactID: "nonexistent",
			Versions: []domain.VersionInfo{
				{GroupID: groupID, ArtifactID: "nonexistent", Version: "1.0.0"},
			},
		}

		_, err := act.StoreNewVersions(t.Context(), input)
		if err == nil {
			t.Fatal("expected error for nonexistent artifact, got nil")
		}
	})
}
