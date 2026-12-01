package fs

// Encoding shorthand must retain the default Unix permissions, including on Windows hosts.
import (
	moe "github.com/Calcium-Ion/moejs"
	"github.com/komari-monitor/komari/pkg/jsruntime/native"
	"os"
	"testing"
)

func TestWriteOptionModes(t *testing.T) {
	vm := moe.NewRuntime(moe.Options{})
	for expr, want := range map[string]os.FileMode{"'utf8'": 0666, "undefined": 0666, "({mode:0})": 0, "({encoding:'utf8',mode:'640'})": 0640} {
		v, err := native.RunScript(vm, "mode.js", expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := fsWriteMode(vm, v); got != want {
			t.Fatalf("%s: %o want %o", expr, got, want)
		}
	}
}
