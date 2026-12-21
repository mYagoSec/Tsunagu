package metadata

import (
	"context"
	"path/filepath"
	"testing"

	"tsunagu/backend/internal/db"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/titlematch"
)

func cand(id string, names ...string) Candidate {
	c := Candidate{ProviderID: id}
	for _, n := range names {
		c.Names = append(c.Names, titlematch.Name{Text: n})
	}
	return c
}

func TestBestMatch(t *testing.T) {
	cands := []Candidate{
		cand("1", "Berserk"),
		cand("2", "Bleach"),
		cand("3", "Berserk of Gluttony", "Bōshoku no Berserk"),
	}

	got, score := bestMatch([]string{"Berserk"}, cands)
	if got.ProviderID != "1" || score < AutoApplyScore {
		t.Fatalf("exact title should win and auto-apply, got id=%s score=%.2f", got.ProviderID, score)
	}

	if _, score = bestMatch([]string{"One Piece"}, cands); score >= AutoApplyScore {
		t.Errorf("unrelated title should not auto-apply, score=%.2f", score)
	}
}

func TestBestMatchUsesEveryName(t *testing.T) {
	cands := []Candidate{cand("16498", "Attack on Titan", "Shingeki no Kyojin", "進撃の巨人")}
	// The display title matches nothing, but another source calls it by its romaji name.
	got, score := bestMatch([]string{"AoT", "Shingeki no Kyojin (Manga)"}, cands)
	if got.ProviderID != "16498" || score < AutoApplyScore {
		t.Errorf("a source's name should find the entry, got id=%s score=%.2f", got.ProviderID, score)
	}
}

func TestMapStatus(t *testing.T) {
	if mapStatus("RELEASING") != "Ongoing" || mapStatus("FINISHED") != "Completed" {
		t.Error("status map wrong")
	}
	if mapStatus("WHATEVER") != "" {
		t.Error("unknown status should map to empty")
	}
}

func TestCleanDescription(t *testing.T) {
	in := "A <i>hero</i> rises.<br><br>Then falls.<br>The end."
	want := "A hero rises.\n\nThen falls.\nThe end."
	if got := cleanDescription(in); got != want {
		t.Errorf("cleanDescription = %q, want %q", got, want)
	}
}


func TestApplyCandidateRefreshesMetadataDerivedCoverWithoutDiscardingImportedOrExplicitCovers(t *testing.T) {
	const previous = "https://metadata.example/old-cover.jpg"
	const current = "https://metadata.example/new-cover.jpg"

	cases := []struct {
		name             string
		coverPath        string
		localCover       string
		coverOverride    string
		wantCoverPath    string
		wantLocalCover   string
	}{
		{
			name:           "replaceable backend cache is invalidated",
			localCover:     "covers/101.jpg",
			wantCoverPath:  current,
		},
		{
			name:           "portable imported cover is retained",
			localCover:     "covers/moku-archive-cover.png",
			wantCoverPath:  current,
			wantLocalCover: "covers/moku-archive-cover.png",
		},
		{
			name:           "explicit source cover is retained",
			coverPath:      "https://source.example/cover.jpg",
			localCover:     "covers/103.jpg",
			wantCoverPath:  "https://source.example/cover.jpg",
			wantLocalCover: "covers/103.jpg",
		},
		{
			name:           "user override and its cache are retained",
			localCover:     "covers/104.jpg",
			coverOverride:  "https://user.example/custom.jpg",
			wantCoverPath:  "",
			wantLocalCover: "covers/104.jpg",
		},
		{
			name:           "metadata-derived cover path and proxy cache are refreshed",
			coverPath:      previous,
			localCover:     "covers/105.webp",
			wantCoverPath:  current,
		},
		{
			name:           "metadata-derived path with imported cover keeps local bytes",
			coverPath:      previous,
			localCover:     "covers/moku-archive-cover.jpg",
			wantCoverPath:  current,
			wantLocalCover: "covers/moku-archive-cover.jpg",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := db.Open(filepath.Join(t.TempDir(), "metadata-cover.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			q := sqlcgen.New(conn)
			ctx := context.Background()
			mediaID := int64(101 + i)

			_, err = conn.ExecContext(ctx, `
INSERT INTO media (
  id, extension_name, external_id, content_type, title,
  cover_path, cover_local_path, cover_override
) VALUES (?, 'Test', ?, 'manga', 'Example', ?, ?, ?)`,
				mediaID, tc.name, nullableTestValue(tc.coverPath), nullableTestValue(tc.localCover), nullableTestValue(tc.coverOverride))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `
INSERT INTO metadata_links (media_id, provider, provider_id, provider_url, cover_url, confidence)
VALUES (?, 'anilist', 'old-id', 'https://metadata.example/old', ?, 1)`, mediaID, previous); err != nil {
				t.Fatal(err)
			}

			manager := NewManager(conn, q)
			got, err := manager.applyCandidate(ctx, mediaID, "anilist", Candidate{
				ProviderID: "new-id",
				URL:        "https://metadata.example/new",
				CoverURL:   current,
			}, 0.95, false)
			if err != nil {
				t.Fatal(err)
			}
			if got.CoverPath.Valid && got.CoverPath.String != tc.wantCoverPath {
				t.Errorf("cover_path = %q, want %q", got.CoverPath.String, tc.wantCoverPath)
			}
			if !got.CoverPath.Valid && tc.wantCoverPath != "" {
				t.Errorf("cover_path is NULL, want %q", tc.wantCoverPath)
			}
			if got.CoverLocalPath.Valid && got.CoverLocalPath.String != tc.wantLocalCover {
				t.Errorf("cover_local_path = %q, want %q", got.CoverLocalPath.String, tc.wantLocalCover)
			}
			if !got.CoverLocalPath.Valid && tc.wantLocalCover != "" {
				t.Errorf("cover_local_path is NULL, want %q", tc.wantLocalCover)
			}
		})
	}
}

func nullableTestValue(value string) any {
	if value == "" {
		return nil
	}
	return value
}
