package cmd

// The maintenance command must propagate errors to Cobra so scripts see a nonzero status.
import (
	"github.com/komari-monitor/komari/cmd/flags"
	"path/filepath"
	"testing"
)

func TestPasswordCommandReportsMissingDB(t *testing.T) {
	old, pwd := flags.DatabaseFile, NewPassword
	t.Cleanup(func() { flags.DatabaseFile, NewPassword = old, pwd })
	flags.DatabaseFile = filepath.Join(t.TempDir(), "missing.db")
	NewPassword = "test-password"
	if ChpasswdCmd.RunE == nil {
		t.Fatal("command cannot return failures")
	}
	if err := ChpasswdCmd.RunE(ChpasswdCmd, nil); err == nil {
		t.Fatal("missing database accepted")
	}
}
