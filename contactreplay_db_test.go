package main

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCockroachChallengeReplayIsAtomicAcrossConnections(t *testing.T) {
	firstDB := securityTestDB(t)
	if err := firstDB.AutoMigrate(&ContactChallenge{}); err != nil {
		t.Fatal(err)
	}
	secondDB := securityTestDB(t)
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		t.Fatal(err)
	}
	challenge := hex.EncodeToString(bytes[:])
	t.Cleanup(func() {
		_ = firstDB.Where("challenge = ?", challenge).Delete(&ContactChallenge{}).Error
	})
	stores := []*DatabaseHandler{{db: firstDB}, {db: secondDB}}
	const attempts = 12
	var wg sync.WaitGroup
	results := make(chan bool, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(store *DatabaseHandler) {
			defer wg.Done()
			accepted, err := store.ConsumeContactChallenge(challenge, time.Now().Add(contactChallengeTTL))
			if err != nil {
				t.Errorf("consume failed: %v", err)
			}
			results <- accepted
		}(stores[i%len(stores)])
	}
	wg.Wait()
	close(results)
	accepted := 0
	for result := range results {
		if result {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d concurrent submissions, want one", accepted)
	}
	if err := stores[0].PurgeExpiredContactChallenges(time.Now().Add(-contactChallengeTTL)); err != nil {
		t.Fatal(err)
	}
	var row ContactChallenge
	if err := secondDB.Where("challenge = ?", challenge).First(&row).Error; err != nil {
		t.Fatalf("second connection cannot see replay key: %v", err)
	}
	if err := stores[0].PurgeExpiredContactChallenges(row.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := secondDB.Model(&ContactChallenge{}).Where("challenge = ?", challenge).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("expired replay key was not purged: count=%d error=%v", count, err)
	}
}

func securityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("COCKROACH_SECURITY_TEST_CONNECTION")
	if dsn == "" {
		t.Skip("COCKROACH_SECURITY_TEST_CONNECTION is not set to a disposable test database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	var databaseName string
	if err := db.Raw("SELECT current_database()").Scan(&databaseName).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(databaseName, "feedback_security_test") {
		t.Fatalf("refusing non-test database %q", databaseName)
	}
	return db
}
