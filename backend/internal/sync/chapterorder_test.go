package sync

import "testing"

func nums(vs ...float64) []chapterSummary {
	s := make([]chapterSummary, len(vs))
	for i, v := range vs {
		s[i] = chapterSummary{Number: v}
	}
	return s
}

func TestChaptersAreNewestFirst(t *testing.T) {
	cases := []struct {
		name string
		in   []chapterSummary
		want bool
	}{
		{"descending numbers", nums(10, 9, 8, 7, 1), true},
		{"ascending numbers", nums(1, 2, 3, 4, 10), false},
		{"single chapter", nums(1), false},
		{"one out-of-order special, still ascending", nums(1, 2, 0, 3, 4), false},
		{"no usable numbers falls back to convention", nums(-1, -1, -1), true},
		{
			"no numbers but upload ts descending",
			[]chapterSummary{{Number: -1, UploadTS: 300}, {Number: -1, UploadTS: 200}, {Number: -1, UploadTS: 100}},
			true,
		},
		{
			"no numbers but upload ts ascending",
			[]chapterSummary{{Number: -1, UploadTS: 100}, {Number: -1, UploadTS: 200}, {Number: -1, UploadTS: 300}},
			false,
		},
	}
	for _, c := range cases {
		if got := chaptersAreNewestFirst(c.in); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNormalizeChapterSummariesResolvesTitleNumbersBeforeOrdering(t *testing.T) {
	cases := []struct {
		name string
		in   []chapterSummary
		want []string
	}{
		{
			name: "newest-first titles without numeric fields",
			in: []chapterSummary{
				{SourceID: "10", Name: "Chapter 10"},
				{SourceID: "2", Name: "Chapter 2"},
				{SourceID: "1", Name: "Chapter 1"},
			},
			want: []string{"1", "2", "10"},
		},
		{
			name: "oldest-first titles without numeric fields",
			in: []chapterSummary{
				{SourceID: "1", Name: "Chapter 1"},
				{SourceID: "2", Name: "Chapter 2"},
				{SourceID: "10", Name: "Chapter 10"},
			},
			want: []string{"1", "2", "10"},
		},
		{
			name: "decimal chapter numbers parsed from titles",
			in: []chapterSummary{
				{SourceID: "2.5", Name: "Chapter 2.5"},
				{SourceID: "2", Name: "Chapter 2"},
				{SourceID: "1", Name: "Chapter 1"},
			},
			want: []string{"1", "2", "2.5"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeChapterSummaries(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d summaries, want %d", len(got), len(tc.want))
			}
			for i, id := range tc.want {
				if got[i].SourceID != id {
					t.Errorf("position %d has source ID %q, want %q", i, got[i].SourceID, id)
				}
			}
		})
	}
}

func TestNormalizeChapterSummariesKeepsSourceNumbersAuthoritative(t *testing.T) {
	input := []chapterSummary{
		{SourceID: "one", Name: "Chapter 10", Number: 1},
		{SourceID: "two", Name: "Chapter 2", Number: 2},
		{SourceID: "ten", Name: "Chapter 1", Number: 10},
	}
	got := normalizeChapterSummaries(input)
	wantIDs := []string{"one", "two", "ten"}
	wantNumbers := []float64{1, 2, 10}
	for i := range wantIDs {
		if got[i].SourceID != wantIDs[i] || got[i].Number != wantNumbers[i] {
			t.Errorf("position %d = (%q, %v), want (%q, %v)",
				i, got[i].SourceID, got[i].Number, wantIDs[i], wantNumbers[i])
		}
	}
}

