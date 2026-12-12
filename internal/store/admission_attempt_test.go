package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaimRoutingDecisionAdmissionConcurrent(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveRoutingDecision(ctx, RoutingDecisionRecord{
		DecisionID: "dec-claim", PolicyVersion: "v1", SessionID: "sess-claim",
		SelectedProvider: "commandcode", SelectedDeployment: "commandcode-account-a/glyph:free",
		Payload: "{}", CreatedAt: now,
	}))
	_, err := s.ConsumeRoutingDecision(ctx, "dec-claim", "sess-claim", time.Minute)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wins := 0
	var mu sync.Mutex
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			claimed, err := s.ClaimRoutingDecisionAdmission(ctx, "dec-claim", "attempt-"+string(rune('a'+i)))
			require.NoError(t, err)
			if claimed {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, wins)
	// repeated claim loses
	claimed, err := s.ClaimRoutingDecisionAdmission(ctx, "dec-claim", "attempt-z")
	require.NoError(t, err)
	require.False(t, claimed)
}

func TestUsageAdmissionAttemptIDPersistence(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	now := time.Now().UTC()
	require.NoError(t, s.SaveUsageRecord(ctx, UsageRecord{
		RequestID: "req-a", Attempt: 1, Provider: "commandcode", Source: "bifrost",
		AdmissionAttemptID: "attempt-1", ObservedAt: now,
	}))
	rows, err := s.QueryUsageRecords(ctx, UsageQuery{RequestIDs: []string{"req-a"}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "attempt-1", rows[0].AdmissionAttemptID)

	// same identity, same attempt id: idempotent
	inserted, err := s.SaveUsageRecordInserted(ctx, UsageRecord{
		RequestID: "req-a", Attempt: 1, Provider: "commandcode", Source: "bifrost",
		AdmissionAttemptID: "attempt-1", ObservedAt: now,
	})
	require.NoError(t, err)
	require.False(t, inserted)

	// same identity, different attempt id: conflict
	_, err = s.SaveUsageRecordInserted(ctx, UsageRecord{
		RequestID: "req-a", Attempt: 1, Provider: "commandcode", Source: "bifrost",
		AdmissionAttemptID: "attempt-2", ObservedAt: now,
	})
	require.Error(t, err)
}
