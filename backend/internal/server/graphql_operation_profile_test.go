package server

import (
	"database/sql"
	"testing"
	"time"
)

func TestDatabasePoolWaitDelta(t *testing.T) {
	tests := []struct {
		name string
		before, after sql.DBStats
		wantCount int64
		wantDuration time.Duration
	}{
		{
			name: "records waits during operation window",
			before: sql.DBStats{WaitCount: 10, WaitDuration: 2 * time.Second},
			after: sql.DBStats{WaitCount: 13, WaitDuration: 3500 * time.Millisecond},
			wantCount: 3,
			wantDuration: 1500 * time.Millisecond,
		},
		{
			name: "no waits",
			before: sql.DBStats{WaitCount: 4, WaitDuration: time.Second},
			after: sql.DBStats{WaitCount: 4, WaitDuration: time.Second},
			wantCount: 0,
			wantDuration: 0,
		},
		{
			name: "counter reset is clamped",
			before: sql.DBStats{WaitCount: 8, WaitDuration: 3 * time.Second},
			after: sql.DBStats{WaitCount: 1, WaitDuration: time.Second},
			wantCount: 0,
			wantDuration: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCount, gotDuration := databasePoolWaitDelta(tt.before, tt.after)
			if gotCount != tt.wantCount || gotDuration != tt.wantDuration {
				t.Fatalf("databasePoolWaitDelta() = (%d, %s), want (%d, %s)",
					gotCount, gotDuration, tt.wantCount, tt.wantDuration)
			}
		})
	}
}
