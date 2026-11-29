package vision

import (
	"os"
	"testing"
)

func TestManagedProcessAliveRecognizesCurrentProcess(t *testing.T) {
	if !managedProcessAlive(os.Getpid()) {
		t.Fatalf("current process %d reported dead", os.Getpid())
	}
}
