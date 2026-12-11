package config

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupBenchConfigDB(b *testing.B) {
	b.Helper()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		b.Fatal(err)
	}
	SetDb(gdb)
	seed := map[string]any{
		SitenameKey:    "Komari Monitor",
		DescriptionKey: "A simple server monitor tool.",
		CustomHeadKey:  "",
		CustomBodyKey:  "",
		ThemeKey:       "default",
	}
	if err := SetMany(seed); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkConfigGetAs(b *testing.B) {
	setupBenchConfigDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := GetAs[string](SitenameKey, "Komari Monitor")
		if err != nil || v == "" {
			b.Fatalf("GetAs failed: v=%q err=%v", v, err)
		}
	}
}

func BenchmarkConfigGetMany(b *testing.B) {
	setupBenchConfigDB(b)
	keys := map[string]any{
		DescriptionKey: "A simple server monitor tool.",
		CustomHeadKey:  "",
		CustomBodyKey:  "",
		SitenameKey:    "Komari Monitor",
		ThemeKey:       "default",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := GetMany(keys)
		if err != nil || len(res) != 5 {
			b.Fatalf("GetMany failed: len=%d err=%v", len(res), err)
		}
	}
}
