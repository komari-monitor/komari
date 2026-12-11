package config

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type queryCountingLogger struct {
	gormlogger.Interface
	selects atomic.Int64
}

func (l *queryCountingLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface { return l }
func (l *queryCountingLogger) Info(context.Context, string, ...interface{})           {}
func (l *queryCountingLogger) Warn(context.Context, string, ...interface{})           {}
func (l *queryCountingLogger) Error(context.Context, string, ...interface{})          {}
func (l *queryCountingLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sqlStr, _ := fc()
	if len(sqlStr) >= 6 && (sqlStr[:6] == "SELECT" || sqlStr[:6] == "select") {
		l.selects.Add(1)
	}
}

func openTestConfigDB(t *testing.T) (*gorm.DB, *queryCountingLogger) {
	t.Helper()
	ql := &queryCountingLogger{}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: ql})
	if err != nil {
		t.Fatal(err)
	}
	SetDb(gdb)
	return gdb, ql
}

func TestConfigCacheHitMissingSetAndInvalidation(t *testing.T) {
	_, ql := openTestConfigDB(t)

	// Missing key without default must return gorm.ErrRecordNotFound.
	if _, err := GetAs[string]("non_existent_key"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("GetAs(missing) error = %v, want gorm.ErrRecordNotFound", err)
	}

	// First load warmed the cache (1 SELECT). Repeated reads must issue 0 SELECTs.
	selectsAfterWarm := ql.selects.Load()
	if selectsAfterWarm == 0 {
		t.Fatalf("expected initial cache warm SELECT, got 0")
	}

	if err := Set(SitenameKey, "Komari Fast"); err != nil {
		t.Fatal(err)
	}
	selectsBeforeReads := ql.selects.Load()
	for i := 0; i < 10; i++ {
		v, err := GetAs[string](SitenameKey)
		if err != nil || v != "Komari Fast" {
			t.Fatalf("GetAs hit = (%q, %v), want Komari Fast", v, err)
		}
		all, err := GetAll()
		if err != nil || all[SitenameKey] != "Komari Fast" {
			t.Fatalf("GetAll hit = (%v, %v)", all, err)
		}
	}
	if got := ql.selects.Load(); got != selectsBeforeReads {
		t.Fatalf("expected 0 SQL SELECTs on cache hits, got %d new SELECTs", got-selectsBeforeReads)
	}

	// GetMany backfills defaults to both DB and cache.
	many, err := GetMany(map[string]any{
		DescriptionKey: "Default Desc",
		ThemeKey:       "default",
		"optional_nil": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if many[DescriptionKey] != "Default Desc" || many[ThemeKey] != "default" {
		t.Fatalf("unexpected GetMany result: %+v", many)
	}
	if _, ok := many["optional_nil"]; ok {
		t.Fatalf("nil default should not be populated: %+v", many)
	}

	// Verify backfilled defaults are in cache without further SELECTs.
	selectsBeforeReads = ql.selects.Load()
	desc, err := GetAs[string](DescriptionKey)
	if err != nil || desc != "Default Desc" {
		t.Fatalf("GetAs after GetMany backfill = (%q, %v)", desc, err)
	}
	if got := ql.selects.Load(); got != selectsBeforeReads {
		t.Fatalf("expected 0 SELECTs after GetMany backfill, got %d", got-selectsBeforeReads)
	}

	// SetDb with a fresh DB must invalidate the cache completely.
	_, _ = openTestConfigDB(t)
	if _, err := GetAs[string](SitenameKey); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected cache reset after SetDb, got err=%v", err)
	}
}

func TestConfigGetManyAsAndSetEvents(t *testing.T) {
	openTestConfigDB(t)

	evCh := make(chan ConfigEvent, 4)
	Subscribe(func(event ConfigEvent) {
		evCh <- event
	})

	if err := Set(SitenameKey, "OldName"); err != nil {
		t.Fatal(err)
	}
	ev1 := <-evCh
	if ev1.Old[SitenameKey] != nil || ev1.New[SitenameKey] != "OldName" {
		t.Fatalf("unexpected first event: %+v", ev1)
	}

	if err := SetMany(map[string]any{
		SitenameKey:    "NewName",
		DescriptionKey: "NewDesc",
	}); err != nil {
		t.Fatal(err)
	}
	ev2 := <-evCh
	if ev2.Old[SitenameKey] != "OldName" || ev2.New[SitenameKey] != "NewName" || ev2.New[DescriptionKey] != "NewDesc" {
		t.Fatalf("unexpected SetMany event: %+v", ev2)
	}

	settings, err := GetManyAs[Settings]()
	if err != nil {
		t.Fatal(err)
	}
	if settings.Sitename != "NewName" || settings.Description != "NewDesc" || settings.Theme != "default" {
		t.Fatalf("GetManyAs mismatch: %+v", settings)
	}
}

func TestConfigConcurrentReadsAndWritesRace(t *testing.T) {
	openTestConfigDB(t)
	if err := Set("counter", 0); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if id%2 == 0 {
					_, _ = GetAs[int]("counter")
					_, _ = GetMany(map[string]any{"counter": 0, SitenameKey: "Komari"})
				} else {
					_ = Set("k_"+string(rune('a'+id)), i)
				}
			}
		}(g)
	}
	wg.Wait()
}
