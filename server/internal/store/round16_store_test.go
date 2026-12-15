package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fadianbao/server/internal/models"
)

func TestRound16SettingsCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	var loadCalls atomic.Int32
	var curLimit atomic.Int32
	curLimit.Store(5)

	ps := &PostgresStore{
		settingsCacheTTL: 5 * time.Second,
		settingsLoader: func(_ context.Context) (models.SystemSettings, error) {
			loadCalls.Add(1)
			s := DefaultSettings()
			s.StoryDailyLimit = int(curLimit.Load())
			s.MediaCDNURLs = []string{"https://cdn1.example.com"}
			return s, nil
		},
	}

	// 1. Cold read populates cache; subsequent reads within TTL MUST hit cache (loadCalls == 1).
	s1, err := ps.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings cold: %v", err)
	}
	if s1.StoryDailyLimit != 5 || !s1.StoryDefaultNoForwards || !s1.Features.AllowStrangerDM {
		t.Fatalf("unexpected defaults: %+v", s1)
	}
	// Mutating returned slice MUST NOT corrupt cached copy!
	s1.MediaCDNURLs[0] = "https://mutated.invalid"

	s2, err := ps.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings cached: %v", err)
	}
	if loadCalls.Load() != 1 {
		t.Fatalf("expected 1 loader call within TTL, got %d", loadCalls.Load())
	}
	if len(s2.MediaCDNURLs) != 1 || s2.MediaCDNURLs[0] != "https://cdn1.example.com" {
		t.Fatalf("deep copy violated: got %v", s2.MediaCDNURLs)
	}

	// 2. Immediate cache invalidation exposes updated setting right away!
	curLimit.Store(12)
	ps.invalidateSettingsCache()
	s3, err := ps.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings after invalidate: %v", err)
	}
	if s3.StoryDailyLimit != 12 {
		t.Fatalf("expected StoryDailyLimit=12 after invalidate, got %d", s3.StoryDailyLimit)
	}
	if loadCalls.Load() != 2 {
		t.Fatalf("expected 2 loader calls after invalidate, got %d", loadCalls.Load())
	}

	// 3. TTL expiry reloads automatically!
	ps.settingsCacheTTL = 15 * time.Millisecond
	curLimit.Store(20)
	time.Sleep(25 * time.Millisecond)
	s4, err := ps.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings after TTL: %v", err)
	}
	if s4.StoryDailyLimit != 20 {
		t.Fatalf("expected StoryDailyLimit=20 after TTL expiry, got %d", s4.StoryDailyLimit)
	}

	// 4. Concurrent -race stress test on GetSettings + invalidateSettingsCache.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if j%5 == 0 {
					ps.invalidateSettingsCache()
				}
				got, gErr := ps.GetSettings(ctx)
				if gErr != nil || got.StoryDailyLimit <= 0 {
					t.Errorf("worker %d bad settings: %+v err=%v", id, got, gErr)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
