package fs

// writeFile and appendFile accept either an encoding string or an options object.
import (
	moe "github.com/Calcium-Ion/moejs"
	"os"
)

func fsWriteMode(vm *moe.Runtime, options moe.Value) os.FileMode {
	if !options.IsObject() {
		return 0666
	}
	return fsMode(vm, options, 0666)
}
