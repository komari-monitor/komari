package fs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/komari-monitor/komari/pkg/jsruntime/internal/bridge"
)

// TestRegisterFileConcurrentResourceClose covers OBS-3 without touching the VM.
// Publication is observed by onFileOpen while fileMu is held: a successful open
// must publish a live file, but a subsequent concurrent close may invalidate it
// before registerFile returns. After both operations finish no handle may remain.
func TestRegisterFileConcurrentResourceClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for trial := 0; trial < 2000; trial++ {
		func() {
			runtime := bridge.New(nil, 0)
			defer runtime.CloseResources()
			module, err := New(runtime, "", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			defer module.Close()
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()

			var opens int
			var publishedFD int
			var publishedID uint64
			var publishErr error
			module.SetFileHooks(func(fd int, file *os.File, resourceID uint64) {
				opens++
				publishedFD, publishedID = fd, resourceID
				_, publishErr = file.Stat()
			}, nil)

			// Also exercise AddResource's synchronous callback path. The other
			// trials race registration with the real bridge resource shutdown.
			if trial == 0 {
				runtime.CloseResources()
			}
			start := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				<-start
				runtime.CloseResources()
			}()
			close(start)
			fd, err := module.registerFile(file)
			<-done

			if err != nil {
				if fd != 0 || err.Error() != "JavaScript runtime is closed" || opens != 0 {
					t.Fatalf("trial %d: rejected registration: fd=%d err=%v opens=%d", trial, fd, err, opens)
				}
			} else if opens != 1 || publishedFD != fd || publishedID == 0 || publishErr != nil {
				t.Fatalf("trial %d: published invalid handle: fd=%d hookFD=%d id=%d opens=%d stat=%v", trial, fd, publishedFD, publishedID, opens, publishErr)
			}
			if count := module.OpenFileCount(); count != 0 {
				t.Fatalf("trial %d: shutdown left %d handles (fd=%d err=%v)", trial, count, fd, err)
			}
			if _, statErr := file.Stat(); !errors.Is(statErr, os.ErrClosed) {
				t.Fatalf("trial %d: file not closed after shutdown: %v", trial, statErr)
			}
		}()
	}
}
