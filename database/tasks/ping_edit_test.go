package tasks

// Batch edits share a commit boundary even when the last ID no longer exists.
import (
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"testing"
)

func TestEditPingRollback(t *testing.T) {
	resetTaskTables(t)
	db := dbcore.GetDBInstance()
	p := models.PingTask{Name: "original", Interval: 15}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	p.Name = "changed"
	if err := EditPingTask([]*models.PingTask{&p, {Id: p.Id + 100}}); err == nil {
		t.Fatal("missing ID accepted")
	}
	var saved models.PingTask
	if err := db.First(&saved, p.Id).Error; err != nil || saved.Name != "original" {
		t.Fatalf("saved: %q, %v", saved.Name, err)
	}
}
